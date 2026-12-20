//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A re-encode that makes no segment while its worker lives is stopped. Three counted stalls at one place, while the
// worker stores segments at other places between them, are the film's failure for that revision; Play refuses it
// until the file changes. A stall that could be the machine's (nothing stored anywhere since the last stall) or the
// store's (its reads are held) counts against nothing. The stalls are forced by stopping the real ffmpeg from outside
// with SIGSTOP; the stall limit is a test seam of 12 s, longer than a healthy segment takes at 1x, and the input is
// paced at 1x so there is time to stop ffmpeg.
func TestThreeStallsAtOnePlaceRefuseTheRevisionAndMachineOrStoreStallsDoNotCount(t *testing.T) {
	slowAt(t, "1")
	r := newRig(t, nil)
	logs := &logBuffer{}
	defer func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	}()
	var worker *Worker
	r.learner(t, &fakeKernel{cpus: 64}, func(w *Worker) {
		worker = w
		w.Log = logs.logger()
		w.Stall, w.Lead = 12*time.Second, 4*time.Second
		// The keeper's lease is a seam: a job whose input is held cannot turn its lease in this in-process rig, and
		// the keeper would end it before the stall limit. The input's waiting is what this check proves.
		w.Lease = time.Minute
	})
	j := r.jobs(t)
	spec := r.costSpec(t, "sdr1080")
	spec = spec.Framed(spec.Width, spec.Height, 40, "h264")
	if spec.Level == 0 || spec.Cost() != 1.4 {
		t.Fatalf("the job is level %d at %v cores, want a device re-encode at level 40 for 1.4", spec.Level, spec.Cost())
	}
	before := value(scrapeAll(t, worker), `jellyscale_conversion_stalls_total{counted="true"}`)

	// Place 4 is made first: a stall at 2 is the film's only when its stream has been made somewhere else.
	serve(t, r, j, spec, 4, 0)

	for i := range 3 {
		// The failed row is left old enough that the next request starts a fresh job rather than reading its failure.
		r.exec(t, `UPDATE transcode_jobs SET ended_at = now() - interval '1 minute' WHERE state = 'failed'`)
		stall(t, r, j, spec, 2, 10+i)
		if got := r.count(t, `SELECT COALESCE(sum(attempts), 0) FROM conversion_stalls WHERE start_ms = 8000`); got != i+1 {
			t.Fatalf("after %d stalls the place holds %d attempts", i+1, got)
		}
		if i < 2 {
			// The worker makes a segment elsewhere between stalls, as a healthy one does.
			r.exec(t, `UPDATE transcode_jobs SET ended_at = now() - interval '1 minute' WHERE state = 'failed'`)
			serve(t, r, j, spec, 4*(i+2)+2, 20+i)
		}
	}
	why, err := ConversionFailed(context.Background(), r.pool, spec.Source, spec.ETag)
	if err != nil {
		t.Fatal(err)
	}
	if why == "" {
		t.Fatal("three stalls at one place do not refuse the revision")
	}
	if got := r.count(t, `SELECT attempts FROM conversion_stalls WHERE start_ms = 8000`); got != 3 {
		t.Errorf("the refused place holds %d attempts, want 3", got)
	}
	if lines := strings.Count(logs.String(), "counted=true"); lines < 3 {
		t.Errorf("%d stall lines say counted=true, want at least 3", lines)
	}
	after := value(scrapeAll(t, worker), `jellyscale_conversion_stalls_total{counted="true"}`)
	if after-before < 3 {
		t.Errorf("the film's stalls counter rose by %v, want at least 3", after-before)
	}

	// Nothing was stored anywhere since the third stall: the machine may have stalled, so this one counts against nothing.
	r.exec(t, `UPDATE transcode_jobs SET ended_at = now() - interval '1 minute' WHERE state = 'failed'`)
	stall(t, r, j, spec, 2, 30)
	if got := r.count(t, `SELECT attempts FROM conversion_stalls WHERE start_ms = 8000`); got != 3 {
		t.Errorf("a stall with nothing stored since the last one made the place %d attempts, want 3", got)
	}
	if got := value(scrapeAll(t, worker), `jellyscale_conversion_stalls_total{counted="false"}`); got < 1 {
		t.Errorf("the not-counted stalls counter is %v, want the machine's", got)
	}
}

// A stall that nothing says is the film's (here its stream has made nothing anywhere else) is the machine's or the
// store's. The viewer who waited on it is not told the film failed: a fresh job makes the segment, nothing is counted
// against the film, and the operator's log says the job was replaced.
func TestAStallThatIsNotTheFilmsGivesTheViewerWhoWaitedAFreshJob(t *testing.T) {
	slowAt(t, "1")
	r := newRig(t, nil)
	logs := &logBuffer{}
	defer func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	}()
	var worker *Worker
	r.learner(t, &fakeKernel{cpus: 64}, func(w *Worker) {
		worker = w
		w.Log = logs.logger()
		w.Stall, w.Lead = 12*time.Second, 4*time.Second
		w.Lease = time.Minute // As above: the keeper must not end a job whose input is held before the stall limit.
	})
	j := r.jobs(t)
	j.Log = logs.logger()
	spec := r.costSpec(t, "sdr1080")
	spec = spec.Framed(spec.Width, spec.Height, 40, "h264")
	before := max(value(scrapeAll(t, worker), `jellyscale_conversion_stalls_total{counted="false"}`), 0) // -1: no series yet.

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	answered := make(chan error, 1)
	go func() {
		_, err := bytesOf(j.Segment(ctx, spec, spec.Hash(), r.viewerOf(10), 2, 0))
		answered <- err
	}()
	var pid int
	waitFor(t, "the job's ffmpeg", 30*time.Second, func() bool {
		ffmpeg, found := r.ffmpegOfPid(os.Getpid())
		pid = ffmpeg.Pid
		return found
	})
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stopping ffmpeg: %v", err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("the viewer who waited on a stalled job was not given the segment: %v", err)
	}
	j.Stop(context.Background(), r.user, psid(10), deviceOf(10), "") //nolint:errcheck

	if got := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault = 'worker' AND again`); got != 1 {
		t.Errorf("%d jobs failed for the worker's fault, want the stalled one", got)
	}
	if got := r.count(t, `SELECT count(*) FROM conversion_stalls`); got != 0 {
		t.Errorf("%d places were counted against the film, want none", got)
	}
	if got := value(scrapeAll(t, worker), `jellyscale_conversion_stalls_total{counted="false"}`) - before; got != 1 {
		t.Errorf("the not-counted stalls counter rose by %v, want 1", got)
	}
	if !strings.Contains(logs.String(), "a fresh one makes the segment") {
		t.Error("the log does not say a fresh job was started for the playback that waited")
	}
}

// A stall that is not the film's is single until a job of the spec has failed for the worker's fault at the place it
// stalled at: the fresh job made for the request that waited then stands still where the last one did, and ends as
// nobody's. A job that stored a segment first stalls further on, and a failure that is old, nobody's, the film's or
// another spec's leaves the stall single. The worker asks the rows, so a fresh job on another worker is judged alike.
func TestAStallIsRepeatedOnlyAtThePlaceAJobFailedAtForTheWorkersFaultLately(t *testing.T) {
	r := newRig(t, nil)
	raw, err := json.Marshal(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Pool: r.pool}
	const place = 6
	for _, each := range []struct {
		name     string
		failed   bool          // A job of the spec failed at all.
		hash     string        // Its spec.
		fault    string        // Whose fault, "" for nobody's.
		next     int           // The first segment it had not stored.
		ended    time.Duration // How long ago.
		repeated bool          // A stall of r.spec at place is repeated.
	}{
		{name: "no job failed"},
		{"a job failed at this place for the worker's fault", true, r.hash, faultWorker, place, time.Minute, true},
		{"a job failed so just short of the memory", true, r.hash, faultWorker, place, workerFaultMemory - time.Minute, true},
		{"a job failed so as long ago as the memory", true, r.hash, faultWorker, place, workerFaultMemory + time.Second, false},
		{"a job failed so at the place before", true, r.hash, faultWorker, place - 1, time.Minute, false},
		{"a job failed so at the place after", true, r.hash, faultWorker, place + 1, time.Minute, false},
		{"a job failed here for nobody's fault", true, r.hash, "", place, time.Minute, false},
		{"a job failed here for the film's fault", true, r.hash, faultFilm, place, time.Minute, false},
		{"a job of another spec failed here for the worker's fault", true, "another", faultWorker, place, time.Minute, false},
	} {
		t.Run(each.name, func(t *testing.T) {
			r.exec(t, "DELETE FROM transcode_jobs")
			if each.failed {
				r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, fault, again, ended_at)
					VALUES ($1, $2, 'viewer', 2, $3, 'failed', NULLIF($4, ''), $4 = 'worker', now() - make_interval(secs => $5))`,
					each.hash, raw, each.next, each.fault, each.ended.Seconds())
			}
			if got := w.stalledBefore(context.Background(), claimed{Hash: r.hash}, place, slog.Default()); got != each.repeated {
				t.Errorf("a stall at segment %d is repeated: %v, want %v", place, got, each.repeated)
			}
		})
	}
}

// serve asks for a segment and waits for it, as a viewer would, then leaves: a job that made one segment elsewhere.
func serve(t *testing.T, r *rig, j *Jobs, spec playback.Spec, segment, viewer int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := j.Watch(ctx, r.viewerOf(viewer), spec.Hash(), segment); err != nil {
		t.Fatal(err)
	}
	if _, err := bytesOf(j.Segment(ctx, spec, spec.Hash(), r.viewerOf(viewer), segment, 0)); err != nil {
		t.Fatalf("segment %d: %v", segment, err)
	}
	j.Stop(context.Background(), r.user, psid(viewer), deviceOf(viewer), "") //nolint:errcheck
}

// stall starts a job at segment, stops its real ffmpeg with SIGSTOP until the worker ends the job for the stall, and
// leaves the failed row old enough that the next play starts a fresh job (failure memory is another test's).
func stall(t *testing.T, r *rig, j *Jobs, spec playback.Spec, segment, viewer int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	waitFor(t, "the last job to end", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 0
	})
	waitFor(t, "the last job's ffmpeg to be gone", 30*time.Second, func() bool { return len(r.ffmpegProcesses()) == 0 })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = bytesOf(j.Segment(ctx, spec, spec.Hash(), r.viewerOf(viewer), segment, 0))
	}()
	waitFor(t, "the job at segment to run", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 1
	})
	var pid int
	waitFor(t, "the job's ffmpeg", 30*time.Second, func() bool {
		ffmpeg, found := r.ffmpegOfPid(os.Getpid())
		pid = ffmpeg.Pid
		return found
	})
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stopping ffmpeg: %v", err)
	}
	waitFor(t, "the job to end for the stall", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 0
	})
	cancel()
	<-done
}
