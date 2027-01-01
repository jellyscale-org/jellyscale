//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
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

// preparer is a worker that only runs the preparer's passes, for the locations given, with a generous default budget.
func (r *rig) preparer(locations ...string) *Worker {
	return &Worker{Pool: r.pool, Log: r.log, Prepare: locations, Budget: 1 << 40}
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
	if !made.Prepared || made.AudioIndex != -1 || made.AudioBitrate != 0 || made.Source != db.CompactID(uhd) || made.Height > 1080 || made.ToneMap == "" || start != 0 {
		t.Errorf("the first rendition is not the 4K HDR film's separate video-only 1080p SDR rendition from its start: %+v at %d", made, start)
	}
	if made.Hash() != jobs[0] || r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND made = 0 AND ready_at IS NULL", jobs[0]) != 1 {
		t.Errorf("the rendition's row does not follow its job %s", jobs[0])
	}

	r.pass(t, w)
	if again := r.prepareJobs(t); len(again) != 1 {
		t.Errorf("a pass with one queued queued another: %v", again)
	}
	// Mark the 4K HDR video-only rendition ready -> next pass queues its default audio-only rendition.
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	nextAudio := r.prepareJobs(t)
	if len(nextAudio) != 1 || nextAudio[0] == jobs[0] {
		t.Fatalf("after the first video was made the next pass queued %v, want its default audio rendition", nextAudio)
	}
	if err := r.pool.QueryRow(context.Background(), `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &made); err != nil || !made.AudioOnly || made.Source != db.CompactID(uhd) {
		t.Errorf("the second queued rendition is not the 4K HDR film's audio-only rendition: %+v (%v)", made, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	next := r.prepareJobs(t)
	if len(next) != 1 || next[0] == jobs[0] || next[0] == nextAudio[0] {
		t.Fatalf("after the first film was made the next pass queued %v, want the 1080p HDR version's video", next)
	}
	if err := r.pool.QueryRow(context.Background(), `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &made); err != nil || !made.Prepared || made.AudioIndex != -1 || made.Source != db.CompactID(second) {
		t.Errorf("the second film's first rendition is not the 1080p HDR version's video-only rendition: %+v (%v)", made, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	if err := r.pool.QueryRow(context.Background(), `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &made); err != nil || !made.AudioOnly || made.Source != db.CompactID(second) {
		t.Errorf("the second film's second rendition is not its audio-only rendition: %+v (%v)", made, err)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	r.pass(t, w)
	if left := r.prepareJobs(t); len(left) != 0 {
		t.Errorf("the 1080p SDR version was queued: %v", left)
	}
}

func TestPreparePrioritizesDemandedAndPartialRowsAheadOfFreshBulk(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	first := r.spec.Source
	r.readAs(t, first, uhdHDR)
	second := uuid.NewString()
	secondVersion := filmVersion(t)
	r.addFilm(t, second, secondVersion, media.Reading{}, nil)
	r.readAs(t, second, uhdHDR)
	loc := r.location(t)

	copies, err := collection.CopiesIn(context.Background(), r.pool, []string{loc})
	if err != nil {
		t.Fatal(err)
	}
	var secondHash, secondSource string
	for _, found := range copies {
		if found.ID == second {
			made, ok := PreparedSpecForAudio(found.VersionID, found.Copy, 90000*10_000, true, 1)
			if !ok {
				t.Fatal("PreparedSpecForAudio returned ok=false")
			}
			secondHash, secondSource = made.Hash(), made.Source
		}
	}
	if secondHash == "" {
		t.Fatal("could not find second copy")
	}
	// Seed an unready re-demanded row for the second copy while the first copy has no row yet.
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, kept_at)
		VALUES ($1, $2, 0, 23, 0, now())`, secondHash, secondSource)

	w := r.preparer(loc)
	r.pass(t, w)
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 || jobs[0] != secondHash {
		t.Fatalf("prepareJobs = %v, want re-demanded [%s] ahead of fresh bulk copy", jobs, secondHash)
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
	admission, err := j.LookAt(context.Background(), r.spec, 0, r.user, "d")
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
		ok := false
		err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			var err error
			ok, err = SelectPreparedIn(ctx, tx, hash)
			return err
		})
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
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1", changed); n != 0 {
		t.Errorf("gone file version's row is still present: %d", n)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NOT NULL AND ready_at IS NULL AND made = 0", old); n != 1 {
		t.Errorf("30-day expired rendition was not tombstoned (count=%d)", n)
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
	if jobs := r.prepareJobs(t); slices.Contains(jobs, first[0]) {
		t.Fatalf("a rendition that failed %d times was queued again: %v", preparedAttempts, jobs)
	}
	// Clear any independent audio prepare job queued after the video failed so
	// refile's new video rendition can be queued next.
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash <> $1", first[0])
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
	r.worker(t, func(w *Worker) { w.Prepare, w.Budget, w.SweepEvery = []string{location}, 1<<40, 200*time.Millisecond })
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

// preparedSpecFor returns the prepared separate video-only Spec for the first copy in the rig's location.
func (r *rig) preparedSpecFor(t *testing.T, sourceID string) playback.Spec {
	t.Helper()
	copies, err := collection.CopiesIn(context.Background(), r.pool, []string{r.location(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, found := range copies {
		if db.CompactID(found.ID) != db.CompactID(sourceID) {
			continue
		}
		_, length, measured, _, err := collection.PictureLength(context.Background(), r.pool, found.VersionID, found.Reading.Picture, found.LengthMs)
		if err != nil {
			t.Fatal(err)
		}
		made, ok := PreparedVideoSpec(found.VersionID, found.Copy, length, measured)
		if !ok {
			t.Fatalf("source %s is not a prepared candidate", sourceID)
		}
		return made
	}
	t.Fatalf("source %s not found in %s", sourceID, r.location(t))
	return playback.Spec{}
}

// When no worker is free, or when the rendition already has a live job, queuePrepared must not commit a phantom
// prepared_renditions row.
func TestNoPreparedRowIsCommittedWhenNoWorkerIsFreeOrTaken(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	w := r.preparer(r.location(t))

	// No worker registered at all.
	r.pass(t, w)
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared_renditions rows committed with no worker registered", n)
	}

	// Only worker is busy with a viewer job.
	node := r.preparingNode(t)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost)
		VALUES ('viewer', '{}', 'owner', 0, 0, 'running', $1, now() + interval '1 hour', $2, 0.8)`, node, playback.OutputVersion)
	r.pass(t, w)
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared_renditions rows committed with no free worker", n)
	}

	// Worker is free, but a live viewer job already exists for the prepared hash.
	made := r.preparedSpecFor(t, r.spec.Source)
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = 'viewer'")
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost)
		VALUES ($1, '{}', 'owner', 0, 0, 'running', $2, now() + interval '1 hour', $3, 3.6)`, made.Hash(), node, playback.OutputVersion)
	r.pass(t, w)
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared_renditions rows committed when the hash already had a live job", n)
	}
}

// A prepared_renditions row whose generation lags spec_generations is due again (even if ready_at was set or
// attempts reached the cap) and resets generation, made, ready_at, kept_at, attempts and error to resume from 0.
func TestStaleGenerationIsDueAndResumesFromZero(t *testing.T) {
	for name, ready := range map[string]bool{"ready row": true, "partial row": false} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.preparingNode(t)
			r.readAs(t, r.spec.Source, uhdHDR)
			made := r.preparedSpecFor(t, r.spec.Source)
			hash := made.Hash()
			layout := playback.EncodedLayout(made.LengthMs * 10_000)

			if ready {
				r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at, attempts, error)
					VALUES ($1, $2, 0, $3, $3, now() - interval '10 days', now() - interval '10 days', $4, 'old error')`,
					hash, made.Source, layout.Count(), preparedAttempts)
			} else {
				r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at, attempts, error)
					VALUES ($1, $2, 0, $3, 5, NULL, now() - interval '10 days', 2, 'old error')`,
					hash, made.Source, layout.Count())
			}
			r.exec(t, `INSERT INTO spec_generations (spec_hash, generation) VALUES ($1, 1)`, hash)

			r.pass(t, r.preparer(r.location(t)))
			if jobs := r.prepareJobs(t); len(jobs) != 1 || jobs[0] != hash {
				t.Fatalf("prepare jobs = %v, want [%s]", jobs, hash)
			}
			var start, jobGen int
			if err := r.pool.QueryRow(context.Background(), `SELECT start_segment, generation FROM transcode_jobs WHERE prepare AND spec_hash = $1`, hash).Scan(&start, &jobGen); err != nil {
				t.Fatal(err)
			}
			if start != 0 || jobGen != 1 {
				t.Errorf("queued prepare job at start=%d gen=%d, want start=0 gen=1", start, jobGen)
			}
			var rowGen, rowMade, attempts int
			var readyAt *time.Time
			var keptAt time.Time
			var rowErr *string
			if err := r.pool.QueryRow(context.Background(), `SELECT generation, made, ready_at, kept_at, attempts, error FROM prepared_renditions WHERE spec_hash = $1`, hash).
				Scan(&rowGen, &rowMade, &readyAt, &keptAt, &attempts, &rowErr); err != nil {
				t.Fatal(err)
			}
			if rowGen != 1 || rowMade != 0 || readyAt != nil || attempts != 0 || rowErr != nil || time.Since(keptAt) > time.Minute {
				t.Errorf("stale row not reset: gen=%d made=%d ready=%v attempts=%d err=%v kept=%v", rowGen, rowMade, readyAt, attempts, rowErr, keptAt)
			}
		})
	}
}

// If a rendition's segment count shrinks to or below made while ready_at is NULL, queuePrepared marks it ready,
// updates segments and kept_at, and moves on to the next due film instead of starving the queue.
func TestShrunkenSegmentCountBecomesReadyAndQueuesNextFilm(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	second := uuid.NewString()
	r.addFilm(t, second, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, second, hdHDR)

	first := r.preparedSpecFor(t, r.spec.Source)
	next := r.preparedSpecFor(t, second)
	segments := playback.EncodedLayout(first.LengthMs * 10_000).Count()
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, $4, NULL, now() - interval '20 days')`, first.Hash(), first.Source, segments+5, segments)
	// Seed the first film's default audio-only rendition as ready so the pass
	// advances directly to the next film after promoting the shrunken video row.
	copies, err := collection.CopiesIn(context.Background(), r.pool, []string{r.location(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, found := range copies {
		if db.CompactID(found.ID) != db.CompactID(r.spec.Source) {
			continue
		}
		if audio, ok := PreparedAudioSpecForTrack(found.VersionID, found.Copy, first.LengthMs*10_000, true, 1); ok {
			r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, $2, 0, $3, $3, now(), now())`, audio.Hash(), audio.Source, segments)
		}
	}

	r.pass(t, r.preparer(r.location(t)))
	var gotSegments int
	var readyAt *time.Time
	var keptAt time.Time
	if err := r.pool.QueryRow(context.Background(), `SELECT segments, ready_at, kept_at FROM prepared_renditions WHERE spec_hash = $1`, first.Hash()).
		Scan(&gotSegments, &readyAt, &keptAt); err != nil {
		t.Fatal(err)
	}
	if gotSegments != segments || readyAt == nil || time.Since(keptAt) > time.Minute {
		t.Errorf("shrunken rendition not marked ready: segments=%d ready=%v kept=%v", gotSegments, readyAt, keptAt)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 1 || jobs[0] != next.Hash() {
		t.Errorf("prepare jobs = %v, want next film [%s]", jobs, next.Hash())
	}
}

// Resuming an unready rendition refreshes kept_at so it does not age out while being completed.
func TestResumingUnreadyRenditionRefreshesKeptAt(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	segments := playback.EncodedLayout(made.LengthMs * 10_000).Count()
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
		VALUES ($1, $2, 0, $3, 3, NULL, now() - interval '25 days')`, made.Hash(), made.Source, segments)

	r.pass(t, r.preparer(r.location(t)))
	if n := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE prepare AND spec_hash = $1 AND start_segment = 3`, made.Hash()); n != 1 {
		t.Fatalf("did not resume unready rendition at segment 3: count=%d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND kept_at > now() - interval '1 minute'`, made.Hash()); n != 1 {
		t.Errorf("kept_at was not refreshed when resuming unready rendition")
	}
}

// A prepare job crossing pre-existing segments in the store writes through them in one ffmpeg run instead of
// stopping on w.stored and thrashing one segment per pass.
func TestAPrepareJobWritesThroughPreexistingSegmentsInOneRun(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	// Seed pre-existing segments in generation 0 (as if a viewer played a range after eviction, or after DB restore).
	r.sweptElsewhere(t)
	for _, seg := range []int{2, 3, 4} {
		if err := r.segments.Put(context.Background(), pieceKey(made.Hash(), 0, seg), bytes.NewReader([]byte("stale"))); err != nil {
			t.Fatal(err)
		}
	}
	location := r.location(t)
	r.worker(t, func(w *Worker) { w.Prepare, w.Budget, w.SweepEvery = []string{location}, 1<<40, 200*time.Millisecond })
	waitFor(t, "the prepare job to finish the whole rendition", 2*time.Minute, func() bool {
		ready := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL", made.Hash()) == 1
		active := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare AND spec_hash = $1 AND state IN ('queued', 'running')", made.Hash())
		return ready && active == 0
	})
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE prepare AND spec_hash = $1", made.Hash()); n != 1 {
		t.Errorf("%d prepare jobs ran across pre-existing segments, want 1", n)
	}
	var state string
	if err := r.pool.QueryRow(context.Background(), "SELECT state FROM transcode_jobs WHERE prepare AND spec_hash = $1", made.Hash()).Scan(&state); err != nil || state != "done" {
		t.Errorf("prepare job state = %s (%v), want done", state, err)
	}
}

// A struggling viewer's helper preempts a running prepare job when no other worker has room, notifying preemptHint,
// and leaves the prepare job alone when an idle worker already has room.
func TestAHelperPreemptsARunningPrepareJob(t *testing.T) {
	t.Run("preempts prepare job on the only partner worker and notifies preemptHint", func(t *testing.T) {
		r := newRig(t, nil)
		ctx := context.Background()
		r.addNode(t, "a", 4, playback.OutputVersion)
		r.addNode(t, "b", 4, playback.OutputVersion)
		spec := r.costSpec(t, "hdr4k")
		mainID := r.addJob(t, spec, "running", "a", false, 0)
		r.watchedBy(t, spec, "device")
		var prepID int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at,
				output_version, cost, helper, prepare)
			VALUES ('rendition', '{}', 'prepare', 0, 0, 'running', 'b', now() + interval '1 hour', $1, 4.5, true, true) RETURNING id`, playback.OutputVersion).Scan(&prepID); err != nil {
			t.Fatal(err)
		}

		conn, err := r.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
			t.Fatal(err)
		}

		wa := &Worker{Pool: r.pool, ID: "a", Cores: 4}
		done, noRoom, err := wa.tryHelper(ctx, claimed{ID: mainID, Hash: spec.Hash(), Spec: spec}, 3, 12)
		if err != nil || !done || noRoom {
			t.Fatalf("tryHelper = (done=%v, noRoom=%v, err=%v), want (true, false, nil)", done, noRoom, err)
		}
		if got := r.state(t, prepID); got != "cancelled" {
			t.Errorf("prepare job state = %s, want cancelled", got)
		}
		if n := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper AND NOT prepare AND state = 'queued'`, spec.Hash()); n != 1 {
			t.Errorf("%d helper jobs queued, want 1", n)
		}
		// Verify preemptHint was sent.
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		gotPreempt := false
		for !gotPreempt {
			n, err := conn.Conn().WaitForNotification(waitCtx)
			if err != nil {
				t.Fatalf("did not receive preemptHint notification: %v", err)
			}
			if n.Payload == preemptHint {
				gotPreempt = true
			}
		}
	})

	t.Run("keeps prepare job when another idle worker holds the helper", func(t *testing.T) {
		r := newRig(t, nil)
		ctx := context.Background()
		r.addNode(t, "a", 4, playback.OutputVersion)
		r.addNode(t, "b", 4, playback.OutputVersion)
		r.addNode(t, "c", 4, playback.OutputVersion)
		spec := r.costSpec(t, "hdr4k")
		mainID := r.addJob(t, spec, "running", "a", false, 0)
		r.watchedBy(t, spec, "device")
		var prepID int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at,
				output_version, cost, helper, prepare)
			VALUES ('rendition', '{}', 'prepare', 0, 0, 'running', 'b', now() + interval '1 hour', $1, 4.5, true, true) RETURNING id`, playback.OutputVersion).Scan(&prepID); err != nil {
			t.Fatal(err)
		}
		wa := &Worker{Pool: r.pool, ID: "a", Cores: 4}
		done, noRoom, err := wa.tryHelper(ctx, claimed{ID: mainID, Hash: spec.Hash(), Spec: spec}, 3, 12)
		if err != nil || !done || noRoom {
			t.Fatalf("tryHelper = (done=%v, noRoom=%v, err=%v), want (true, false, nil)", done, noRoom, err)
		}
		if got := r.state(t, prepID); got != "running" {
			t.Errorf("prepare job state = %s, want running when idle worker c was free", got)
		}
	})
}

// Even on a large worker with plenty of spare cores beside a cheap viewer copy, a prepare job is neither queued
// nor claimed on a busy worker.
func TestAPrepareJobNeverColocatesOnALargeBusyWorker(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.addNode(t, "big", 8, playback.OutputVersion)
	r.readAs(t, r.spec.Source, uhdHDR)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost)
		VALUES ('viewer-copy', '{"Copy":true}', 'owner', 0, 0, 'running', 'big', now() + interval '1 hour', $1, $2)`, playback.OutputVersion, playback.CopyCost)

	w := r.preparer(r.location(t))
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("prepare job queued on busy 8-core worker: %v", jobs)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared_renditions rows committed on busy worker", n)
	}

	// Even if a prepare job is already queued, the busy 8-core worker must refuse to claim it.
	made := r.preparedSpecFor(t, r.spec.Source)
	raw, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, helper, prepare, output_version, cost, memory, scratch)
		VALUES ($1, $2, 'prepare', 0, 0, 'queued', true, true, $3, $4, 1, 1)`, made.Hash(), raw, playback.OutputVersion, made.Cost())
	if _, ok, err := (&Worker{Pool: r.pool, ID: "big", Cores: 8}).claim(ctx); err != nil || ok {
		t.Errorf("busy 8-core worker claimed queued prepare job: ok=%v err=%v", ok, err)
	}
}

// A viewer resuming an evicted prepared spec is isolated from a running prepare job of the same hash:
// ensureVersion does not join it, keepHelpers never marks it kept, preemptHelpers preempts it immediately,
// and Jobs.Stop does not cancel a prepare job.
func TestAViewerResumingAnEvictedPreparedSpecIsIsolatedFromPrepareJobs(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.addNode(t, "a", 6, playback.OutputVersion)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	hash := made.Hash()
	raw, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}

	insertPrepare := func(worker string) int64 {
		t.Helper()
		var id int64
		if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at,
				output_version, cost, helper, prepare)
			VALUES ($1, $2, 'prepare', 0, 1, 'running', $3, now() + interval '1 hour', $4, $5, true, true) RETURNING id`,
			hash, raw, worker, playback.OutputVersion, made.Cost()).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	prepID := insertPrepare("a")
	j := r.jobs(t)
	v := r.viewer(psid(0))
	if err := j.Watch(ctx, v, hash, 0); err != nil {
		t.Fatal(err)
	}
	// keepHelpers must not mark the prepare job as kept even though a viewer is watching hash at segment 0.
	_, capJobs, err := readCapacity(ctx, r.pool, capQuery{Filter: "true", Queue: queueTimeout, OutputVersion: playback.OutputVersion})
	if err != nil {
		t.Fatal(err)
	}
	for _, cj := range capJobs {
		if cj.ID == prepID && cj.Kept {
			t.Errorf("keepHelpers marked prepare job %d as Kept", prepID)
		}
	}
	// ensure for init (-1) must not join the prepare job; it queues a viewer job and preempts the prepare job of the same spec.
	viewerJob, created, err := j.ensure(ctx, made, hash, psid(0), -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !created || viewerJob == prepID {
		t.Fatalf("ensure(-1) joined prepare job %d instead of creating a viewer job (got id=%d created=%v)", prepID, viewerJob, created)
	}
	if got := r.state(t, prepID); got != "cancelled" {
		t.Errorf("prepare job of same spec state = %s, want cancelled immediately", got)
	}

	// Stopping the viewer cancels its own job but must not cancel another running prepare job of the same hash.
	r.addNode(t, "b", 6, playback.OutputVersion)
	prep2 := insertPrepare("b")
	if err := j.Stop(ctx, r.user, psid(0), "device", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.state(t, viewerJob); got != "cancelled" {
		t.Errorf("viewer job state after Stop = %s, want cancelled", got)
	}
	if got := r.state(t, prep2); got != "running" {
		t.Errorf("prepare job state after viewer Stop = %s, want running", got)
	}

	// A new viewer asking for segment 0 must also not join prep2.
	v2 := r.viewer(psid(1))
	if err := j.Watch(ctx, v2, hash, 0); err != nil {
		t.Fatal(err)
	}
	r.exec(t, "DELETE FROM transcode_nodes WHERE id = 'a'")
	viewerJob2, created2, err := j.ensure(ctx, made, hash, psid(1), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !created2 || viewerJob2 == prep2 {
		t.Fatalf("ensure(0) joined prepare job %d instead of creating a viewer job (got id=%d created=%v)", prep2, viewerJob2, created2)
	}
	if got := r.state(t, prep2); got != "cancelled" {
		t.Errorf("prepare job 2 state = %s, want cancelled immediately", got)
	}
}

// Queued prepare jobs are not scaling demand and must be excluded from Prometheus queue metrics; a running
// prepare job's busy cores must not exceed the worker's registered cores.
func TestQueuedPrepareJobIsExcludedFromQueueMetrics(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	raw, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, helper, prepare, output_version, cost)
		VALUES ($1, $2, 'prepare', 0, 0, 'queued', true, true, $3, $4)`, made.Hash(), raw, playback.OutputVersion, made.Cost())

	w := &Worker{Pool: r.pool, ID: "small", Cores: 2, Segments: r.segments, Log: r.log}
	text := scrape(t, w)
	if got := value(text, "jellyscale_transcode_queue_depth"); got != 0 {
		t.Errorf("jellyscale_transcode_queue_depth = %v with only a prepare job queued, want 0", got)
	}
	if got := value(text, "jellyscale_transcode_queue_cores"); got != 0 {
		t.Errorf("jellyscale_transcode_queue_cores = %v with only a prepare job queued, want 0", got)
	}
	w.track(claimed{ID: 42, Prepare: true, Helper: true, Spec: made})
	text = scrape(t, w)
	if got := value(text, "jellyscale_transcode_cores_busy"); got > 2 {
		t.Errorf("jellyscale_transcode_cores_busy = %v on a 2-core worker running a prepare job, want <= 2", got)
	}
}

// The database enforces prepared-rendition invariants at the schema level.
func TestPreparedSchemaCheckConstraints(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	bad := map[string]string{
		"prepare without helper": `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, prepare, output_version)
			VALUES ('h', '{}', 'prepare', 0, 0, false, true, 14)`,
		"zero segments":              `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments) VALUES ('h1', 's', 0, 0)`,
		"negative made":              `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made) VALUES ('h2', 's', 0, 5, -1)`,
		"negative attempts":          `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, attempts) VALUES ('h3', 's', 0, 5, -1)`,
		"negative generation":        `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments) VALUES ('h4', 's', -1, 5)`,
		"ready with made < segments": `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at) VALUES ('h5', 's', 0, 5, 3, now())`,
		"evicted and ready at once":  `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, evicted_at) VALUES ('h6', 's', 0, 5, 5, now(), now())`,
	}
	for name, sql := range bad {
		if _, err := r.pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: invalid row was accepted by the database", name)
		}
	}
}

// Preparation refuses to queue anything when Worker.Budget is 0, so a misconfigured worker never prepares unboundedly.
func TestPreparingRefusesToQueueWithoutBudget(t *testing.T) {
	r := newRig(t, nil)
	r.preparingNode(t)
	r.readAs(t, r.spec.Source, uhdHDR)
	log, buf := newLogs()
	w := &Worker{Pool: r.pool, Log: log, Prepare: []string{r.location(t)}, Budget: 0}
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("queued prepare jobs with Budget == 0: %v", jobs)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared_renditions rows committed with Budget == 0", n)
	}
	if !strings.Contains(buf.String(), "made.budget is not set") {
		t.Errorf("expected operator warning about missing made.budget, got: %s", buf.String())
	}
}

// 30-day expiry and budget eviction tombstone prepared_renditions instead of deleting it so prepare() does not
// immediately re-encode unwatched films. Re-preparation resumes only on genuine Play demand (DemandPreparedIn) or
// when the film file changes.
func TestEvictedPreparedRenditionDoesNotChurnAndRepreparesOnlyOnDemandOrFileChange(t *testing.T) {
	t.Run("30-day expiry tombstones and stops churn until genuine Play demand", func(t *testing.T) {
		st := store.NewPosix(t.TempDir())
		r := newRig(t, st)
		r.preparingNode(t)
		r.readAs(t, r.spec.Source, uhdHDR)
		copies, err := collection.CopiesIn(context.Background(), r.pool, []string{r.location(t)})
		if err != nil || len(copies) != 1 {
			t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
		}
		made, ok := PreparedVideoSpec(copies[0].VersionID, copies[0].Copy, 90_000*10_000, true)
		if !ok {
			t.Fatal("PreparedVideoSpec returned false")
		}
		audioSpec, ok := PreparedAudioSpecForTrack(copies[0].VersionID, copies[0].Copy, 90_000*10_000, true, 1)
		if !ok {
			t.Fatal("PreparedAudioSpecForTrack returned false")
		}
		hash := made.Hash()
		segments := playback.EncodedLayout(made.LengthMs * 10_000).Count()

		r.seedSpec(t, st, hash, []int64{1000, 1000}, -1)
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now() - interval '31 days', now() - interval '31 days')`, hash, made.Source, segments)
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now() - interval '31 days', now() - interval '31 days')`, audioSpec.Hash(), audioSpec.Source, segments)

		log, _ := newLogs()
		if err := r.sweeper(st, 0, log).Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
			t.Fatalf("expired rendition kept objects: %v", left)
		}
		if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NOT NULL AND ready_at IS NULL AND made = 0`, hash); n != 1 {
			t.Fatalf("expired rendition was not tombstoned")
		}

		// Subsequent preparer passes must not re-encode the unwatched film.
		w := r.preparer(r.location(t))
		r.pass(t, w)
		r.pass(t, w)
		if jobs := r.prepareJobs(t); len(jobs) != 0 {
			t.Fatalf("expired rendition was immediately re-prepared without demand: %v", jobs)
		}

		// Genuine Play demand clears the tombstone (returning false since it is not ready yet) and lets the next pass re-prepare it.
		selected := false
		err = pgx.BeginFunc(context.Background(), r.pool, func(tx pgx.Tx) error {
			var err error
			selected, err = SelectPreparedIn(context.Background(), tx, hash)
			if err != nil || selected {
				return err
			}
			return DemandPreparedIn(context.Background(), tx, hash)
		})
		if err != nil || selected {
			t.Fatalf("SelectPreparedIn/DemandPreparedIn on tombstoned rendition = (%v, %v), want (false, nil)", selected, err)
		}
		r.pass(t, w)
		if jobs := r.prepareJobs(t); len(jobs) != 1 || jobs[0] != hash {
			t.Fatalf("after genuine demand, prepare jobs = %v, want [%s]", jobs, hash)
		}
		var start, gen int
		if err := r.pool.QueryRow(context.Background(), `SELECT start_segment, generation FROM transcode_jobs WHERE prepare AND spec_hash = $1`, hash).Scan(&start, &gen); err != nil {
			t.Fatal(err)
		}
		if start != 0 || gen != 1 {
			t.Errorf("re-prepared job at start=%d gen=%d, want start=0 gen=1", start, gen)
		}
	})

	t.Run("budget eviction tombstones and stops churn; changed file cleans tombstone and prepares fresh", func(t *testing.T) {
		st := store.NewPosix(t.TempDir())
		r := newRig(t, st)
		r.preparingNode(t)
		r.readAs(t, r.spec.Source, uhdHDR)
		copies, err := collection.CopiesIn(context.Background(), r.pool, []string{r.location(t)})
		if err != nil || len(copies) != 1 {
			t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
		}
		made, ok := PreparedVideoSpec(copies[0].VersionID, copies[0].Copy, 90_000*10_000, true)
		if !ok {
			t.Fatal("PreparedVideoSpec returned false")
		}
		audioSpec, ok := PreparedAudioSpecForTrack(copies[0].VersionID, copies[0].Copy, 90_000*10_000, true, 1)
		if !ok {
			t.Fatal("PreparedAudioSpecForTrack returned false")
		}
		hash := made.Hash()
		segments := playback.EncodedLayout(made.LengthMs * 10_000).Count()

		sizes := make([]int64, segments+1)
		for i := range sizes {
			sizes[i] = 1000
		}
		r.seedSpec(t, st, hash, sizes, time.Hour)
		r.seedSpec(t, st, audioSpec.Hash(), sizes, time.Hour)
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now() - interval '1 hour', now() - interval '1 hour')`, hash, made.Source, segments)
		r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
			VALUES ($1, $2, 0, $3, $3, now() - interval '1 hour', now() - interval '1 hour')`, audioSpec.Hash(), audioSpec.Source, segments)

		log, _ := newLogs()
		if err := r.sweeper(st, 1000, log).Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
			t.Fatalf("budget-evicted rendition kept objects: %v", left)
		}
		if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND evicted_at IS NOT NULL`, hash); n != 1 {
			t.Fatalf("budget-evicted rendition was not tombstoned")
		}

		// Even with plenty of budget now, the evicted unwatched film is not re-prepared.
		w := r.preparer(r.location(t))
		r.pass(t, w)
		if jobs := r.prepareJobs(t); len(jobs) != 0 {
			t.Fatalf("budget-evicted rendition was re-prepared without demand: %v", jobs)
		}

		// A changed file has a new hash: the old tombstone is deleted and the new file version is prepared.
		r.refile(t)
		r.pass(t, w)
		if jobs := r.prepareJobs(t); len(jobs) != 1 || jobs[0] == hash {
			t.Fatalf("changed file was not prepared under its new hash: %v", jobs)
		}
		if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1`, hash); n != 0 {
			t.Errorf("old file version's tombstone was not deleted")
		}
	})
}

// A rendition the budget has no room for beside what the store holds does not hold up the ones behind it: they are
// prepared meanwhile, the shortage is said once, and it is prepared as soon as the store holds little enough.
func TestARenditionWithNoRoomIsPassedOverSaidOnceAndPreparedWhenRoomFrees(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR) // 90 s (~142 MB ceiling of video)
	shorter := uuid.NewString()
	r.addFilm(t, shorter, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, shorter, hdHDR)
	r.exec(t, `UPDATE readings SET length_ms = 20000, video_end = 200000000
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, shorter) // 20 s (~31 MB ceiling)

	log, buf := newLogs()
	w := &Worker{Pool: r.pool, Log: log, Prepare: []string{r.location(t)}, Budget: 1 << 30}
	// 50 MB of room: enough for the 20 s film and either film's sound, not for the 90 s film's picture.
	r.exec(t, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1)`, w.Budget-50_000_000)
	outcomes := func(outcome string) float64 {
		var metric dto.Metric
		if err := preparedOutcomes.WithLabelValues(outcome).Write(&metric); err != nil {
			t.Fatal(err)
		}
		return metric.GetCounter().GetValue()
	}
	full, busy := outcomes("budget_full"), outcomes("no_idle_worker")

	// With no worker to take it, the pass ends at the first rendition that has room.
	r.pass(t, w)
	if got := outcomes("no_idle_worker") - busy; got != 1 {
		t.Errorf("no_idle_worker counted %v times in one pass, want 1", got)
	}
	r.preparingNode(t)

	finish := func() {
		r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
		r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now()")
	}
	seen := map[string]bool{}
	for i := range 3 {
		r.pass(t, w)
		jobs := r.prepareJobs(t)
		if len(jobs) != 1 || seen[jobs[0]] {
			t.Fatalf("pass %d: queued %v, want one rendition not prepared yet", i, jobs)
		}
		seen[jobs[0]] = true
		finish()
	}
	for range 3 {
		r.pass(t, w)
	}
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("queued %v with no room for what is left", jobs)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 3 {
		t.Errorf("%d prepared_renditions rows, want 3: none for the rendition with no room", n)
	}
	if got := outcomes("budget_full") - full; got != 1 {
		t.Errorf("budget_full counted %v times over the passes, want 1", got)
	}
	if got := strings.Count(buf.String(), "budget has no room"); got != 1 {
		t.Errorf("the shortage of room was logged %d times, want 1:\n%s", got, buf.String())
	}
	for _, want := range []string{"held_bytes=", "budget=1073741824"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, buf.String())
		}
	}

	r.exec(t, `UPDATE sweeps SET store_bytes = 0 WHERE name = 'segments'`)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 1 || seen[jobs[0]] {
		t.Fatalf("queued %v once room freed, want the rendition that had none", jobs)
	}
	large := r.prepareJobs(t)[0]
	finish()

	// Once it has had room, its being short again is said again.
	r.exec(t, `DELETE FROM prepared_renditions WHERE spec_hash = $1`, large)
	r.exec(t, `UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'`, w.Budget-50_000_000)
	r.pass(t, w)
	if got := outcomes("budget_full") - full; got != 2 {
		t.Errorf("budget_full counted %v times after the same rendition was short again, want 2", got)
	}
	r.exec(t, `UPDATE sweeps SET store_bytes = 0 WHERE name = 'segments'`)
	r.pass(t, w)
	finish()

	// A shortage that comes later, of another rendition, is said too.
	later := uuid.NewString()
	r.addFilm(t, later, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, later, uhdHDR)
	r.exec(t, `UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'`, w.Budget)
	r.pass(t, w)
	r.pass(t, w)
	if got := outcomes("budget_full") - full; got != 3 {
		t.Errorf("budget_full counted %v times after a third shortage, want 3", got)
	}
}

type blockedSegmentStore struct {
	store.Store
	target  string
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (s *blockedSegmentStore) Put(ctx context.Context, key string, body io.Reader) error {
	if strings.HasSuffix(key, "/"+s.target) {
		s.once.Do(func() { close(s.started) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Store.Put(ctx, key, body)
}

// Under a slow made store, a prepare job pauses ffmpeg at its lead bound rather than encoding the entire film into
// /tmp scratch unchecked, and resumes to completion once uploads proceed.
func TestAPrepareJobPausesFFmpegToBoundScratchUnderSlowStore(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	scratchDir := t.TempDir()
	blocked := &blockedSegmentStore{
		Store:   r.segments,
		target:  "0.mp4",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() {
		select {
		case <-blocked.release:
		default:
			close(blocked.release)
		}
	})
	location := r.location(t)
	var worker *Worker
	r.worker(t, func(w *Worker) {
		worker = w
		w.Segments = blocked
		w.Scratch = scratchDir
		w.Prepare = []string{location}
		w.Budget = 1 << 40
		w.Lead = 8 * time.Second // 2 segments ahead of next, out of 23 total
		w.SweepEvery = 200 * time.Millisecond
	})

	select {
	case <-blocked.started:
	case <-time.After(30 * time.Second):
		t.Fatal("prepare job never reached Put of segment 0")
	}

	// While Put(0.mp4) is blocked, ffmpeg must pause at the scratch limit instead of writing all 23 segments to /tmp.
	waitFor(t, "prepare ffmpeg to pause at its scratch limit", 30*time.Second, func() bool {
		text := scrape(t, worker)
		return strings.Contains(text, "jellyscale_transcode_job_paused{") && strings.Contains(text, "} 1\n")
	})
	files, err := filepath.Glob(filepath.Join(scratchDir, "job-*", "*.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) >= 12 {
		t.Errorf("prepare job wrote %d segments to scratch while Put(0) was blocked (lead=2 segments, total=23); scratch was not bounded", len(files))
	}

	// Releasing Put(0.mp4) lets ffmpeg resume and finish the whole rendition.
	close(blocked.release)
	waitFor(t, "prepare rendition to finish after store resumes", 2*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL", made.Hash()) == 1
	})
}

// An on-demand prepared job promotes its rendition when the worker records successful completion, with a fresh keep
// and no failure count.
func TestOnDemandPreparedJobPromotesOnWorkerCompletion(t *testing.T) {
	r := newRig(t, nil)
	const name = "prepared-on-demand.mp4"
	if err := testenv.MakeHDRFilm(filepath.Join(film(t), name), testenv.HDRFilm{Base: "pq", Seconds: 12}); err != nil {
		t.Fatal(err)
	}
	source := r.useFile(t, name)
	r.exec(t, `UPDATE readings SET video_end = $2
		WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, r.spec.Source, source.RunTimeTicks)
	made := r.preparedSpecFor(t, r.spec.Source)
	segments := playback.EncodedLayout(made.LengthMs * 10_000).Count()
	if segments != 3 {
		t.Fatalf("the shortened fixture has %d segments, want 3", segments)
	}
	if err := TrackPrepared(context.Background(), r.pool, made.Hash(), made.Source, segments); err != nil {
		t.Fatal(err)
	}
	r.spec, r.hash = made, made.Hash()
	r.worker(t, nil)
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(0), 0); err != nil {
		t.Fatalf("the viewer was not served by the on-demand prepared job: %v", err)
	}
	waitFor(t, "the on-demand prepared job to complete", 2*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT prepare AND state = 'done'", made.Hash()) == 1
	})
	waitFor(t, "the completed rendition to be promoted", 30*time.Second, func() bool {
		return r.count(t, `SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL
			AND generation = 0 AND made = $2 AND segments = $2 AND evicted_at IS NULL AND attempts = 0`, made.Hash(), segments) == 1
	})
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 1 {
		t.Fatalf("%d prepared rows after promotion, want one", n)
	}
}

// A watched on-demand prepared job that stalls is cancelled like a background prepare stall: it does not count
// toward the rendition's failed attempts.
func TestStalledOnDemandPreparedJobDoesNotCountAsAFailure(t *testing.T) {
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)
	made := r.preparedSpecFor(t, r.spec.Source)
	segments := playback.EncodedLayout(made.LengthMs * 10_000).Count()
	if err := TrackPrepared(context.Background(), r.pool, made.Hash(), made.Source, segments); err != nil {
		t.Fatal(err)
	}
	j := r.jobs(t)
	if err := j.Watch(context.Background(), r.viewerOf(0), made.Hash(), 0); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	priced, err := capOf(made)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := r.pool.QueryRow(context.Background(), `INSERT INTO transcode_jobs
		(spec_hash, spec, owner, start_segment, next_segment, state, output_version, cost, memory, scratch, generation)
		VALUES ($1, $2, $3, 0, 0, 'queued', $4, $5, $6, $7, 0) RETURNING id`,
		made.Hash(), raw, psid(0), playback.OutputVersion, made.Cost(), priced.Memory, priced.Scratch).Scan(&id); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexec sleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.spec, r.hash = made, made.Hash()
	r.worker(t, func(w *Worker) { w.Stall = time.Second })

	waitFor(t, "the watched on-demand prepared job to stall and end", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND state = 'cancelled'", id) == 1
	})
	if attempts := r.count(t, "SELECT attempts FROM prepared_renditions WHERE spec_hash = $1", made.Hash()); attempts != 0 {
		t.Errorf("a stalled on-demand prepared job counted %d failed attempts", attempts)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions WHERE spec_hash = $1 AND ready_at IS NOT NULL", made.Hash()); n != 0 {
		t.Error("a stalled on-demand prepared job promoted its rendition")
	}
}

// Opting a films location in via PrepareHDR is demand-driven: unwatched HDR
// films create zero speculative background jobs (in AV1 or HEVC), 4K SDR is
// never prepared as HDR, and once real Play demand records an unready
// prepared_renditions row (for either AV1 or HEVC), the background preparer
// enforces RoomForPrepared against made.budget and completes both codecs on
// idle workers.
func TestPrepareHDROptInPreparesOnlyPQAndHLGAndRespectsBudget(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.preparingNode(t)
	uhdPQ := r.spec.Source
	r.readAs(t, uhdPQ, uhdHDR)

	uhdSDRSrc := uuid.NewString()
	r.addFilm(t, uhdSDRSrc, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, uhdSDRSrc, uhdSDR)

	hdHLGSrc := uuid.NewString()
	r.addFilm(t, hdHLGSrc, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, hdHLGSrc, media.Picture{Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, Transfer: playback.HLG})

	location := r.location(t)
	w := &Worker{Pool: r.pool, Log: r.log, PrepareHDR: []string{location}, Budget: 1 << 40}

	// 1. Zero viewer demand -> zero speculative HDR prepare jobs (neither AV1 nor HEVC).
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("PrepareHDR speculatively queued jobs with zero viewer demand: %v", jobs)
	}
	if n := r.count(t, "SELECT count(*) FROM prepared_renditions"); n != 0 {
		t.Fatalf("%d prepared rows written with zero viewer demand", n)
	}

	// 2. Real Play demand (TrackPrepared) records interrupted 4K PQ AV1 and 1080p HLG HEVC rows.
	copies, err := collection.CopiesIn(ctx, r.pool, []string{location})
	if err != nil {
		t.Fatal(err)
	}
	var wantPQAV1, wantHLGHEVC playback.Spec
	for _, c := range copies {
		switch db.CompactID(c.ID) {
		case db.CompactID(uhdPQ):
			var ok bool
			wantPQAV1, ok = PreparedHDRSpec(c.VersionID, c.Copy, 90_000*10_000, true, "av1")
			if !ok {
				t.Fatal("PreparedHDRSpec(uhdPQ, av1) returned false")
			}
		case db.CompactID(hdHLGSrc):
			var ok bool
			wantHLGHEVC, ok = PreparedHDRSpec(c.VersionID, c.Copy, 90_000*10_000, true, "hevc")
			if !ok {
				t.Fatal("PreparedHDRSpec(hdHLGSrc, hevc) returned false")
			}
		case db.CompactID(uhdSDRSrc):
			for _, codec := range playback.HDRCodecs() {
				if _, ok := PreparedHDRSpec(c.VersionID, c.Copy, 90_000*10_000, true, codec); ok {
					t.Fatalf("PreparedHDRSpec unexpectedly accepted 4K SDR for %s", codec)
				}
			}
		}
	}
	if err := TrackPrepared(ctx, r.pool, wantPQAV1.Hash(), wantPQAV1.Source, playback.EncodedLayout(90_000*10_000).Count()); err != nil {
		t.Fatal(err)
	}
	if err := TrackPrepared(ctx, r.pool, wantHLGHEVC.Hash(), wantHLGHEVC.Source, playback.EncodedLayout(90_000*10_000).Count()); err != nil {
		t.Fatal(err)
	}

	// 3. Budget below the 4K HDR rendition ceiling prepares nothing.
	r.exec(t, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 1000000)
		ON CONFLICT (name) DO UPDATE SET store_bytes = EXCLUDED.store_bytes`)
	w.Budget = 2_000_000
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("4K HDR prepare job queued over budget: %v", jobs)
	}

	// 4. With enough budget, both demanded HDR codecs (4K PQ AV1 and 1080p HLG HEVC) queue and complete.
	w.Budget = 1 << 40
	r.pass(t, w)
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("prepare jobs after first demanded HDR pass = %v, want 1", jobs)
	}
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT spec FROM transcode_jobs WHERE prepare`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var first playback.Spec
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatal(err)
	}
	if !first.Prepared || !first.HDRReencode() || first.VideoCodec != "av1" ||
		first.HDR != playback.PQ || first.Width != 3840 || first.Height != 2160 || first.Source != db.CompactID(uhdPQ) {
		t.Errorf("first prepared HDR spec = %+v, want 4K PQ av1", first)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1", first.Hash())

	r.pass(t, w)
	next := r.prepareJobs(t)
	if len(next) != 1 {
		t.Fatalf("prepare jobs after second demanded HDR pass = %v, want 1", next)
	}
	if err := r.pool.QueryRow(ctx, `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var second playback.Spec
	if err := json.Unmarshal(raw, &second); err != nil {
		t.Fatal(err)
	}
	if !second.Prepared || !second.HDRReencode() || second.VideoCodec != "hevc" || second.HDR != playback.HLG ||
		second.Width != 1920 || second.Height != 1080 || second.Source != db.CompactID(hdHLGSrc) {
		t.Errorf("second prepared HDR spec = %+v, want 1080p HLG hevc", second)
	}
	r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
	r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1", second.Hash())

	// No other undemanded codec or 4K SDR copy is queued.
	r.pass(t, w)
	if left := r.prepareJobs(t); len(left) != 0 {
		t.Errorf("undemanded HDR codec or 4K SDR version was queued: %v", left)
	}
}

// Idle-only admission and active-playback yield for demanded 4K HDR prepared
// renditions using fakeKernel and an explicit deterministic clock, plus
// Prometheus scrape verification of store budget and prepared rendition states.
func TestPreparedHDRIdleAdmissionYieldsToActivePlaybackWithFakeClock(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.readAs(t, r.spec.Source, uhdHDR)

	copies, err := collection.CopiesIn(ctx, r.pool, []string{r.location(t)})
	if err != nil || len(copies) != 1 {
		t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
	}
	demanded, ok := PreparedHDRSpec(copies[0].VersionID, copies[0].Copy, 90_000*10_000, true, "av1")
	if !ok {
		t.Fatal("PreparedHDRSpec returned false")
	}
	if err := TrackPrepared(ctx, r.pool, demanded.Hash(), demanded.Source, playback.EncodedLayout(90_000*10_000).Count()); err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	kernel := &fakeKernel{cpus: 8, bound: boundCPUSet, probe: 1.0}
	w := &Worker{
		ID: "idle-hdr-worker", Pool: r.pool, Log: r.log, Kernel: kernel,
		Segments: r.segments, Budget: 20 * playback.GiB,
		MemoryBudget: 8 * playback.GiB, ScratchBudget: 64 * playback.GiB,
		PrepareHDR: []string{r.location(t)},
	}
	cores, slots := w.registered()
	memB, scratchB := w.budgets()
	r.exec(t, `INSERT INTO transcode_nodes (id, roles, cores, slots, start_cores, seen_at, output_version, memory_budget, scratch_budget)
		VALUES ($1, 'worker', $2, $3, $2, now() + interval '1 hour', $4, $5, $6)`,
		w.ID, cores, slots, playback.OutputVersion, memB, scratchB)

	// 1. Busy with an active viewer job -> prepare queues nothing.
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version, cost, memory, scratch)
		VALUES ('active-play', '{}', 'viewer-1', 0, 0, 'running', $1, now() + interval '1 hour', $2, 1.4, $3, $4)`,
		w.ID, playback.OutputVersion, int64(850)*playback.MiB, int64(200)*playback.MiB)
	r.pass(t, w)
	if jobs := r.prepareJobs(t); len(jobs) != 0 {
		t.Fatalf("prepare queued 4K HDR job on busy worker: %v", jobs)
	}

	// 2. Active playback finishes -> idle worker admits and claims the demanded 4K HDR prepare job;
	// running the prepare job is provisional so capacity learning leaves the worker's cores untouched.
	clock = clock.Add(time.Minute)
	r.exec(t, "DELETE FROM transcode_jobs WHERE spec_hash = 'active-play'")
	r.pass(t, w)
	jobs := r.prepareJobs(t)
	if len(jobs) != 1 {
		t.Fatalf("idle worker queued %v, want 1 4K HDR prepare job", jobs)
	}
	claimedJob, ok, err := w.claim(ctx)
	if err != nil || !ok || !claimedJob.Prepare || !claimedJob.Spec.HDRReencode() {
		t.Fatalf("idle worker claim = (%+v, %v, %v), want 4K HDR prepare job", claimedJob, ok, err)
	}
	prog := w.track(claimedJob)
	prog.now = func() time.Time { return clock }
	prog.began, prog.firstAt = clock.Add(-time.Minute), clock.Add(-time.Minute)
	prog.samples = []sample{{0, 0}, {5, 10}}
	for i := range 5 {
		w.sampleCapacity(ctx, clock.Add(time.Duration(i)*sampleEvery))
	}
	if afterCores, _ := w.registered(); afterCores != cores {
		t.Errorf("4K HDR prepare job moved learned capacity from %v to %v", cores, afterCores)
	}
	w.untrack(claimedJob.ID)

	// 3. New active playback arrives -> admission succeeds and preempts the running 4K HDR prepare job.
	clock = clock.Add(10 * time.Second)
	j := r.jobs(t)
	admit, err := j.LookAt(ctx, r.spec, 0, r.user, "d-active")
	if err != nil || admit.Reason != "" {
		t.Fatalf("active playback refused beside 4K HDR prepare job: %+v (%v)", admit, err)
	}
	if _, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0); err != nil {
		t.Fatal(err)
	}
	if state := r.state(t, claimedJob.ID); state != "cancelled" {
		t.Errorf("4K HDR prepare job state after active playback = %q, want cancelled", state)
	}

	// 4. Operator visibility: Worker.Collect reports store budget and prepared_renditions states.
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, evicted_at, attempts)
		VALUES ('ready-hash', 's', 0, 2, 2, now(), NULL, 0),
		       ('failed-hash', 's', 0, 2, 0, NULL, NULL, 3),
		       ('evicted-hash', 's', 0, 2, 0, NULL, now(), 0)`)
	ch := make(chan prometheus.Metric, 64)
	w.Collect(ch)
	close(ch)
	gotStates := map[string]float64{}
	var gotBudget float64
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		desc := m.Desc().String()
		switch {
		case strings.Contains(desc, "jellyscale_transcode_store_budget_bytes"):
			gotBudget = pb.GetGauge().GetValue()
		case strings.Contains(desc, "jellyscale_prepared_renditions"):
			for _, lp := range pb.GetLabel() {
				if lp.GetName() == "state" {
					gotStates[lp.GetValue()] = pb.GetGauge().GetValue()
				}
			}
		}
	}
	if gotBudget != float64(w.Budget) {
		t.Errorf("jellyscale_transcode_store_budget_bytes = %v, want %v", gotBudget, float64(w.Budget))
	}
	for state, want := range map[string]float64{"ready": 1, "in_progress": 1, "failed": 1, "evicted": 1} {
		if gotStates[state] != want {
			t.Errorf("jellyscale_prepared_renditions{state=%q} = %v, want %v", state, gotStates[state], want)
		}
	}
}

// A preempted partial rendition whose already-stored bytes live in
// sweeps.store_bytes must resume instead of stalling budget_full forever when
// held + remainingCeiling <= budget, for both AV1 and HEVC HDR codecs, while
// still refusing when the rendition's full ceiling exceeds budget or
// held + remainingCeiling > budget.
func TestRoomForPreparedResumesPartialRenditionInsteadOfStalling(t *testing.T) {
	ctx := context.Background()
	for _, codec := range playback.HDRCodecs() {
		t.Run(codec, func(t *testing.T) {
			r := newRig(t, nil)
			r.preparingNode(t)
			r.readAs(t, r.spec.Source, uhdHDR)
			// Give the 4K PQ film a 2-hour length (~30 GB ceiling at 4 bpp/s + 192 kbps).
			const twoHoursMs = int64(2 * 60 * 60 * 1000)
			r.exec(t, `UPDATE readings SET length_ms = $2, video_end = $3
				WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`,
				r.spec.Source, twoHoursMs, twoHoursMs*10_000)

			copies, err := collection.CopiesIn(ctx, r.pool, []string{r.location(t)})
			if err != nil || len(copies) != 1 {
				t.Fatalf("CopiesIn = %d (%v), want 1", len(copies), err)
			}
			made, ok := PreparedHDRSpec(copies[0].VersionID, copies[0].Copy, twoHoursMs*10_000, true, codec)
			if !ok {
				t.Fatalf("PreparedHDRSpec(%s) returned false", codec)
			}
			ceiling := preparedCeiling(made) // ~30.03 GB
			budget := 50 * playback.GiB      // ~53.69 GB
			totalSegs := playback.EncodedLayout(twoHoursMs * 10_000).Count()
			madeSegs := totalSegs * 70 / 100 // 70% completed before preemption

			// Store holds 25 GiB (~26.8 GB). Naive 26.8 + 30.0 > 53.7 would stall budget_full,
			// whereas accounting for the 70% already stored leaves ~9.0 GB remaining (35.8 <= 53.7).
			r.exec(t, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1)
				ON CONFLICT (name) DO UPDATE SET store_bytes = EXCLUDED.store_bytes`, 25*playback.GiB)
			r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, kept_at)
				VALUES ($1, $2, 0, $3, $4, now())`, made.Hash(), made.Source, totalSegs, madeSegs)

			fits, held, err := RoomForPrepared(ctx, r.pool, budget, made)
			if err != nil || !fits || held != 25*playback.GiB {
				t.Fatalf("RoomForPrepared(%s 70%% partial, 25 GiB held, 50 GiB budget) = (%v, %d, %v), want (true, %d, nil)",
					codec, fits, held, err, 25*playback.GiB)
			}

			// Still refuses when held + remaining exceeds budget (46 GiB + ~9 GB > 50 GiB).
			r.exec(t, `UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'`, 46*playback.GiB)
			if fits, _, err := RoomForPrepared(ctx, r.pool, budget, made); err != nil || fits {
				t.Errorf("RoomForPrepared(%s 70%% partial, 46 GiB held, 50 GiB budget) = (%v, %v), want false", codec, fits, err)
			}

			// Still refuses when the rendition's full ceiling itself exceeds budget.
			r.exec(t, `UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'`, 5*playback.GiB)
			if fits, _, err := RoomForPrepared(ctx, r.pool, ceiling-1, made); err != nil || fits {
				t.Errorf("RoomForPrepared(%s budget < ceiling) = (%v, %v), want false", codec, fits, err)
			}

			// End-to-end through w.prepare(): resumes from madeSegs instead of stalling budget_full.
			r.exec(t, `UPDATE sweeps SET store_bytes = $1 WHERE name = 'segments'`, 25*playback.GiB)
			w := &Worker{Pool: r.pool, Log: r.log, PrepareHDR: []string{r.location(t)}, Budget: budget}
			r.pass(t, w)
			var startSeg int
			var raw []byte
			if err := r.pool.QueryRow(ctx, `SELECT start_segment, spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&startSeg, &raw); err != nil {
				t.Fatalf("expected resumed %s prepare job, got error: %v", codec, err)
			}
			var got playback.Spec
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if startSeg != madeSegs || got.VideoCodec != codec {
				t.Errorf("resumed prepare job = (start=%d, codec=%q), want (%d, %q)", startSeg, got.VideoCodec, madeSegs, codec)
			}
		})
	}
}

// Combining Prepare and PrepareHDR on the same location (location.<name>.prepare
// = 1080p,4k-hdr) prepares 1080p SDR proactively for 4K/HDR copies with zero
// speculative 4k-hdr jobs and zero 4K SDR jobs, completes demanded 4k-hdr rows
// (e.g. HEVC or AV1 recorded by Play) on idle capacity, and keeps all completed
// renditions intact on subsequent passes.
func TestPrepareCombined1080pAnd4KHDRQueuesAndKeepsBoth(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.preparingNode(t)
	uhdPQ := r.spec.Source
	r.readAs(t, uhdPQ, uhdHDR)

	uhdSDRSrc := uuid.NewString()
	r.addFilm(t, uhdSDRSrc, filmVersion(t), media.Reading{}, nil)
	r.readAs(t, uhdSDRSrc, uhdSDR)

	location := r.location(t)
	w := &Worker{Pool: r.pool, Log: r.log, Prepare: []string{location}, PrepareHDR: []string{location}, Budget: 1 << 40}

	drain := func() []playback.Spec {
		var specs []playback.Spec
		for range 5 {
			r.pass(t, w)
			jobs := r.prepareJobs(t)
			if len(jobs) == 0 {
				break
			}
			if len(jobs) != 1 {
				t.Fatalf("queued %d prepare jobs in one pass, want 1", len(jobs))
			}
			var raw []byte
			if err := r.pool.QueryRow(ctx, `SELECT spec FROM transcode_jobs WHERE prepare AND state = 'queued'`).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var got playback.Spec
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			specs = append(specs, got)
			r.exec(t, "UPDATE transcode_jobs SET state = 'done' WHERE prepare")
			r.exec(t, "UPDATE prepared_renditions SET made = segments, ready_at = now() WHERE spec_hash = $1", got.Hash())
		}
		return specs
	}

	// 1. With no viewer demand yet, each eligible film gets one separate video-only 1080p SDR rendition plus its default audio-only rendition.
	proactive := drain()
	if len(proactive) != 4 {
		t.Fatalf("combined 1080p,4k-hdr proactively prepared %d renditions, want 4 (video-only + default audio for 2 films, no speculative HDR)", len(proactive))
	}
	var gotPQSDRVideo, gotPQAudio, gotSDR1080Video, gotSDRAudio bool
	for _, s := range proactive {
		switch {
		case s.Source == db.CompactID(uhdPQ) && !s.HDRReencode() && !s.AudioOnly && s.AudioIndex == -1 && s.Width == 1920 && s.Height == 1080:
			gotPQSDRVideo = true
		case s.Source == db.CompactID(uhdPQ) && s.AudioOnly:
			gotPQAudio = true
		case s.Source == db.CompactID(uhdSDRSrc) && !s.HDRReencode() && !s.AudioOnly && s.AudioIndex == -1 && s.Width == 1920 && s.Height == 1080:
			gotSDR1080Video = true
		case s.Source == db.CompactID(uhdSDRSrc) && s.AudioOnly:
			gotSDRAudio = true
		default:
			t.Errorf("unexpected proactive spec in combined mode: %+v", s)
		}
	}
	if !gotPQSDRVideo || !gotPQAudio || !gotSDR1080Video || !gotSDRAudio {
		t.Errorf("missing expected proactive renditions: PQ-video=%v PQ-audio=%v SDR-video=%v SDR-audio=%v", gotPQSDRVideo, gotPQAudio, gotSDR1080Video, gotSDRAudio)
	}

	// 2. Real Play demand records an interrupted 4K HDR HEVC row -> idle preparer completes it too.
	copies, err := collection.CopiesIn(ctx, r.pool, []string{location})
	if err != nil {
		t.Fatal(err)
	}
	var pqHEVC playback.Spec
	for _, c := range copies {
		if db.CompactID(c.ID) == db.CompactID(uhdPQ) {
			var ok bool
			pqHEVC, ok = PreparedHDRSpec(c.VersionID, c.Copy, 90_000*10_000, true, "hevc")
			if !ok {
				t.Fatal("PreparedHDRSpec(uhdPQ, hevc) returned false")
			}
		}
	}
	if err := TrackPrepared(ctx, r.pool, pqHEVC.Hash(), pqHEVC.Source, playback.EncodedLayout(90_000*10_000).Count()); err != nil {
		t.Fatal(err)
	}
	demanded := drain()
	if len(demanded) != 1 || !demanded[0].HDRReencode() || demanded[0].VideoCodec != "hevc" || demanded[0].Width != 3840 || demanded[0].Height != 2160 {
		t.Fatalf("demanded HDR completion = %+v, want single 4K HEVC HDR rendition", demanded)
	}

	// 3. A follow-up pass keeps all 5 ready renditions non-stale and queues nothing new.
	r.pass(t, w)
	if n := r.count(t, `SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL AND kept_at > now() - interval '1 day'`); n != 5 {
		t.Errorf("%d fresh ready renditions after follow-up pass, want 5", n)
	}
	if left := r.prepareJobs(t); len(left) != 0 {
		t.Errorf("unexpected queued jobs after all combined renditions ready: %v", left)
	}
}
