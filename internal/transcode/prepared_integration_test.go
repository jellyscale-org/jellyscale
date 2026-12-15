//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/db"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// Preparing a rendition ahead: which versions the preparer queues, when it waits, how its job gives way to a viewer,
// when Play may select a rendition, and how long the sweep keeps one. The rig's film stands in for a 4K HDR version
// by what its reading says: no job here runs ffmpeg.

var stereo = []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Default: true}}

// readAs stores the reading a scan would have stored for the copy: the picture, stereo sound, and a length measured
// from its packets.
func (r *rig) readAs(t *testing.T, sourceID string, picture media.Picture) {
	t.Helper()
	picture.FrameRate = 24
	reading, err := json.Marshal(media.Reading{Picture: &picture, Tracks: stereo})
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE readings SET tracks = $2, length_ms = 90000, video_end = 900000000
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, sourceID, reading)
}

// preparingNode registers a worker of four cores that holds every job's memory and scratch, seen until the test ends.
func (r *rig) preparingNode(t *testing.T) string {
	t.Helper()
	r.exec(t, `INSERT INTO transcode_nodes (id, roles, cores, seen_at, output_version, memory_budget, scratch_budget)
		VALUES ('preparing-worker', 'worker', 4, now() + interval '1 hour', $1, 1099511627776, 1099511627776)`, playback.OutputVersion)
	return "preparing-worker"
}

// preparer is a worker that only runs the preparer's passes, for the locations given.
func (r *rig) preparer(locations ...string) *Worker {
	return &Worker{Pool: r.pool, Log: r.log, Prepare: locations}
}

func (r *rig) pass(t *testing.T, w *Worker) {
	t.Helper()
	if err := w.prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// prepareJobs are the spec hashes of the prepare jobs queued or running.
func (r *rig) prepareJobs(t *testing.T) []string {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT spec_hash FROM transcode_jobs WHERE prepare AND state IN ('queued', 'running') ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, hash)
	}
	return hashes
}

func (r *rig) location(t *testing.T) string {
	t.Helper()
	return r.stringOf(t, "SELECT location FROM media_sources LIMIT 1")
}

// A location prepares nothing until its operator asks; one that asks has its 4K and HDR versions prepared, one at a
// time, and never a version at 1080p in standard range, nor another location's.
func TestPreparingIsOffUntilALocationAsksAndTakesOnly4KAndHDR(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	uhd := r.spec.Source
	r.readAs(t, uhd, uhdHDR)
	hd := uuid.NewString()
	r.addFilm(t, hd, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, hd, hdSDR)
	second := uuid.NewString()
	r.addFilm(t, second, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, second, hdHDR)

	for _, w := range []*Worker{r.preparer(), r.preparer("file:///another-location")} {
		r.pass(t, w)
		if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 || len(r.prepareJobs(t)) != 0 {
			t.Fatalf("locations %v: %d renditions and jobs %v with no location of the films asking", w.Prepare, n, r.prepareJobs(t))
		}
	}

	w := r.preparer(r.location(t))
	r.pass(t, w)
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("prepare jobs after the first pass: %v, want one", jobs)
	}
	var raw []byte
	var start int
	if err := r.pool.QueryRow(context.Background(), `SELECT spec, start_segment FROM transcode_jobs WHERE prepare`).Scan(&raw, &start); err != nil {
		t.Fatal(err)
	}
	var made playback.Spec
	if err := json.Unmarshal(raw, &made); err != nil {
		t.Fatal(err)
	}
	if !made.Prepared || made.Source != db.CompactID(uhd) || made.Height > 1080 || made.ToneMap == "" || start != 0 {
		t.Errorf("the first rendition is not the 4K HDR film's, from its start, in 1080p SDR: %+v at %d", made, start)
	}
	if made.Hash() != jobs[0] || r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND made = 0 AND ready_at IS NULL", jobs[0]) != 1 {
		t.Errorf("the rendition's row does not follow its job %s", jobs[0])
	}

	r.pass(t, w)
	if again := r.prepareJobs(t); len(again) != 1 {
		t.Errorf("a pass with one queued queued another: %v", again)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	next := r.prepareJobs(t)
	if len(next) != 1 || next[0] == jobs[0] {
		t.Fatalf("after the first was made the next pass queued %v, want the 1080p HDR version's", next)
	}
	if err := r.pool.QueryRow(context.Background(), `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &made); err != nil || made.Source != db.CompactID(second) {
		t.Errorf("the second rendition is not the 1080p HDR version's: %+v (%v)", made, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	if left := r.prepareJobs(t); len(left) != 0 {
		t.Errorf("the 1080p SDR version was queued: %v", left)
	}
}

// A prepare job takes a whole worker that has nothing else to do: none is queued beside a viewer's job, and while a
// viewer's job waits for a worker.
func TestAPrepareJobWaitsForAFreeWorker(t *testing.T) {
	r := newRig(t, nil)
	node := r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	w := r.preparer(r.location(t))

	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost)
		VALUES ('viewer', '{}', 'owner', 0, 0, 'running', $1, now() + interval '1 hour', $2, 0.8)`, node, playback.OutputVersion)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("a prepare job was queued beside a viewer's job: %v", jobs)
	}
	r.exec(t, `UPDATE transcode_jobs SET state = 'queued', worker = NULL, lease_expires_at = NULL, created_at = now() WHERE spec_hash = 'viewer'`)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("a prepare job was queued while a viewer's job waits: %v", jobs)
	}
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = 'viewer'")
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Errorf("no prepare job on a free worker: %v", jobs)
	}
}

// A viewer is admitted beside a running prepare job that holds the only worker, and its job stops the prepare job,
// as it stops a helper.
func TestAViewerTakesThePrepareJobsWorker(t *testing.T) {
	r := newRig(t, nil)
	node := r.preparingNode(t)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at,
			output_version, cost, helper, prepare)
		VALUES ('rendition', '{}', 'prepare', 0, 0, 'running', $1, now() + interval '1 hour', $2, 4.5, true, true)`, node, playback.OutputVersion)
	j := r.jobs(t)
	admission, err := j.AdmitAt(context.Background(), r.spec, 0, r.user, "d")
	if err != nil {
		t.Fatal(err)
	}
	if admission.Reason != "" {
		t.Fatalf("a viewer was refused beside a prepare job: %+v", admission)
	}
	if _, _, err := j.ensure(context.Background(), r.spec, r.hash, psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if state := r.stringOf(t, "SELECT state FROM transcode_jobs WHERE spec_hash = 'rendition'"); state != "cancelled" {
		t.Errorf("the prepare job is %s after a viewer's job needed its worker", state)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'queued'", r.hash); n != 1 {
		t.Errorf("the viewer's job was not queued: %d", n)
	}
}

// Play selects a rendition only when it is made whole in its spec's current generation, under its own hash, and a
// selection starts its keep again. Its segments are counted in order: one recorded out of order does not move it on.
func TestOnlyAWholeCurrentRenditionIsSelected(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	hash := hex32("p")
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, kept_at)
		VALUES ($1, 's', 0, 3, now() - interval '20 days')`, hash)
	selected := func(hash string) bool {
		t.Helper()
		ok, err := SelectPrepared(ctx, r.pool, hash)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	job := claimed{Hash: hash}
	for _, n := range []int{1, 0, 1} {
		if selected(hash) {
			t.Fatalf("a rendition made to segment %d of 3 was selected", n)
		}
		if err := recordPrepared(ctx, r.pool, job, n); err != nil {
			t.Fatal(err)
		}
	}
	if made := r.count(t, "SELECT made FROM prepared_renditions"); made != 2 {
		t.Fatalf("made %d after segments 1, 0 and 1, want 2", made)
	}
	if err := recordPrepared(ctx, r.pool, job, 2); err != nil {
		t.Fatal(err)
	}
	r.exec(t, "UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	if !selected(hash) {
		t.Fatal("a whole rendition was not selected")
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 minute'"); n != 1 {
		t.Errorf("selecting the rendition did not start its keep again")
	}
	if selected(hex32("q")) {
		t.Errorf("another hash was selected")
	}
	r.exec(t, "INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)", hash)
	if selected(hash) {
		t.Errorf("a rendition of a generation that was removed was selected")
	}
}

// The sweep keeps a rendition for its own time, whether a viewer asked for it or not, past the day it keeps the
// segments of a spec nobody asked for; once that time has passed, or its file changed, it goes with its row.
func TestTheSweepKeepsAPreparedRenditionForItsOwnTime(t *testing.T) {
	st := store.NewPosix(t.TempDir())
	r := newRig(t, st)
	two := []int64{1000, 1000}
	unasked, asked, old, changed, plain := hex32("a"), hex32("b"), hex32("c"), hex32("d"), hex32("e")
	for hash, kept := range map[string]string{unasked: "now() - interval '2 days'", asked: "now() - interval '29 days'",
		old: "now() - interval '31 days'", changed: "'-infinity'"} {
		r.seedSpec(t, st, hash, two, -1)
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, 's', 0, 1, 1, now(), `+kept+`)`, hash)
	}
	r.viewerAt(t, asked, 25*time.Hour, false)
	r.seedSpec(t, st, plain, two, 25*time.Hour)
	log, _ := newLogs()
	if err := r.sweeper(st, 0, log).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{unasked, asked} {
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 2 || r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1", hash) != 1 {
			t.Errorf("a rendition inside its keep lost objects or its row: %v", left)
		}
	}
	for _, hash := range []string{old, changed, plain} {
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
			t.Errorf("spec %.1s was to go and keeps %v", hash, left)
		}
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash IN ($1, $2)", old, changed); n != 0 {
		t.Errorf("%d rows of removed renditions are left", n)
	}
}

// Over the budget, renditions made ahead go before what viewers made, however long ago a viewer asked, but not one a
// Play selected within the watched window.
func TestTheBudgetRemovesAPreparedRenditionFirst(t *testing.T) {
	three := []int64{1000, 1000, 1000}
	for _, c := range []struct {
		name     string
		kept     string
		goneHash string
	}{
		{"unselected", "now() - interval '1 hour'", hex32("p")},
		{"selected just now", "now()", hex32("v")},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := store.NewPosix(t.TempDir())
			r := newRig(t, st)
			prepared, viewed := hex32("p"), hex32("v")
			// The prepared spec was asked for more recently than the other: least recently asked for, the other would go.
			r.seedSpec(t, st, prepared, three, time.Hour)
			r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, 2, 2, now(), `+c.kept+`)`, prepared)
			r.seedSpec(t, st, viewed, three, 3*time.Hour)
			log, _ := newLogs()
			if err := r.sweeper(st, 3000, log).Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			for _, hash := range []string{prepared, viewed} {
				left := len(keysUnder(t, st, "segments/"+hash))
				if hash == c.goneHash && left != 0 || hash != c.goneHash && left != 3 {
					t.Errorf("spec %.1s keeps %d of 3 objects; the one to go was %.1s", hash, left, c.goneHash)
				}
			}
		})
	}
}

// A rendition whose jobs failed three times is not prepared again, until its file changes: the changed file's
// rendition is another, and the earlier one is let go at once.
func TestARenditionThatFailedIsTriedAgainOnlyForAChangedFile(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	w := r.preparer(r.location(t))
	r.pass(t, w)
	first := r.prepareJobs(t)
	if len(first) != 1 {
		t.Fatalf("prepare jobs: %v", first)
	}
	log, _ := newLogs()
	for range preparedAttempts {
		r.exec(t, "UPDATE transcode_jobs SET state = 'failed' WHERE prepare")
		w.preparationFailed(context.Background(), claimed{Hash: first[0]}, "the encode failed", log)
		r.pass(t, w)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("a rendition that failed %d times was queued again: %v", preparedAttempts, jobs)
	}
	r.refile(t)
	r.pass(t, w)
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 || jobs[0] == first[0] {
		t.Fatalf("the changed file's rendition was not queued: %v", jobs)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND kept_at = '-infinity'", first[0]); n != 1 {
		t.Errorf("the rendition of the file's earlier version is still kept")
	}
}

// Preparing never fills the made location past its budget: a rendition that would not fit beside what the store
// holds is not queued.
func TestARenditionIsPreparedOnlyWhenTheBudgetHoldsIt(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	r.exec(t, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 1000000)
		ON CONFLICT (name) DO UPDATE SET store_bytes = EXCLUDED.store_bytes`)
	w := r.preparer(r.location(t))
	w.Budget = 2000000
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("a rendition was queued over the budget: %v", jobs)
	}
	w.Budget = 1 << 40
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 {
		t.Errorf("no rendition was queued under a budget that holds it: %v", jobs)
	}
}

// A real prepare job gives a viewer its worker: the viewer is served, the prepare job is cancelled without counting
// as a failure, and the next pass goes on from the first segment it lacks to the film's end.
func TestAViewerStopsARunningPrepareJobWhichGoesOnLater(t *testing.T) {
	path := os.Getenv("PATH")
	slow(t) // The prepare job makes the film at its own speed, so it is still running when the viewer asks.
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	location := r.location(t)
	r.worker(t, func(w *Worker) { w.Prepare, w.SweepEvery = []string{location}, 200*time.Millisecond })
	waitFor(t, "the prepare job to have made a segment", 2*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE made >= 1") == 1
	})

	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(0), 0); err != nil {
		t.Fatalf("the viewer was not served beside a prepare job: %v", err)
	}
	if state := r.stringOf(t, "SELECT state FROM transcode_jobs WHERE prepare ORDER BY id LIMIT 1"); state != "cancelled" {
		t.Fatalf("the prepare job is %s after the viewer needed its worker", state)
	}
	made := r.count(t, "SELECT made FROM prepared_renditions")
	if attempts := r.count(t, "SELECT attempts FROM prepared_renditions"); attempts != 0 {
		t.Errorf("the cancelled prepare job counted as %d failed attempts", attempts)
	}

	t.Setenv("PATH", path) // The rest at full speed.
	if err := j.Stop(context.Background(), r.user, psid(0), "device", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rendition to be made whole", 3*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 1
	})
	waitFor(t, "a prepare job that went on from the first segment it lacked to end", time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare AND start_segment = $1 AND state = 'done'", made) == 1
	})
}
