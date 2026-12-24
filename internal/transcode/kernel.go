package transcode

import "context"

// Kernel is what a worker reads of the machine: its CPU, to learn its capacity, and its memory and disk, for its budgets. Worker.Kernel is nil for the
// kernel's own figures (osKernel); a test sets its own.
type Kernel interface {
	// Readable is nil when the scheduler's figures can be read. Asked once, at the worker's start.
	Readable() error
	// Allotment is the CPUs the worker may use: a container's cpu.max as written, which may be fractional, or its CPU set
	// when that is smaller than the machine, whichever is less, else the processors the process may use, and never more
	// than those.
	Allotment() float64
	// Demand is the CPU-seconds per second the processes wanted over about the last ten seconds: time on a CPU plus time
	// waiting on a run queue. The wait is what shows a CPU that others take or a cgroup throttles.
	Demand(pids []int) (float64, error)
	// Bound is what bounds the allotment: boundQuota (a cpu.max at or below the processors), boundCPUSet (a CPU set smaller
	// than the machine's CPUs, and below any cpu.max) or boundNone, when the allotment is every processor.
	Bound() string
	// Busiest is the share of the window of the last Demand that the busiest thread of pid was runnable: on a CPU plus on a
	// run queue. ok is false when the kernel has no window for pid, as for a process the last Demand did not read twice.
	Busiest(pid int) (share float64, ok bool)
	// CPU is the seconds pid has spent on a CPU since it started, its ended threads included; ok is false when unread.
	CPU(pid int) (seconds float64, ok bool)
	// Probe is the CPU-seconds per film-second of the probe (probe.go) on one saturated SMT sibling pair of the CPUs the
	// worker may use. Asked at the worker's start, and again while it is idle, only of a worker whose start is assumed
	// from its CPUs.
	// how says how it ran (probeCPU).
	Probe(ctx context.Context) (score float64, how string, err error)
	// Rehearse is how many times real time the worker's CPUs tone map a generated 4K HDR picture (rehearsal.go). Asked
	// when Probe is.
	Rehearse(ctx context.Context) (speed float64, err error)
	// CPUPressure is cgroup v2's cpu.pressure "some avg10", the percentage of the last ten seconds in which at
	// least one task waited for a CPU; ok is false where PSI is not available, so the caller falls back to job speeds.
	CPUPressure() (avg10 float64, ok bool)
	// Memory is the bytes the worker may use: the smallest memory.max of its cgroups; 0 when it has none.
	Memory() int64
	// FreeSpace is the bytes free for the worker on the filesystem of dir; 0 when it cannot be read.
	FreeSpace(dir string) int64
}

// What bounds a worker's allotment (Kernel.Bound). A bounded worker starts at its whole allotment.
const (
	boundNone   = ""
	boundQuota  = "quota"
	boundCPUSet = "cpuset"
)

// systemKernel is the kernel of a worker that is given none. It is shared, as the machine is.
var systemKernel Kernel = &osKernel{}

// SystemKernel is the machine's own kernel, which a worker given none reads; one that wraps it may change what it says.
func SystemKernel() Kernel { return systemKernel }

func (w *Worker) kernel() Kernel {
	if w.Kernel != nil {
		return w.Kernel
	}
	return systemKernel
}
