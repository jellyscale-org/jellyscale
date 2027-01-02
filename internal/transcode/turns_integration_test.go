//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
)

// turnRig is one 4K film on storage with a read limit, its picture and sound
// still to be copied, and a worker that claims subtitle passes and makes copies.
func turnRig(t *testing.T) (*rig, *Worker, string) {
	t.Helper()
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, location, 20_000_000)
	w.Prepare, w.Budget = []string{location}, 1<<40
	return r, w, location
}

// queuePass queues a pass over a whole film at the location and returns its key.
func (r *rig) queuePass(t *testing.T, name, location string, priority int16) string {
	t.Helper()
	key := "subtitles/" + name + "/e/text"
	if err := enqueueJob(context.Background(), r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: name, Index: 2, Priority: priority, Location: location}, failureMemory); err != nil {
		t.Fatal(err)
	}
	return key
}

func (r *rig) claimPass(t *testing.T, w *Worker) (subtitleJob, bool) {
	t.Helper()
	job, ok, err := w.claimProactiveSubtitle(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return job, ok
}

// claimsPass claims the pass of the key, with no copy queued.
func (r *rig) claimsPass(t *testing.T, w *Worker, key, when string) subtitleJob {
	t.Helper()
	job, ok := r.claimPass(t, w)
	if !ok || job.Key != key {
		t.Fatalf("%s the worker claimed %q (%v), want %q at once", when, job.Key, ok, key)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("%s a copy was queued beside the pass: %v", when, jobs)
	}
	return job
}

// givesCopyItsTurn claims, and expects a copy to be queued in place of a pass.
func (r *rig) givesCopyItsTurn(t *testing.T, w *Worker, when string) string {
	t.Helper()
	if job, ok := r.claimPass(t, w); ok {
		t.Fatalf("%s the backlog claimed %s, want a copy's turn", when, job.Key)
	}
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("%s the copies queued are %v, want one", when, jobs)
	}
	return jobs[0]
}

func (r *rig) endCopy(t *testing.T, state string) {
	t.Helper()
	if state == "done" {
		r.exec(t, `UPDATE prepared_renditions SET ready_at = now(), made = segments
			WHERE spec_hash IN (SELECT spec_hash FROM transcode_jobs WHERE prepare AND state = 'queued')`)
	}
	r.exec(t, `UPDATE transcode_jobs SET state = $1, ended_at = now() WHERE prepare AND state = 'queued'`, state)
}

func (r *rig) endPass(w *Worker, job subtitleJob, stopped error) {
	w.finishSubtitleJob(context.Background(), job, nil, stopped, false, stopped != nil, false, r.log)
}

func TestACopyAndTheSubtitleBacklogTakeTurns(t *testing.T) {
	r, w, location := turnRig(t)
	var passes []string
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		passes = append(passes, r.queuePass(t, name, location, SubtitlePriorityBackfill))
	}
	// A pass's turn: neither the sweep's own preparer pass nor a claim queues a copy.
	passTurn := func(key, after string) subtitleJob {
		t.Helper()
		r.pass(t, w)
		return r.claimsPass(t, w, key, after)
	}

	picture := r.givesCopyItsTurn(t, w, "with a copy due")
	r.endCopy(t, "done")
	r.endPass(w, passTurn(passes[0], "after a finished copy"), nil)

	sound := r.givesCopyItsTurn(t, w, "after a pass")
	if sound == picture {
		t.Fatal("the finished rendition was queued again")
	}
	r.endCopy(t, "failed")
	r.endPass(w, passTurn(passes[1], "after a failed copy"), nil)

	if again := r.givesCopyItsTurn(t, w, "after the next pass"); again != sound {
		t.Fatalf("queued %s, want the copy that failed, %s", again, sound)
	}
	r.endCopy(t, "cancelled")
	// A pass that playback stopped has not had its turn: the backlog keeps it.
	r.endPass(w, passTurn(passes[2], "after a stopped copy"), errProactiveYield)
	r.endPass(w, passTurn(passes[3], "after a stopped pass"), nil)

	if again := r.givesCopyItsTurn(t, w, "after a whole pass"); again != sound {
		t.Fatalf("queued %s, want the copy that was stopped, %s", again, sound)
	}
	// No worker claimed it before it gave up waiting.
	r.exec(t, `UPDATE subtitle_jobs SET ended_at = ended_at - interval '2 minutes'`)
	r.exec(t, `UPDATE transcode_jobs SET created_at = now() - interval '1 minute' WHERE prepare AND state = 'queued'`)
	if job, ok := r.claimPass(t, w); !ok || job.Key != passes[4] {
		t.Fatalf("after a copy nobody claimed the worker claimed %q (%v), want %q", job.Key, ok, passes[4])
	}
}

// Chapter pictures go before both. One waiting for its turn holds copies back,
// and once they are made a copy and the backlog take turns again.
func TestCopiesTakeTurnsAgainAfterChapterPictures(t *testing.T) {
	r, w, location := turnRig(t)
	pass := r.queuePass(t, "a", location, SubtitlePriorityBackfill)
	for _, key := range []string{"chapters/one", "chapters/two"} {
		r.queueJob(t, key, "chapters", location, library.ChapterPriority)
	}
	for _, key := range []string{"chapters/one", "chapters/two"} {
		r.pass(t, w)
		r.endPass(w, r.claimsPass(t, w, key, "with pictures waiting"), nil)
	}
	r.givesCopyItsTurn(t, w, "after the pictures")
	r.endCopy(t, "cancelled")
	r.claimsPass(t, w, pass, "after the copy")
}

// With no copy to be had, the backlog takes one turn after the other.
func TestTheBacklogTakesEveryTurnNoCopyCan(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *rig, *Worker){
		"no room for it": func(_ *testing.T, _ *rig, w *Worker) { w.Budget = 1 },
		"none due":       func(t *testing.T, r *rig, _ *Worker) { r.readAs(t, r.spec.Source, hdSDR) },
		"no worker for it": func(t *testing.T, r *rig, _ *Worker) {
			r.exec(t, `DELETE FROM transcode_nodes WHERE id = 'preparing-worker'`)
			r.exec(t, `UPDATE transcode_nodes SET slots = 0`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, w, location := turnRig(t)
			change(t, r, w)
			first := r.queuePass(t, "a", location, SubtitlePriorityBackfill)
			second := r.queuePass(t, "b", location, SubtitlePriorityBackfill)
			r.endPass(w, r.claimsPass(t, w, first, "first"), nil)
			r.claimsPass(t, w, second, "next")
		})
	}
}

// A queued pass that cannot be claimed now keeps no copy away.
func TestACopyDoesNotWaitForAPassNobodyCanTake(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *rig, *Worker){
		"every worker is on a pass elsewhere": func(t *testing.T, r *rig, w *Worker) {
			for _, worker := range []string{w.ID, "preparing-worker"} {
				r.queuePass(t, worker, "elsewhere", SubtitlePriorityBackfill)
				r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = $1, lease_expires_at = now() + interval '1 hour'
					WHERE source_id = $1`, worker)
			}
		},
		"a viewer waits for subtitles elsewhere": func(t *testing.T, r *rig, _ *Worker) {
			r.queuePass(t, "v", "elsewhere", SubtitlePriorityViewer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, w, location := turnRig(t)
			r.queuePass(t, "a", location, SubtitlePriorityBackfill)
			r.givesCopyItsTurn(t, w, "with a copy due")
			r.endCopy(t, "cancelled")
			r.pass(t, w)
			if jobs := r.prepareJobs(t); len(jobs) != 0 {
				t.Fatalf("queued %v while the backlog could take its turn", jobs)
			}
			change(t, r, w)
			r.pass(t, w)
			if jobs := r.prepareJobs(t); len(jobs) != 1 {
				t.Fatalf("copies queued: %v, want one, as the waiting pass cannot start", jobs)
			}
		})
	}
}

func TestSoonerSubtitleWorkStaysAheadOfACopy(t *testing.T) {
	for _, priority := range []int16{SubtitlePriorityViewer, SubtitlePriorityNextEpisode, SubtitlePriorityProactive} {
		r, w, location := turnRig(t)
		key := r.queuePass(t, "sooner", location, priority)
		r.pass(t, w)
		if jobs := r.prepareJobs(t); len(jobs) != 0 {
			t.Fatalf("priority %d: queued %v ahead of it", priority, jobs)
		}
		if priority > SubtitlePriorityViewer {
			r.claimsPass(t, w, key, "with a copy due")
		}
	}
}

// heldElsewhere takes a lock in a transaction on a connection of its own and
// returns what releases it.
func (r *rig) heldElsewhere(t *testing.T, lock func(pgx.Tx) error) (release func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, r.pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock(tx); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *rig) waitForLockWaiters(t *testing.T, n int) {
	t.Helper()
	waitFor(t, "preparer passes to wait at the lock", 30*time.Second, func() bool {
		return r.count(t, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) == n
	})
}

// Two claiming workers reach the queue while the sweep's own pass is partway
// through queueing.
func TestPreparerPassesAtOnceQueueOneCopy(t *testing.T) {
	r, first, location := turnRig(t)
	// A second idle worker: with one, there is nobody for a second copy whatever the turn says.
	r.exec(t, `INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
		SELECT 'another-preparing-worker', roles, cores, seen_at, output_version, memory_budget, scratch_budget
		FROM transcode_nodes WHERE id = 'preparing-worker'`)
	second := newDirectSubtitleWorker(t, r, nil)
	limit(second, location, 20_000_000)
	second.Prepare, second.Budget = first.Prepare, first.Budget
	sweeper := r.preparer(location)
	sweeper.ReadLimits = first.ReadLimits
	r.queuePass(t, "a", location, SubtitlePriorityBackfill)
	r.queuePass(t, "b", location, SubtitlePriorityBackfill)

	release := r.heldElsewhere(t, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0))")
		return err
	})
	// Bounds a hang only.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	swept := make(chan error, 1)
	go func() { swept <- sweeper.prepare(ctx) }()
	r.waitForLockWaiters(t, 1)
	// The sweep holds the turn until 'helpers' is let go, so each claimer gives up.
	for _, w := range []*Worker{first, second} {
		job, _, err := w.claimProactiveSubtitle(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if job.Key != "" {
			t.Errorf("claimed %s beside the copy", job.Key)
		}
	}
	release()
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Fatalf("copies queued: %v, want one", jobs)
	}
}

// A claim holds the turn's lock for a moment without taking the turn; a copy
// that asks then waits for it and does not lose its turn.
func TestAClaimBeingMadeCostsACopyNoTurn(t *testing.T) {
	r, w, location := turnRig(t)
	release := r.heldElsewhere(t, func(tx pgx.Tx) error {
		return collection.SettleReadTurn(context.Background(), tx, location, time.Minute)
	})
	swept := make(chan error, 1)
	go func() { swept <- w.prepare(context.Background()) }()
	r.waitForLockWaiters(t, 1)
	release()
	if err := <-swept; err != nil {
		t.Fatal(err)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Fatalf("copies queued: %v, want one", jobs)
	}
}

// The start-times fill keeps the turn locked while it reads a film. Queueing a
// copy gives up, and never waits while holding what viewers' jobs need.
func TestACopyNeverHoldsViewersUpForTheTurn(t *testing.T) {
	r, w, location := turnRig(t)
	// Bounds a hang only: the pass gives up by itself.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.heldElsewhere(t, func(tx pgx.Tx) error {
		return collection.SettleReadTurn(context.Background(), tx, location, time.Minute)
	})
	swept := make(chan error, 1)
	go func() { swept <- w.prepare(ctx) }()
	r.waitForLockWaiters(t, 1)
	// Every viewer's job takes 'helpers'.
	var free bool
	if err := r.pool.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('helpers', 0))").Scan(&free); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("'helpers' is held while a copy waits for the turn")
	}
	if err := <-swept; err != nil {
		t.Fatal("queueing a copy did not give up:", err)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("queued %v with the turn held", jobs)
	}
}

// Shared storage has turns without a read limit. A copy queued there beside a
// viewer's pass over a whole film would be stopped at once.
func TestNoCopyIsQueuedBesideAViewersPassOnSharedStorage(t *testing.T) {
	r, _, location := turnRig(t)
	w := r.preparer(location)
	w.StorageClasses = map[string]string{location: "nas"}
	asked := r.queuePass(t, "asked", location, 0)

	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("queued %v beside a viewer's pass", jobs)
	}
	r.exec(t, "DELETE FROM subtitle_jobs WHERE key = $1", asked)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Fatalf("queued %v with nobody waiting, want one copy", jobs)
	}
}
