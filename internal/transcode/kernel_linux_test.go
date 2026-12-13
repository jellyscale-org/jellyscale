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

// A CPU set smaller than the machine bounds the worker as a quota does; a cpu.max at or below it, or the processors, bounds
// it instead, the quota on a tie. A cpu.max above the processors, a set of every CPU, or neither leaves the processors and
// no bound, so that worker starts at half and its jobs' threads may lower it.
func TestTheSmallerOfAQuotaAndARestrictedCPUSetBoundsTheWorker(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		processors, limit, want float64
		found                   bool
		cpuset, machine         int
		bound                   string
	}{
		{"a limit below the processors", 4, 3, 3, true, 0, 4, boundQuota},
		{"a fractional limit", 4, 3.5, 3.5, true, 0, 4, boundQuota},
		{"a limit equal to the processors", 4, 4, 4, true, 0, 4, boundQuota},
		{"a limit above the processors", 4, 64, 4, true, 0, 4, boundNone},
		{"no limit", 4, 0, 4, false, 0, 4, boundNone},
		{"a set smaller than the machine", 3, 0, 3, false, 3, 12, boundCPUSet},
		{"a set of every CPU", 12, 0, 12, false, 12, 12, boundNone},
		{"a limit below a set", 3, 1.5, 1.5, true, 3, 12, boundQuota},
		{"a set below a limit", 3, 3.5, 3, true, 3, 12, boundCPUSet},
		{"a limit equal to a set", 3, 3, 3, true, 3, 12, boundQuota},
		{"an unread machine", 3, 0, 3, false, 3, 0, boundNone},
		{"a set above the processors", 2, 0, 2, false, 3, 12, boundCPUSet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if cpus, bound := allotmentOf(tc.processors, tc.limit, tc.found, tc.cpuset, tc.machine); cpus != tc.want || bound != tc.bound {
				t.Errorf("allotmentOf(%v, %v, %v, %v, %v) = %v, %q; want %v, %q", tc.processors, tc.limit, tc.found, tc.cpuset, tc.machine, cpus, bound, tc.want, tc.bound)
			}
		})
	}
}

// The kernel reads a cgroup tree: a cpu.max from the process's cgroup and its ancestors, and its effective CPU set against
// the machine's online CPUs. A static CPU manager's pod has a set of whole CPUs and cpu.max "max"; that set bounds it.
func TestTheKernelCountsAQuotaOrARestrictedCPUSetAsTheWorkersBound(t *testing.T) {
	for _, tc := range []struct {
		name, cpuMax, cpuset string // cpuset "" writes no cpuset.cpus.effective.
		cpus                 float64
		bound                string
	}{
		{"a restricted set only", "max 100000", "2-3,8", 3, boundCPUSet},
		{"a quota only", "250000 100000", "0-11", 2.5, boundQuota},
		{"a quota below a restricted set", "150000 100000", "1,6-7", 1.5, boundQuota},
		{"a restricted set below a quota", "350000 100000", "1,6-7", 3, boundCPUSet},
		{"neither", "max 100000", "", 12, boundNone},
		{"a set of every CPU", "max 100000", "0-11", 12, boundNone},
		{"half a CPU", "50000 100000", "", 0.5, boundQuota},
		{"a thousand CPUs", "100000000 100000", "", 12, boundNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			own := filepath.Join(dir, "cgroup")
			group := filepath.Join(dir, "fs", "worker")
			if err := os.MkdirAll(group, 0o755); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{own: "0::/worker\n", filepath.Join(group, "cpu.max"): tc.cpuMax + "\n", filepath.Join(dir, "online"): "0-11\n"}
			if tc.cpuset != "" {
				files[filepath.Join(group, "cpuset.cpus.effective")] = tc.cpuset + "\n"
			}
			for file, text := range files {
				if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			k := &osKernel{cgroupFile: own, cgroupDir: filepath.Join(dir, "fs"), onlineFile: filepath.Join(dir, "online"), processors: 12}
			if cpus, bound := k.Allotment(), k.Bound(); cpus != tc.cpus || bound != tc.bound {
				t.Errorf("Allotment(), Bound() = %v, %q; want %v, %q", cpus, bound, tc.cpus, tc.bound)
			}
		})
	}
}
