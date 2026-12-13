package transcode

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// runnable reads a process's threads from synthetic schedstat readings (time on a CPU plus on a run queue, in ns).
func TestRunnableIsTheSumAndTheBusiestThreadOverTheWindow(t *testing.T) {
	at := learnEpoch
	reading := func(s, ns int64) schedReading { return schedReading{at.Add(time.Duration(s) * time.Second), ns} }
	threads := [][]schedReading{
		{reading(0, 0), reading(5, 4e9), reading(10, 9e9)}, // 0.9 of the window
		{reading(0, 1e9), reading(10, 3e9)},                // 0.2
		{reading(10, 5e9)},                                 // one reading: no window yet
	}
	sum, busiest, ok := runnable(threads)
	if !ok {
		t.Fatal("no window read")
	}
	wantNear(t, "sum", sum, 1.1, 1e-9)
	wantNear(t, "busiest", busiest, 0.9, 1e-9)
	if _, _, ok := runnable([][]schedReading{{reading(10, 5e9)}}); ok {
		t.Error("a process whose threads were read once has a window")
	}
}

// A cpu.max at or below the processors is the allotment and a quota; one above them, or none, leaves the processors and no
// quota, so that worker starts at half and its jobs' threads may lower it.
func TestACPUMaxAboveTheProcessorsIsNoQuota(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		processors, limit, want float64
		found, limited          bool
	}{
		{"a limit below the processors", 4, 3, 3, true, true},
		{"a fractional limit", 4, 3.5, 3.5, true, true},
		{"a limit equal to the processors", 4, 4, 4, true, true},
		{"a limit above the processors", 4, 64, 4, true, false},
		{"no limit", 4, 0, 4, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if cpus, limited := allotmentOf(tc.processors, tc.limit, tc.found); cpus != tc.want || limited != tc.limited {
				t.Errorf("allotmentOf(%v, %v, %v) = %v, %v; want %v, %v", tc.processors, tc.limit, tc.found, cpus, limited, tc.want, tc.limited)
			}
		})
	}
}

// The kernel reads a cpu.max from the process's cgroup and its ancestors: one at or below the processors bounds the worker,
// one above them (1000 CPUs, more than any host this runs on) does not.
func TestTheKernelCountsOnlyACPUMaxThatBoundsTheWorkerAsAQuota(t *testing.T) {
	for _, tc := range []struct {
		name, cpuMax string
		limited      bool
	}{
		{"half a CPU", "50000 100000", true},
		{"a thousand CPUs", "100000000 100000", false},
		{"no limit", "max 100000", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			own := filepath.Join(dir, "cgroup")
			group := filepath.Join(dir, "fs", "worker")
			if err := os.MkdirAll(group, 0o755); err != nil {
				t.Fatal(err)
			}
			for file, text := range map[string]string{own: "0::/worker\n", filepath.Join(group, "cpu.max"): tc.cpuMax + "\n"} {
				if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			k := &osKernel{cgroupFile: own, cgroupDir: filepath.Join(dir, "fs")}
			if got := k.Limited(); got != tc.limited {
				t.Errorf("Limited() = %v, want %v", got, tc.limited)
			}
			if tc.limited && k.Allotment() != 0.5 {
				t.Errorf("Allotment() = %v, want 0.5", k.Allotment())
			}
		})
	}
}
