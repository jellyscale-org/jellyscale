//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// Rows stand for workers and jobs as the cluster sees them, with no ffmpeg: transcode_nodes.memory_budget and
// scratch_budget are a worker's static budgets in bytes, and transcode_jobs.memory and scratch what a job holds of
// them, written from Spec.Price. The first viewer's job is a row that runs; a refusal must leave it running.

// addBudgetNode is a worker of this output version with the cores and budgets given, kept seen while the test runs.
func (r *rig) addBudgetNode(t *testing.T, id string, cores float64, memory, scratch int64) {
	t.Helper()
	r.insertNodeRow(t, id, playback.OutputVersion, fmt.Sprintf(
		"INSERT INTO transcode_nodes (id, roles, cores, output_version, memory_budget, scratch_budget) VALUES ($1, 'worker', %v, $2, %d, %d)", cores, memory, scratch))
}

// addPricedJob is a running job of the spec on the worker, holding what the spec prices, over segments [start, next).
func (r *rig) addPricedJob(t *testing.T, spec playback.Spec, worker, owner string, helper bool, start, next int) int64 {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	memory, scratch, err := spec.Price()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	err = r.pool.QueryRow(context.Background(), `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version, state, worker,
			lease_expires_at, cost, memory, scratch)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'running', $8, now() + interval '1 hour', $9, $10, $11) RETURNING id`,
		spec.Hash(), raw, owner, start, next, helper, playback.OutputVersion, worker, spec.Cost(), memory, scratch).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// viewing records a live viewer of the spec who last asked for segment at and waits on job.
func (r *rig) viewing(t *testing.T, spec playback.Spec, session string, job int64, at int) {
	t.Helper()
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id, segment) VALUES ($1, $2, $3::uuid, $1, $4, $5)`,
		session, spec.Hash(), r.user, job, at)
}

func (r *rig) admission(t *testing.T, spec playback.Spec) Admission {
	t.Helper()
	a, err := r.jobs(t).LookAt(context.Background(), spec, -1, r.user, "newcomer")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func memoryOf(t *testing.T, spec playback.Spec) int64 {
	t.Helper()
	memory, _, err := spec.Price()
	if err != nil {
		t.Fatal(err)
	}
	return memory
}

// A second viewer whose priced job fits what the first viewer's job leaves of every budget plays, and the first
// viewer's job runs on. When the first's charge plus the newcomer's passes the memory or the scratch budget, or the
// cores, the start is refused with a reason that Play answers as machines-busy, and the first job still runs.
func TestASecondStartIsAdmittedOnlyWithinEveryBudgetAndNeverStopsTheFirst(t *testing.T) {
	cases := []struct {
		name    string
		first   string
		second  string
		cores   float64
		memory  func(first, second int64) int64
		scratch func(first, second int64) int64
		reason  string
	}{
		{"fits every budget", "sdr4k", "sdr1080", 8,
			func(f, s int64) int64 { return f + s }, func(f, s int64) int64 { return f + s }, ""},
		{"memory short by a byte", "sdr4k", "sdr1080", 8,
			func(f, s int64) int64 { return f + s - 1 }, func(f, s int64) int64 { return f + s }, playback.NoWorkerWithFreeMemory},
		{"scratch short by a byte", "copy", "copy", 8,
			func(f, s int64) int64 { return f + s }, func(f, s int64) int64 { return f + s - 1 }, playback.NoWorkerWithFreeScratch},
		{"cores short", "sdr4k", "sdr1080", 2,
			func(f, s int64) int64 { return f + s }, func(f, s int64) int64 { return f + s }, playback.NoWorkerWithFreeCores},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			first, second := r.costSpec(t, c.first), r.costSpec(t, c.second)
			fm, fs, _ := first.Price()
			sm, ss, _ := second.Price()
			r.addBudgetNode(t, "w", c.cores, c.memory(fm, sm), c.scratch(fs, ss))
			job := r.addPricedJob(t, first, "w", psid(1), false, 0, 3)
			r.viewing(t, first, psid(1), job, 2)

			a := r.admission(t, second)
			if a.Reason != c.reason {
				t.Fatalf("judged %q (%s), want %q", a.Reason, a.Text, c.reason)
			}
			if c.reason != "" && a.Text == "" {
				t.Error("a refusal with no words for the operator")
			}
			if c.reason == "" {
				if _, _, err := r.jobs(t).ensure(context.Background(), second, second.Hash(), psid(2), 0, 0); err != nil {
					t.Fatal(err)
				}
			}
			if got := r.state(t, job); got != "running" {
				t.Errorf("the first viewer's job is %s, want running", got)
			}
		})
	}
}

// A job no worker's memory budget holds even with nothing on it is refused for its memory.
func TestAJobPastEveryWorkersMemoryIsRefusedForItsMemory(t *testing.T) {
	r := newRig(t, nil)
	spec := r.costSpec(t, "sdr4k")
	r.addBudgetNode(t, "w", 8, memoryOf(t, spec)-1, playback.GiB)
	if a := r.admission(t, spec); a.Reason != playback.NoWorkerHasTheMemory || !strings.Contains(a.Text, "memory is short") {
		t.Errorf("judged %q (%s), want %s naming memory", a.Reason, a.Text, playback.NoWorkerHasTheMemory)
	}
}

// A spec whose job cannot be priced is refused, never admitted: Admit names it, and a segment request starts no job.
func TestASpecThatCannotBePricedIsRefused(t *testing.T) {
	r := newRig(t, nil)
	r.addBudgetNode(t, "w", 8, 8*playback.GiB, 8*playback.GiB)
	spec := r.costSpec(t, "sdr1080")
	spec.Height, spec.SourceHeight = 0, 0
	if a := r.admission(t, spec); a.Reason != playback.JobNotPriced {
		t.Errorf("judged %q (%s), want %s", a.Reason, a.Text, playback.JobNotPriced)
	}
	_, _, err := r.jobs(t).ensure(context.Background(), spec, spec.Hash(), psid(1), 0, 0)
	if !errors.As(err, new(FailedError)) {
		t.Errorf("a segment request for an unpriced job ended with %v, want a failure", err)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", spec.Hash()); n != 0 {
		t.Errorf("%d jobs of an unpriced spec were queued", n)
	}
}

// A worker row as the release before budgets writes it, with none, holds nothing: no job is admitted on it.
func TestAWorkerOfTheReleaseBeforeBudgetsIsGivenNoJob(t *testing.T) {
	r := newRig(t, nil)
	r.insertNodeRow(t, "old", playback.OutputVersion, "INSERT INTO transcode_nodes (id, roles, cores, output_version) VALUES ($1, 'worker', 8, $2)")
	if a := r.admission(t, r.costSpec(t, "copy")); a.Reason == "" {
		t.Error("a job was admitted on a worker that published no budget")
	}
}

// helperRig is the first viewer's shared play: its own job on worker "own", whose cores it fills, and a helper on
// worker "w", whose memory a newcomer needs. made is how many segments are made from the segment the viewer asked
// for last (10).
func helperRig(t *testing.T, made int) (r *rig, first playback.Spec, own, helper int64) {
	r = newRig(t, nil)
	first = r.costSpec(t, "sdr4k")
	newcomer := r.costSpec(t, "sdr1080")
	r.addBudgetNode(t, "own", first.Cost(), 8*playback.GiB, 8*playback.GiB)
	r.addBudgetNode(t, "w", 8, memoryOf(t, first)+memoryOf(t, newcomer)-1, 8*playback.GiB)
	own = r.addPricedJob(t, first, "own", psid(1), false, 10, 10+made)
	helper = r.addPricedJob(t, first, "w", "helper", true, 12, 12)
	r.viewing(t, first, psid(1), own, 10)
	return r, first, own, helper
}

// Helper work gives way to a newcomer while the play it helps is healthy (40 s made ahead of its viewer): the helper
// is stopped, the newcomer admitted, and the viewer's own job runs on with its film made ahead.
func TestAHelperGivesWayWhileThePlayItHelpsIsHealthy(t *testing.T) {
	r, first, own, helper := helperRig(t, 10)
	newcomer := r.costSpec(t, "sdr1080")
	if a := r.admission(t, newcomer); a.Reason != "" {
		t.Fatalf("refused (%s: %s) though the helper may give way", a.Reason, a.Text)
	}
	if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(2), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, helper); got != "cancelled" {
		t.Errorf("the helper is %s, want cancelled for the newcomer", got)
	}
	if got := r.state(t, own); got != "running" {
		t.Errorf("the first viewer's own job is %s, want running", got)
	}
	if end, _, err := madeRun(context.Background(), r.pool, first.Hash(), 10); err != nil || end-10 < keptSegments {
		t.Errorf("the first viewer has %d segments made ahead (%v), want at least the window", end-10, err)
	}
}

// Near the fall-behind threshold (8 s made ahead) the helper the viewer's next window depends on does not give way:
// the newcomer is refused as busy, nothing of the first play is stopped, and a segment request of the newcomer's
// stops nothing either.
func TestAHelperNearTheFallBehindThresholdDoesNotGiveWay(t *testing.T) {
	r, _, own, helper := helperRig(t, 2)
	newcomer := r.costSpec(t, "sdr1080")
	if a := r.admission(t, newcomer); a.Reason != playback.NoWorkerWithFreeMemory {
		t.Errorf("judged %q (%s), want %s", a.Reason, a.Text, playback.NoWorkerWithFreeMemory)
	}
	if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(2), 0, 0); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]int64{"helper": helper, "own job": own} {
		if got := r.state(t, id); got != "running" {
			t.Errorf("the first play's %s is %s, want running", name, got)
		}
	}
}

// Another viewer of the same film starting, seeking and stopping in turn never touches the first viewer's job: it
// keeps running, its viewer keeps watching, and the film made ahead of the first viewer has no gap.
func TestAnotherViewerStartingSeekingAndStoppingLeavesTheFirstPlaying(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	film := r.costSpec(t, "sdr1080")
	r.addBudgetNode(t, "w", 8, 4*playback.GiB, 8*playback.GiB)
	first := r.addPricedJob(t, film, "w", psid(1), false, 0, 8)
	r.viewing(t, film, psid(1), first, 6)
	j := r.jobs(t)
	stillPlaying := func(step string) {
		t.Helper()
		if got := r.state(t, first); got != "running" {
			t.Errorf("after the other viewer's %s the first viewer's job is %s, want running", step, got)
		}
		if n := r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND NOT stopped", psid(1)); n != 1 {
			t.Errorf("after the other viewer's %s the first viewer is stopped", step)
		}
		if end, covered, err := madeRun(ctx, r.pool, film.Hash(), 6); err != nil || !covered || end < 8 {
			t.Errorf("after the other viewer's %s the film made from the first viewer's place ends at %d (%v, %v), want 8", step, end, covered, err)
		}
	}

	// Starts: joins the first viewer's job at its start.
	r.viewing(t, film, psid(2), 0, -1)
	joined, _, err := j.ensure(ctx, film, film.Hash(), psid(2), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if joined != first {
		t.Errorf("the other viewer's start made job %d, want the first viewer's %d joined", joined, first)
	}
	stillPlaying("start")

	// Seeks past the made film: a job of its own, which replaces nothing the first viewer waits on.
	sought, created, err := j.ensure(ctx, film, film.Hash(), psid(2), 20, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !created || sought == first {
		t.Errorf("the other viewer's seek gave job %d (new %v), want a job of its own", sought, created)
	}
	stillPlaying("seek")

	// Stops: its own job ends, the first viewer's does not.
	if err := j.Stop(ctx, r.user, psid(2), "", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, sought); got != "cancelled" {
		t.Errorf("the other viewer's own job is %s after its stop, want cancelled", got)
	}
	stillPlaying("stop")
}

// A worker publishes its budgets on its row beside its cores, where every replica reads them.
func TestAWorkerPublishesItsBudgets(t *testing.T) {
	r := newRig(t, nil)
	var w *Worker
	r.worker(t, func(worker *Worker) {
		w = worker
		worker.ID = "budgeted"
		worker.MemoryBudget, worker.ScratchBudget = 0, 0 // Read from its kernel.
		worker.Kernel = &fakeKernel{cpus: 64, memory: 3 * playback.GiB, free: 5 * playback.GiB}
	})
	want := fmt.Sprintf("%d %d", 3*playback.GiB-800*playback.MiB, 5*playback.GiB)
	waitFor(t, "the worker's row to carry its budgets", 20*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = 'budgeted' AND memory_budget || ' ' || scratch_budget = $1", want) == 1
	})
	text := scrape(t, w)
	shows(t, text, "jellyscale_transcode_memory_budget_bytes", float64(3*playback.GiB-800*playback.MiB))
	shows(t, text, "jellyscale_transcode_scratch_budget_bytes", float64(5*playback.GiB))
	shows(t, text, "jellyscale_transcode_memory_busy_bytes", 0)
	shows(t, text, "jellyscale_transcode_scratch_busy_bytes", 0)
	shows(t, text, "jellyscale_transcode_store_budget_bytes", 0)
}

// A worker claims a queued job only where what it holds leaves the job's memory: one short of it leaves the job to a
// worker that has it.
func TestAWorkerClaimsOnlyWithinItsMemoryBudget(t *testing.T) {
	r := newRig(t, nil)
	spec := r.costSpec(t, "sdr4k")
	r.addBudgetNode(t, "small", 8, memoryOf(t, spec)-1, 8*playback.GiB)
	r.addBudgetNode(t, "large", 8, memoryOf(t, spec), 8*playback.GiB)
	if _, _, err := r.jobs(t).ensure(context.Background(), spec, spec.Hash(), psid(1), 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.claimAs(t, &Worker{Pool: r.pool, ID: "small", Cores: 8}); ok {
		t.Error("a worker short of the job's memory claimed it")
	}
	if _, ok := r.claimAs(t, &Worker{Pool: r.pool, ID: "large", Cores: 8}); !ok {
		t.Error("a worker with the job's memory did not claim it")
	}
}

// After a seek past the made film, a helper of a chunk behind the viewer's new place serves nothing it still needs:
// it gives way to a newcomer, though nothing is made ahead of the new place.
func TestAHelperBehindAViewerWhoSoughtGivesWay(t *testing.T) {
	r, first, own, helper := helperRig(t, 2)
	r.exec(t, "UPDATE transcode_viewers SET segment = 30 WHERE play_session_id = $1 AND spec_hash = $2", psid(1), first.Hash())
	newcomer := r.costSpec(t, "sdr1080")
	if a := r.admission(t, newcomer); a.Reason != "" {
		t.Fatalf("refused (%s: %s) though the helper is behind the viewer", a.Reason, a.Text)
	}
	if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(2), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, helper); got != "cancelled" {
		t.Errorf("the helper behind the viewer is %s, want cancelled", got)
	}
	if got := r.state(t, own); got != "running" {
		t.Errorf("the viewer's own job is %s, want running", got)
	}
}

// A viewer near the threshold, as a paused one waiting to resume is, keeps only the helper of the window it needs on
// resume (12, five segments from its place at 10), not one past it (20): the newcomer takes the room of the far one.
func TestAViewerKeepsOnlyTheHelpersOfItsNextWindow(t *testing.T) {
	r := newRig(t, nil)
	first, newcomer := r.costSpec(t, "sdr4k"), r.costSpec(t, "sdr1080")
	r.addBudgetNode(t, "own", first.Cost(), 8*playback.GiB, 8*playback.GiB)
	r.addBudgetNode(t, "w", 8, 2*memoryOf(t, first)+memoryOf(t, newcomer)-1, 8*playback.GiB)
	own := r.addPricedJob(t, first, "own", psid(1), false, 10, 12)
	near := r.addPricedJob(t, first, "w", "helper", true, 12, 12)
	far := r.addPricedJob(t, first, "w", "helper", true, 20, 20)
	r.viewing(t, first, psid(1), own, 10)
	if _, _, err := r.jobs(t).ensure(context.Background(), newcomer, newcomer.Hash(), psid(2), 0, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, far); got != "cancelled" {
		t.Errorf("the helper past the viewer's window is %s, want cancelled", got)
	}
	if got := r.state(t, near); got != "running" {
		t.Errorf("the helper of the viewer's next window is %s, want running", got)
	}
}
