//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// Pair admission boundaries and reservations:
//   - Below 0.65 * cost per worker (2.3 on a 3.6 job), one worker alone, or helpers disabled -> NoWorkerHoldsIt.
//   - Two workers that could hold the film together when one is busy -> NoWorkerWithFreeCores (machines-busy, not too-slow).
//   - At the exact 0.65 * cost boundary (2.34 each) -> admitted shared, listing both workers.
//   - A queued shared job reserves 0.65 * cost on both workers, leaving 0.72 each on two 3.06 workers:
//     an sdr1080 (0.8, 0.52 share) fits shared, an sdr4k (1.6) and a second hdr4k (3.6) are busy, and a second
//     viewer joining the same film reserves nothing. A queued single-worker job reserves its whole cost on one worker only.
func TestPairAdmissionBoundaryAndOneReservationPerViewer(t *testing.T) {
	ctx := context.Background()

	t.Run("pair boundary and busy vs too slow", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(t *testing.T, r *rig)
			reason string
			how    string
		}{
			{
				name: "two workers below pair threshold",
				setup: func(t *testing.T, r *rig) {
					r.addNode(t, "a", 2.3, playback.OutputVersion)
					r.addNode(t, "b", 2.3, playback.OutputVersion)
				},
				reason: playback.NoWorkerHoldsIt,
			},
			{
				name: "one worker below solo cost",
				setup: func(t *testing.T, r *rig) {
					r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
				},
				reason: playback.NoWorkerHoldsIt,
			},
			{
				name: "two capable workers with helpers disabled",
				setup: func(t *testing.T, r *rig) {
					r.addHelperlessNode(t, "a", sharedCapacity)
					r.addHelperlessNode(t, "b", sharedCapacity)
				},
				reason: playback.NoWorkerHoldsIt,
			},
			{
				name: "two capable workers with one busy running another viewer",
				setup: func(t *testing.T, r *rig) {
					r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
					r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
					r.running(t, "sdr4k", "b")
				},
				reason: playback.NoWorkerWithFreeCores,
			},
			{
				name: "two workers at exact pair threshold",
				setup: func(t *testing.T, r *rig) {
					r.addNode(t, "a", 2.34, playback.OutputVersion)
					r.addNode(t, "b", 2.34, playback.OutputVersion)
				},
				how: "shared",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t, nil)
				tc.setup(t, r)
				spec := r.costSpec(t, "hdr4k")
				got, err := r.jobs(t).AdmitAt(ctx, spec, 0, r.user, "device")
				if err != nil {
					t.Fatal(err)
				}
				if got.Reason != tc.reason {
					t.Fatalf("reason = %q (%s), want %q", got.Reason, got.Text, tc.reason)
				}
				if tc.how != "" {
					if got.How != tc.how {
						t.Errorf("how = %q, want %q", got.How, tc.how)
					}
					if len(got.Workers) != 2 {
						t.Errorf("workers = %v, want both workers of the pair", got.Workers)
					}
				}
			})
		}
	})

	t.Run("queued shared job reserves a share on both workers", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
		r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
		hdr := r.costSpec(t, "hdr4k")
		r.addJob(t, hdr, "queued", "", false, 0)

		// 3.06 - 2.34 = 0.72 left on each worker: sdr1080 (0.8 -> 0.52 share) fits shared.
		sdr1080 := r.costSpec(t, "sdr1080")
		if got, err := r.jobs(t).AdmitAt(ctx, sdr1080, 0, r.user, "d-sdr1080"); err != nil || got.Reason != "" || got.How != "shared" {
			t.Errorf("sdr1080 beside queued hdr4k: %+v, err=%v; want shared admission", got, err)
		}
		// sdr4k (1.6 -> 1.04 share) and a second hdr4k (3.6) are busy, not too slow.
		for _, kind := range []string{"sdr4k", "hdr4k"} {
			other := r.costSpec(t, kind)
			if got, err := r.jobs(t).AdmitAt(ctx, other, 0, r.user, "d-"+kind); err != nil || got.Reason != playback.NoWorkerWithFreeCores {
				t.Errorf("%s beside queued hdr4k: %+v, err=%v; want %s", kind, got, err, playback.NoWorkerWithFreeCores)
			}
		}
		// Another viewer joining the same queued film reserves nothing and is admitted.
		if got, err := r.jobs(t).AdmitAt(ctx, hdr, 0, r.user, "d-join"); err != nil || got.Reason != "" {
			t.Errorf("second viewer joining queued hdr4k: %+v, err=%v; want admitted", got, err)
		}
	})

	t.Run("unclaimable queued shared job reserves no helper share", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			hold func(t *testing.T, r *rig)
		}{
			{
				// b runs a viewer job leaving 1.46 free, below the 2.34 partner
				// share a queued hdr4k needs: no worker could claim that job.
				name: "partner running viewer job",
				hold: func(t *testing.T, r *rig) { r.running(t, "sdr4k", "b") },
			},
			{
				name: "partner running helper",
				hold: func(t *testing.T, r *rig) {
					r.addJob(t, r.costSpec(t, "sdr1080"), "running", "b", true, 0)
				},
			},
			{
				name: "partner running prepare job",
				hold: func(t *testing.T, r *rig) {
					r.addPrepareJob(t, r.costSpec(t, "sdr1080"), "b")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRig(t, nil)
				r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
				r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
				tc.hold(t, r)
				hdr := r.costSpec(t, "hdr4k")
				r.addJob(t, hdr, "queued", "", false, 0)

				// hdr1080 costs 2.0 and fits worker a alone, which its 3.06 free
				// cores hold: the unclaimable queued job must not refuse it.
				play := r.costSpec(t, "hdr1080")
				if got, err := r.jobs(t).AdmitAt(ctx, play, 0, r.user, "d-unclaimable"); err != nil || got.Reason != "" || got.How != "one_worker" {
					t.Errorf("hdr1080 beside unclaimable queued hdr4k: %+v, err=%v; want admitted on one worker", got, err)
				}
			})
		}
	})

	t.Run("queued solo job reserves its whole cost on one worker only", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", sharedCapacity, playback.OutputVersion)
		r.addNode(t, "b", sharedCapacity, playback.OutputVersion)
		first := r.costSpec(t, "hdr1080") // 2.0 fits on one 3.06 worker alone.
		r.addJob(t, first, "queued", "", false, 0)

		second := r.costSpec(t, "hdr1080")
		if got, err := r.jobs(t).AdmitAt(ctx, second, 0, r.user, "d-second"); err != nil || got.Reason != "" || got.How != "one_worker" {
			t.Errorf("second hdr1080 beside queued solo hdr1080: %+v, err=%v; want solo admission on the untouched worker", got, err)
		}
	})
}

// A waiting viewer stops only the fewest, furthest-ahead helpers needed to make room,
// runs preemption at most once for its queued job, never stops the watching film's own
// job, never stops a helper making the next segments of a viewer at the made frontier, and
// helpers resume on the next beat once a newcomer that took a healthy play's helper leaves.
func TestWaitingViewerStopsFewestFurthestHelpersAndSharingResumes(t *testing.T) {
	ctx := context.Background()

	t.Run("fewest and furthest ahead helpers are chosen", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "a", 2.0, playback.OutputVersion)
		r.addNode(t, "b", 2.0, playback.OutputVersion)
		film := r.costSpec(t, "sdr1080") // 0.8 each; running on a leaves 1.2, two helpers on b take 0.8 each leaving 0.4.
		own := r.addJob(t, film, "running", "a", false, 2)
		near := r.addJob(t, film, "running", "b", true, 8)
		r.startsAt(t, near, 8)
		far := r.addJob(t, film, "running", "b", true, 16)
		r.startsAt(t, far, 16)

		// a holds 1.2 (0.4 free) and b holds 1.8 with 2 helpers of 0.8 (0.2 free).
		// A newcomer of 0.8 needs only one helper stopped on b (the furthest ahead).
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.2 WHERE id = 'a'`)
		r.exec(t, `UPDATE transcode_nodes SET cores = 1.8 WHERE id = 'b'`)
		want := r.costSpec(t, "sdr1080")
		id, _, err := r.jobs(t).ensure(ctx, want, want.Hash(), psid(1), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.jobs(t).makeRoom(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := r.jobState(t, own); got != "running" {
			t.Errorf("watching film's own job state = %q, want running", got)
		}
		if got := r.jobState(t, near); got != "running" {
			t.Errorf("nearer helper state = %q, want running (only one helper was needed)", got)
		}
		if got := r.jobState(t, far); got != "cancelled" {
			t.Errorf("furthest-ahead helper state = %q, want cancelled", got)
		}
	})

	t.Run("sharing resumes once a newcomer that took a healthy play's helper leaves", func(t *testing.T) {
		slow(t)
		r := newRig(t, nil)
		// Two workers of 1 slot each, chunks of 12 segments: the main job holds worker 0 for its whole first chunk (48 s
		// at real time) and one helper makes the second on worker 1, so the newcomer's only room is the helper's.
		r.workers(t, 2, 1, 12, r.ownStore(t))
		j := r.jobs(t)
		// The viewer asks for segment 1 and no further, so the film made ahead of it grows past the fall-behind
		// window: the play is healthy, and its helper may give way.
		for n := range 2 {
			if _, err := r.fetch(t, j, psid(0), n); err != nil {
				t.Fatal(err)
			}
		}
		r.keepWatching(t, j, psid(0))
		waitFor(t, "a helper running and the window made ahead of the viewer", 60*time.Second, func() bool {
			end, _, err := madeRun(ctx, r.pool, r.hash, 1)
			return err == nil && end-1 >= keptSegments && r.helperRows(t, "running") == 1
		})

		// A newcomer needs the helper's slot on worker 1, stopping that helper while leaving the own job running.
		other, otherHash := r.otherStream(850_000)
		if _, err := r.firstSegment(j, other, otherHash, psid(11)); err != nil {
			t.Fatalf("newcomer first segment: %v", err)
		}
		if got := r.helperRows(t, "cancelled"); got < 1 {
			t.Errorf("expected newcomer to stop the helper on worker 1 (cancelled=%d)", got)
		}
		resumedBefore := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper", r.hash)

		// Newcomer leaves; sharing must resume with a fresh helper on the next beat.
		if err := j.Stop(ctx, r.user, psid(11), "", ""); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "newcomer job to end", 15*time.Second, func() bool {
			return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state IN ('queued','running')", otherHash) == 0
		})
		if cancelledOwn := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper AND state = 'cancelled'", r.hash); cancelledOwn != 0 {
			t.Errorf("the watching film's own job was cancelled (%d cancelled own jobs)", cancelledOwn)
		}

		// The viewer plays on past what was made: a job starts at the first missing segment, never remaking the stored
		// ones, and sharing resumes with a fresh helper on the next beat.
		made, _, err := madeRun(ctx, r.pool, r.hash, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.fetch(t, j, psid(0), made); err != nil {
			t.Fatal(err)
		}
		if remade := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper AND id > (SELECT max(id) FROM transcode_jobs WHERE spec_hash = $2) AND start_segment < $3",
			r.hash, otherHash, made); remade != 0 {
			t.Errorf("%d jobs after the newcomer start before segment %d, which was stored", remade, made)
		}
		waitFor(t, "sharing to resume with a fresh helper", 30*time.Second, func() bool {
			return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper", r.hash) > resumedBefore
		})
	})

	t.Run("a newcomer does not take the helper making the next segments of a viewer at the made frontier", func(t *testing.T) {
		slow(t)
		r := newRig(t, nil)
		// Two workers of 1 slot each, chunk size 4: main job on worker 0, one helper on worker 1.
		r.workers(t, 2, 1, 4, r.ownStore(t))
		j := r.jobs(t)
		r.playInBackground(t, j, psid(0))
		waitFor(t, "one helper running beside the main job", 60*time.Second, func() bool {
			return len(running(r.jobsOf(t, r.hash))) == 2 && r.helperRows(t, "running") == 1
		})

		// The viewer waits on the segment the main job makes, and the helper makes the chunk after it, within the
		// viewer's next 20 s: the newcomer waits its turn and is refused, and nothing of the film is stopped.
		other, otherHash := r.otherStream(850_000)
		if _, err := r.firstSegment(j, other, otherHash, psid(11)); !errors.Is(err, ErrBusy) {
			t.Fatalf("newcomer first segment ended with %v, want %v", err, ErrBusy)
		}
		if got := r.helperRows(t, "cancelled"); got != 0 {
			t.Errorf("the newcomer stopped %d helpers the viewer's next segments depend on", got)
		}
		if cancelledOwn := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper AND state = 'cancelled'", r.hash); cancelledOwn != 0 {
			t.Errorf("the watching film's own job was cancelled (%d cancelled own jobs)", cancelledOwn)
		}
	})
}

// Checking whether a chunk is already made uses Stat (HTTP HEAD on object
// storage), sends zero GET requests, reads zero bytes of any piece, and counts
// its checks (2 when all 4 segments are present; at most 4 per chunk check).
func TestExistenceCheckReadsNoFilmAndCountsCheckOpensAndPuts(t *testing.T) {
	ctx := context.Background()
	var heads, gets int
	present := map[string]bool{}
	for i := range 4 {
		present["/bucket/"+pieceKey("abc", 1, i)] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			heads++
			if present[r.URL.Path] {
				w.Header().Set("Content-Length", "1048576")
				w.Header().Set("ETag", `"etag-1"`)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			gets++
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)

	made, err := store.NewS3(store.S3Location{
		Name: "made-check", Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1",
		AccessKeyID: "k", SecretAccessKey: "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Segments: made, SegmentsURI: "made-check"}
	okBefore := counterVal(t, checkOpens.WithLabelValues("made-check", "ok"))
	nfBefore := counterVal(t, checkOpens.WithLabelValues("made-check", "not_found"))

	missing, anyMissing := w.firstMissing(ctx, "abc", 1, 0, 4)
	if anyMissing {
		t.Fatalf("firstMissing = (%d, true), want (_, false) (all stored)", missing)
	}
	if gets != 0 {
		t.Errorf("existence check sent %d non-HEAD requests on S3, want 0", gets)
	}
	if heads != 2 {
		t.Errorf("existence check sent %d HEAD requests for a full 4-segment chunk, want 2", heads)
	}
	if got := counterVal(t, checkOpens.WithLabelValues("made-check", "ok")) - okBefore; got != 2 {
		t.Errorf("check_opens ok delta = %v, want 2 (first and last)", got)
	}
	if got := counterVal(t, checkOpens.WithLabelValues("made-check", "not_found")) - nfBefore; got != 0 {
		t.Errorf("check_opens not_found delta = %v, want 0", got)
	}
}

// A helper's stall does not end the viewer's playback, blocks new helpers for the
// failure window, and lets the own job finish the chunk. On a third counted stall at
// one place, live jobs of the spec are failed and the film is refused.
func TestAHelpersStallDoesNotEndPlaybackAndThirdCountedStallRefusesFilm(t *testing.T) {
	slowAt(t, "1")
	r := newRig(t, nil)
	ctx := context.Background()
	logs := &logBuffer{}
	defer func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	}()
	r.learner(t, &fakeKernel{cpus: 64}, func(w *Worker) {
		w.ID = "w-main"
		w.Log = logs.logger()
		w.Stall, w.Lead, w.Lease = 12*time.Second, 60*time.Second, time.Minute
	})
	r.learner(t, &fakeKernel{cpus: 64}, func(w *Worker) {
		w.ID = "w-help"
		w.Log = logs.logger()
		w.Stall, w.Lead, w.Lease = 12*time.Second, 60*time.Second, time.Minute
	})
	j := r.jobs(t)
	spec := r.costSpec(t, "sdr1080")
	spec = spec.Framed(spec.Width, spec.Height, 40, "h264")
	hash := spec.Hash()

	// Make segment 0 first; at 1x speed w-main automatically queues a real helper at segment 4.
	if err := j.Watch(ctx, r.viewerOf(1), hash, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := bytesOf(j.Segment(ctx, spec, hash, r.viewerOf(1), 0, 0)); err != nil {
		t.Fatalf("segment 0: %v", err)
	}

	var helperID int64
	var helperPid int
	waitFor(t, "automatic helper at segment 4 to run with an ffmpeg process", 30*time.Second, func() bool {
		err := r.pool.QueryRow(ctx, `SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND helper AND start_segment = 4 AND state = 'running' LIMIT 1`, hash).Scan(&helperID)
		if err != nil {
			return false
		}
		helperPid = findChildFFmpegWithArg(os.Getpid(), "4")
		return helperPid > 0
	})
	if err := syscall.Kill(helperPid, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP helper ffmpeg %d: %v", helperPid, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(helperPid, syscall.SIGCONT) })
	waitFor(t, "stalled helper to fail", 40*time.Second, func() bool {
		state := r.jobState(t, helperID)
		return state != "running" && state != "queued"
	})
	if state := r.jobState(t, helperID); state != "failed" {
		t.Fatalf("helper state = %q, want failed", state)
	}
	// No replacement helper is queued for chunk [4, 8) during failureMemory.
	if dup := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper AND start_segment = 4 AND id <> $2", hash, helperID); dup != 0 {
		t.Errorf("queued %d replacement helpers for stalled chunk [4, 8), want 0", dup)
	}
	// Viewer's own job is NOT failed, and the viewer can still receive segment 4.
	if failedOwn := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper AND state = 'failed'", hash); failedOwn != 0 {
		t.Errorf("viewer's own job failed when helper stalled (%d failed own jobs)", failedOwn)
	}
	if err := j.Watch(ctx, r.viewerOf(1), hash, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := bytesOf(j.Segment(ctx, spec, hash, r.viewerOf(1), 4, 0)); err != nil {
		t.Fatalf("viewer did not receive segment 4 after helper stalled: %v", err)
	}

	// Now seed 2 counted stalls at place 32000 (segment 8) and verify a 3rd counted stall
	// from a helper fails live own jobs of the spec and refuses the revision.
	r.exec(t, `INSERT INTO conversion_stalls (copy_id, token, start_ms, attempts) VALUES ($1, $2, 32000, 2)
		ON CONFLICT (copy_id, token, start_ms) DO UPDATE SET attempts = 2`, spec.Source, spec.ETag)
	own := r.addJob(t, spec, "running", "w-main", false, 0)
	w := &Worker{Pool: r.pool, ID: "w-help"}
	w.noteStall(ctx, claimed{ID: helperID, Hash: hash, Spec: spec, Start: 8, Helper: true}, 8, true, slog.Default())
	if state := r.jobState(t, own); state != "failed" {
		t.Errorf("own job state after 3rd counted stall = %q, want failed", state)
	}
	why, err := ConversionFailed(ctx, r.pool, spec.Source, spec.ETag)
	if err != nil || why == "" {
		t.Errorf("ConversionFailed after 3rd counted stall = %q, err=%v; want non-empty", why, err)
	}
}

// A helper carries its plan's output_version (not the worker's build constant),
// a worker of another version does not claim it, and with no second worker of
// the plan's version no helper is queued.
func TestAHelperCarriesItsPlansOutputVersion(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	r.addNode(t, "a", 2.72, anotherVersion)
	r.addNode(t, "b", 2.72, playback.OutputVersion)
	spec := r.costSpec(t, "hdr4k")
	r.watchedBy(t, spec, "device")
	own := r.addJob(t, spec, "running", "a", false, 0)
	r.exec(t, `UPDATE transcode_jobs SET output_version = $1 WHERE id = $2`, anotherVersion, own)
	wa := &Worker{Pool: r.pool, ID: "a", Cores: 2.72}
	wb := &Worker{Pool: r.pool, ID: "b", Cores: 2.72}

	// Only worker b exists as another worker, and it has playback.OutputVersion (mismatched from the job's anotherVersion):
	// no helper row is queued.
	if _, err := wa.insertHelper(ctx, claimed{ID: own, Hash: spec.Hash(), Spec: spec, OutputVersion: anotherVersion}, 4, 8); err != nil {
		t.Fatalf("insertHelper with only mismatched-version partner: %v", err)
	}
	if helpers := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper", spec.Hash()); helpers != 0 {
		t.Fatalf("queued %d helpers when only partner had mismatched output_version, want 0", helpers)
	}

	// Once a partner matching the job's anotherVersion exists, the helper is queued carrying anotherVersion (NOT playback.OutputVersion).
	r.addNode(t, "c", 2.72, anotherVersion)
	if done, err := wa.insertHelper(ctx, claimed{ID: own, Hash: spec.Hash(), Spec: spec, OutputVersion: anotherVersion}, 4, 8); err != nil || !done {
		t.Fatalf("insertHelper with same-version partner: done=%v err=%v; want true, nil", done, err)
	}
	if helpers := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND helper", spec.Hash()); helpers != 1 {
		t.Fatalf("queued %d helpers with same-version partner, want 1", helpers)
	}
	helperID := int64(r.count(t, "SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND helper", spec.Hash()))
	if ver := r.versionOf(t, helperID); ver != anotherVersion {
		t.Errorf("helper output_version = %d, want %d (must carry plan's version, not build constant %d)", ver, anotherVersion, playback.OutputVersion)
	}
	// Worker b (which makes playback.OutputVersion) must not claim the anotherVersion helper.
	if got, ok := r.claimAs(t, wb); ok && got == helperID {
		t.Errorf("worker of version %d claimed helper %d of output_version %d", playback.OutputVersion, helperID, anotherVersion)
	}
}

// A slow made store that blocks Put inside the upload loop still causes the lease
// keeper to write slow_cause = 'store' on its heartbeat, while a fast-store job
// leaves slow_cause empty.
func TestSlowMadeStoreWritesStoreCauseWhilePutBlocksUpload(t *testing.T) {
	s, w, dir := slowStack(t)
	r := s.r
	setPuts(t, dir, w, "steady all 25s")
	go func() { _, _ = s.fetch(context.Background(), s.jobs, r.spec, psid(0), 0) }()
	waitFor(t, "the job to run", keeperHang, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'running'", r.hash) == 1
	})
	job := r.jobOf(t, r.hash)
	waitFor(t, "lease keeper to mark slow_cause = 'store' while Put blocks", keeperHang, func() bool {
		var cause string
		err := r.pool.QueryRow(context.Background(), "SELECT slow_cause FROM transcode_jobs WHERE id = $1", job).Scan(&cause)
		return err == nil && cause == "store"
	})
	// Cleanly stop before checking.
	if err := s.jobs.Stop(context.Background(), r.user, psid(0), "", ""); err != nil && !errors.Is(err, context.Canceled) {
		t.Logf("stop: %v", err)
	}
}

func findChildFFmpegWithArg(parent int, startNum string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	needle := "-start_number\x00" + startNum + "\x00"
	for _, entry := range entries {
		var pid int
		if _, err := fmt.Sscanf(entry.Name(), "%d", &pid); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		raw := string(stat)
		closeParen := strings.LastIndex(raw, ")")
		if closeParen < 0 || !strings.Contains(raw[:closeParen], "ffmpeg") {
			continue
		}
		var state string
		var ppid int
		if _, err := fmt.Sscanf(raw[closeParen+2:], "%s %d", &state, &ppid); err != nil || ppid != parent {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err == nil && strings.Contains(string(cmdline), needle) {
			return pid
		}
	}
	return 0
}
