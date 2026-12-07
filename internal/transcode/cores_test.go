package transcode

import (
	"testing"

	"jellyscale/internal/store"
)

// What a worker declares: its cores when below the processors it may use, else
// its slots as cores (a worker built by a test, as the release before declared
// them), else half the processors the process may use (cpu.max when there is
// one, else GOMAXPROCS(0), injected here as a Kernel so that the host's cgroup
// does not decide). The start is below the processors on purpose: a fresh
// worker never admits work it can't keep up with, and learns up from its jobs.
func TestAWorkersDeclaredCores(t *testing.T) {
	if got := (&Worker{Cores: 2.5, Slots: 5, Kernel: &fakeKernel{cpus: 16}}).cores(); got != 2.5 {
		t.Errorf("cores and slots declared on 16 CPUs: %v, want the cores", got)
	}
	if got := (&Worker{Cores: 2.5, Slots: 5, Kernel: &fakeKernel{cpus: 2}}).cores(); got != 1 {
		t.Errorf("cores 2.5 on 2 CPUs: %v, want half the 2 CPUs, the ceiling being above them", got)
	}
	if got := (&Worker{Slots: 3, Kernel: &fakeKernel{cpus: 16}}).cores(); got != 3 {
		t.Errorf("slots declared: %v, want 3, as the operator wrote", got)
	}
	if got := (&Worker{Kernel: &fakeKernel{cpus: 3.5}}).cores(); got != 1.75 {
		t.Errorf("nothing declared on a 3.5 CPU limit: %v, want 1.75", got)
	}
}

// The row of a worker carries slots that are the cores rounded up, so that a
// replica of the release before, which counts a worker by slots > 0, counts it;
// and a worker with no store, which runs no transcode, declares none.
func TestAWorkersRowCarriesPositiveSlotsBesideItsCores(t *testing.T) {
	w := &Worker{Cores: 0.5, Segments: store.NewPosix(t.TempDir())}
	if cores, slots := w.registered(); cores != 0.5 || slots != 1 {
		t.Errorf("registered %v cores and %d slots, want 0.5 and 1", cores, slots)
	}
	if cores, slots := (&Worker{Cores: 4}).registered(); cores != 0 || slots != 0 {
		t.Errorf("a worker with no store registered %v cores and %d slots", cores, slots)
	}
}
