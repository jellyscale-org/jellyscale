package transcode

import (
	"testing"
)

// D-044, D-062: prices stay one table in cores of a named reference machine (docs/transcoding.md), and each
// worker advertises its capacity in those units: an operator's ceiling, or its slots as that many cores, else half
// its processors each at the reference speed. Half is honest: a fresh 4-core older worker would otherwise admit a
// 4K HDR re-encode that costs 3.2 reference cores. A worker's capacity is what cores() returns and the row of
// transcode_nodes carries. The figure then moves with what the worker learns, up to its processors
// (capacity_learn_test.go has the rest).

// jobCosts are job prices in cores, from the cheapest copy to the dearest non-provisional fallback (internal/spec/cost.go).
var jobCosts = []float64{0.05, 0.8, 1.2, 2.0, 3.2, 4.0}

// A worker that declares nothing starts at half of its processors each at the reference speed, whatever the number
// of processors: the processors the process may use, 1 or 3 or 16. A fresh 4-core older worker refuses the dearest
// job's 3.2, and a fresh reference machine's 16-thread 8 admits it (the design's P10).
func TestAnUndeclaredWorkerStartsAtHalfItsProcessors(t *testing.T) {
	for _, procs := range []int{1, 2, 3, 16} {
		got := (&Worker{Kernel: &fakeKernel{cpus: float64(procs)}}).cores()
		if want := float64(procs) / 2; got != want {
			t.Errorf("%d processors, nothing declared: %v cores, want %v", procs, got, want)
		}
	}
}

// A worker with a CPU quota or a restricted CPU set starts at the whole of it, fractions too, and transcodeCores below it
// still holds it. Its floor is a quarter of half that start, as for a worker without one.
func TestALimitedWorkerStartsAtItsWholeQuota(t *testing.T) {
	for _, bound := range []string{boundQuota, boundCPUSet} {
		for _, quota := range []float64{8, 4.5} {
			kernel := &fakeKernel{cpus: quota, bound: bound}
			if got, source := (&Worker{Kernel: kernel}).start(); got != quota || source != sourceAssumed {
				t.Errorf("%s %v: start %v, %q; want %v, assumed", bound, quota, got, source, quota)
			}
			if got := (&Worker{Kernel: kernel}).least(); got != quota/8 {
				t.Errorf("%s %v: floor %v, want %v", bound, quota, got, quota/8)
			}
			if got, source := (&Worker{Cores: 2, Kernel: kernel}).start(); got != 2 || source != sourceCeiling {
				t.Errorf("%s %v, transcodeCores 2: start %v, %q; want 2, ceiling", bound, quota, got, source)
			}
		}
	}
}

// transcodeCores is an optional ceiling (D-064): a ceiling below the processors is the start, and one above them
// leaves the start at half the processors; transcodeSlots, which capacity learning does not touch, is as it was.
func TestTranscodeCoresIsACeilingNotAFigureWhateverTheProcessors(t *testing.T) {
	for _, procs := range []int{1, 4, 16} {
		kernel := &fakeKernel{cpus: float64(procs)} // The CPUs the worker may use, injected: not the host's cpu.max.
		for what, got := range map[string]float64{
			"cores 6":           (&Worker{Cores: 6, Kernel: kernel}).cores(),
			"cores 0.5":         (&Worker{Cores: 0.5, Kernel: kernel}).cores(),
			"slots 3":           (&Worker{Slots: 3, Kernel: kernel}).cores(),
			"cores 2.5 slots 3": (&Worker{Cores: 2.5, Slots: 3, Kernel: kernel}).cores(),
		} {
			six, _ := startFigure(float64(procs), 6, false)
			twoAndAHalf, _ := startFigure(float64(procs), 2.5, false)
			want := map[string]float64{"cores 6": six, "cores 0.5": 0.5, "slots 3": 3, "cores 2.5 slots 3": twoAndAHalf}[what]
			if got != want {
				t.Errorf("%d processors, %s: %v cores, want %v", procs, what, got, want)
			}
		}
	}
}

// Every job price is admitted by the one rule: a worker whose capacity is at least the row's cost admits
// it, and one just under it refuses it, whether the capacity is declared small or counted from many processors.
func TestEveryJobPriceIsAdmittedByTheOneRule(t *testing.T) {
	for _, cost := range jobCosts {
		for _, side := range []struct {
			name   string
			cores  float64
			admits bool
		}{{"at its cost", cost, true}, {"over its cost", cost + 0.3, true}, {"just under its cost", cost - 0.01, false}} {
			// The row's cores are the figure the ledger counts, whatever the host's processors (a ceiling above them is not
			// counted as written, D-064, so a Worker would hold the processors here).
			l := newLedger([]capNode{{ID: "w", Cores: side.cores}}, nil, func(capJob) bool { return true })
			if _, ok := l.room(capJob{Cost: cost}); ok != side.admits {
				t.Errorf("a %.2f core row, a worker with %.3f cores (%s): admitted %v, want %v", cost, side.cores, side.name, ok, side.admits)
			}
		}
	}
}

// 4 processors at the reference speed hold five 1080p SDR re-encodes, or a 4K tone mapped one beside a 1080p SDR one,
// and never two 4K tone mapped ones: 4.0 cores, by the table's 0.8 and 3.2.
func TestAFourCoreWorkerAtTheReferenceSpeedHoldsWhatTheFloorUsedToGiveIt(t *testing.T) {
	capacity := 4 * 1.0 // 4 processors, the reference speed per core.
	l := newLedger([]capNode{{ID: "w", Cores: capacity}}, nil, func(capJob) bool { return true })
	for i := range 5 {
		if _, ok := l.place(capJob{Cost: 0.8}); !ok {
			t.Fatalf("1080p SDR re-encode %d of 5 does not fit in %v cores", i+1, capacity)
		}
	}
	if _, ok := l.place(capJob{Cost: 0.8}); ok {
		t.Error("a sixth 1080p SDR re-encode fits")
	}
	l = newLedger([]capNode{{ID: "w", Cores: capacity}}, nil, func(capJob) bool { return true })
	if _, ok := l.place(capJob{Cost: 3.2}); !ok {
		t.Fatal("a 4K tone mapped re-encode does not fit")
	}
	if _, ok := l.place(capJob{Cost: 0.8}); !ok {
		t.Error("a 1080p SDR re-encode beside it does not fit")
	}
	l = newLedger([]capNode{{ID: "w", Cores: capacity}}, nil, func(capJob) bool { return true })
	l.place(capJob{Cost: 3.2})
	if _, ok := l.place(capJob{Cost: 3.2}); ok {
		t.Error("two 4K tone mapped re-encodes fit on 4 cores")
	}
}
