//go:build integration

package transcode

import (
	"context"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A worker frozen while it decides on a helper holds the lock that every Play
// takes to start a job. Forced: the test holds that lock until the worker's
// decision waits for it, stops the worker and lets the lock go. Another
// viewer's Play must still start, and the resumed worker must go on working.
func TestAWorkerFrozenInsideAHelperDecisionStopsNoPlayAndGoesOnWorking(t *testing.T) {
	slowAt(t, "1") // The first viewer's job runs, and asks for help, throughout.
	r := newRig(t, nil)
	segments := r.ownStore(t)
	frozen := r.workerProcess(t, "frozen", segments, "JELLYSCALE_TEST_HELP_BELOW=1000", "JELLYSCALE_TEST_HEARTBEAT=200ms",
		"JELLYSCALE_TEST_SERVER_SESSIONS=1")
	ctx := context.Background()
	jobs := r.jobs(t)
	if _, err := r.fetch(t, jobs, psid(0), 0); err != nil {
		t.Fatal(err)
	}
	other := r.workerProcess(t, "other", segments, "JELLYSCALE_TEST_NO_HELPERS=1")

	holder, err := r.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	lock := func(statement string) {
		if _, err := holder.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	lock("SELECT pg_advisory_lock(hashtextextended('helpers', 0))")
	waitFor(t, "the worker's helper decision to wait for the lock", time.Minute, func() bool {
		return r.count(t, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			WHERE l.locktype = 'advisory' AND NOT l.granted AND a.application_name = 'worker-process-frozen'`) > 0
	})
	if err := frozen.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	lock("SELECT pg_advisory_unlock(hashtextextended('helpers', 0))")
	if err := jobs.Stop(ctx, r.user, psid(0), "device", ""); err != nil {
		t.Fatal(err)
	}

	second := r.spec
	second.AudioBitrate = 64_000
	r.startsOn(t, jobs, second, psid(1), "other")

	if err := frozen.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if err := other.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	third := r.spec
	third.AudioBitrate = 96_000
	r.startsOn(t, jobs, third, psid(2), "frozen")
}

// startsOn is a Play of spec that gets its first segment from a job of worker.
func (r *rig) startsOn(t *testing.T, jobs *Jobs, spec playback.Spec, session, worker string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // Bounds a hang.
	defer cancel()
	hash := spec.Hash()
	if err := jobs.Watch(ctx, r.viewer(session), hash, 0); err != nil {
		t.Fatal(err)
	}
	body, err := bytesOf(jobs.Segment(ctx, spec, hash, r.viewer(session), 0, 0))
	if err != nil || !isMP4Segment(body) {
		t.Fatalf("a Play did not start: %d bytes, %v", len(body), err)
	}
	if made := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND worker = $2", hash, worker); made == 0 {
		t.Errorf("no job of the Play is worker %s's", worker)
	}
}
