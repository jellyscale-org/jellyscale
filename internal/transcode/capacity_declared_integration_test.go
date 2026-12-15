//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A pod that requests 2000m on a host with 12 runs its worker at 2 declared cores: not half the processors,
// not the whole CPU set. The refusal split is unchanged: machines-too-slow only where no worker or pair could
// ever hold the play, machines-busy where a capable pair has no room now.
func TestAWorkerWithTwoDeclaredCoresOnALargerHostStartsAtTwo(t *testing.T) {
	t.Setenv(cpuRequestEnv, "2000")
	r := newRig(t, nil)
	w, _ := r.learner(t, &fakeKernel{cpus: 12}, nil)
	waitFor(t, "the worker's row to carry its declared capacity", 30*time.Second, func() bool {
		return r.rowCores(t, w.ID) == 2
	})
	if cores, source := w.heldCapacity(); cores != 2 || source != sourceDeclared {
		t.Errorf("the worker holds %v, %q; want 2, declared", cores, source)
	}

	spec := r.costSpec(t, "hdr4k") // 3.6 cores: no worker here holds it, and no pair of them could.
	if reason, text := r.refusal(t, spec, "device"); reason != playback.NoWorkerHoldsIt {
		t.Errorf("a play no worker or pair could hold answered %q (%s), want %s", reason, text, playback.NoWorkerHoldsIt)
	}
	for _, id := range []string{"b", "c"} {
		r.addNode(t, id, 3.06, playback.OutputVersion) // Each holds a helper's 0.65 share, 2.34.
	}
	if reason, text := r.refusal(t, spec, "device"); reason != "" {
		t.Fatalf("a capable pair refused the play (%s): %s", reason, text)
	}
	busy := r.addJob(t, r.costSpec(t, "hdr4k"), "running", "b", false, 0)
	if reason, text := r.refusal(t, spec, "device"); reason != playback.NoWorkerWithFreeCores {
		t.Errorf("a capable pair with no room now answered %q (%s), want %s", reason, text, playback.NoWorkerWithFreeCores)
	}
	r.exec(t, "DELETE FROM transcode_jobs WHERE id = $1", busy)
	if reason, text := r.refusal(t, spec, "device"); reason != "" {
		t.Errorf("the play stayed refused once the room returned (%s): %s", reason, text)
	}
}

// claimIn, not just admissionGuard: removing the guard from claimIn lets a pressured, unbound
// request-only worker take a queued job, which fails this test. A cgroup limit reserves its CPUs,
// so a quota- or cpuset-bound worker keeps the old claim rule even with a request.
func TestTheClaimGuardSkipsARequestOnlyWorkerWithWantedCPUs(t *testing.T) {
	r := newRig(t, nil)
	spec := r.costSpec(t, "sdr1080") // 0.8 cores, well within a 2-core worker.
	kernel := &fakeKernel{cpus: 12}
	w := &Worker{Pool: r.pool, ID: "w", Kernel: kernel, Log: r.log, QueueTimeout: 5 * time.Second}
	r.addNode(t, w.ID, 2, playback.OutputVersion)

	liveAt := func(speed float64) map[int64]liveJob {
		if speed == 0 {
			return nil
		}
		now := time.Now()
		return map[int64]liveJob{1: {cost: 0.8, progress: &progress{
			now: func() time.Time { return now }, began: now.Add(-2 * time.Second),
			samples: []sample{{0, 0}, {speed * 2, 2}},
		}}}
	}
	setLive := func(jobs map[int64]liveJob) {
		w.liveMu.Lock()
		w.live = jobs
		w.liveMu.Unlock()
	}
	// Each case starts from one queued job and no in-memory job; a claim that happens is put back.
	claim := func(pressure float64, psi bool, speed float64) bool {
		t.Helper()
		kernel.pressure, kernel.pressureOK = pressure, psi
		setLive(liveAt(speed))
		id := r.addJob(t, spec, "queued", "", false, 0)
		job, ok, err := w.claimIn(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if ok && job.ID != id {
			t.Fatalf("claimed job %d, want the queued %d", job.ID, id)
		}
		r.exec(t, "DELETE FROM transcode_jobs WHERE id = $1", id)
		setLive(nil)
		return ok
	}

	t.Setenv(cpuRequestEnv, "2000")
	if claim(20, true, 0) {
		t.Error("an unbound request-only worker claimed under PSI some avg10 of 20")
	}
	if claim(5, true, 0.5) {
		t.Error("an unbound request-only worker claimed with a job at 0.5x while PSI was below the limit")
	}
	if !claim(5, true, 1.5) {
		t.Error("an unbound request-only worker with room did not claim")
	}
	// A cgroup limit reserves its CPUs, so the guard does not apply even with a request.
	for _, bound := range []string{boundQuota, boundCPUSet} {
		kernel.bound, kernel.cpus = bound, 2
		if !claim(20, true, 0.5) {
			t.Errorf("a %s worker with a request was guarded", bound)
		}
	}
	// Without a limit the declared request is all the worker has, so it is guarded again.
	kernel.bound, kernel.cpus = boundNone, 12
	if claim(20, true, 0.5) {
		t.Error("an unbound request-only worker claimed under PSI some avg10 of 20")
	}
}
