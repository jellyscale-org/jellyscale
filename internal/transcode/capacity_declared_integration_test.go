//go:build integration

package transcode

import (
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// A pod that requests 2 CPUs on a host with 12 runs its worker at 2 declared cores: not half the processors,
// not the whole CPU set. The refusal split is unchanged: machines-too-slow only where no worker or pair could
// ever hold the play, machines-busy where a capable pair has no room now.
func TestAWorkerWithTwoDeclaredCoresOnALargerHostStartsAtTwo(t *testing.T) {
	t.Setenv(cpuLimitEnv, "")
	t.Setenv(cpuRequestEnv, "2")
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
