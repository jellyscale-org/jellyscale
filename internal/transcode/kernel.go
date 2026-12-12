package transcode

// Kernel is what a worker reads of the machine: its CPU, to learn its capacity, and its memory and disk, for its budgets. Worker.Kernel is nil for the
// kernel's own figures (osKernel); a test sets its own.
type Kernel interface {
	// Readable is nil when the scheduler's figures can be read. Asked once, at the worker's start.
	Readable() error
	// Allotment is the CPUs the worker may use: a container's cpu.max as written, which may be fractional, else the
	// processors the process may use, and never more than those.
	Allotment() float64
	// Demand is the CPU-seconds per second the processes wanted over about the last ten seconds: time on a CPU plus time
	// waiting on a run queue. The wait is what shows a CPU that others take or a cgroup throttles.
	Demand(pids []int) (float64, error)
	// Memory is the bytes the worker may use: the smallest memory.max of its cgroups, else the machine's MemTotal; 0
	// when neither can be read.
	Memory() int64
	// FreeSpace is the bytes free for the worker on the filesystem of dir; 0 when it cannot be read.
	FreeSpace(dir string) int64
}

// systemKernel is the kernel of a worker that is given none. It is shared, as the machine is.
var systemKernel Kernel = &osKernel{}

func (w *Worker) kernel() Kernel {
	if w.Kernel != nil {
		return w.Kernel
	}
	return systemKernel
}
