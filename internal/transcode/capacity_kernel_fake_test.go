package transcode

import (
	"context"
	"sync"
	"time"
)

// What a worker reads of the CPU, set by the test. It is in an untagged file so that the unit tier can
// inject the CPUs a worker may use instead of reading the host's cpu.max, which on a runner with a cgroup limit is not
// GOMAXPROCS and would change the answer of a test that forces GOMAXPROCS. It implements the Kernel interface the build
// adds (capacity_learn_integration_test.go lists it).
type fakeKernel struct {
	mu     sync.Mutex
	cpus   float64
	demand float64
	err    error
	// bound is what bounds cpus (Kernel.Bound); busiest is the runnable share of every job's busiest thread, none when 0.
	bound   string
	busiest float64
	asked   []time.Time // When each Demand was asked: the worker's sampler, by mechanism.
	// memory and free are the cgroup memory limit and the free scratch; zero shows plenty of both, as cpus shows 64,
	// and a negative memory shows no limit.
	memory, free int64
	// probe is the start-up probe's CPU-seconds per film-second, the reference's when 0; cpu is every process's time on a
	// CPU, none read when nil. pressure is PSI's "some avg10", pressureOK false where PSI is missing.
	probe      float64
	probeHow   string // How the probe ran, on an SMT sibling pair when "".
	probeErr   error
	cpu        map[int]float64
	pressure   float64
	pressureOK bool
	// during runs while a probe runs, as a job claimed beside it would.
	// duringRehearse runs while a rehearsal runs.
	during         func()
	duringRehearse func()
	// rehearse is the film-seconds a second the tone-map rehearsal made, a fast machine's when 0.
	rehearse    float64
	rehearseErr error
}

func (k *fakeKernel) Rehearse(context.Context) (float64, error) {
	if k.duringRehearse != nil {
		k.duringRehearse()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.rehearse == 0 {
		return fastRehearsal, k.rehearseErr
	}
	return k.rehearse, k.rehearseErr
}

// fastRehearsal is a tone map no rehearsal gate holds back.
const fastRehearsal = 3.0

func (k *fakeKernel) Probe(context.Context) (float64, string, error) {
	if k.during != nil {
		k.during()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	how := k.probeHow
	if how == "" {
		how = probePinnedPair
	}
	if k.probe == 0 {
		return probeReference, how, k.probeErr
	}
	return k.probe, how, k.probeErr
}

func (k *fakeKernel) CPU(pid int) (float64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	seconds, ok := k.cpu[pid]
	return seconds, ok
}

func (k *fakeKernel) CPUPressure() (float64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.pressure, k.pressureOK
}

func (k *fakeKernel) Memory() int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.memory < 0 {
		return 0
	}
	return orPlenty(k.memory)
}

func (k *fakeKernel) FreeSpace(string) int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return orPlenty(k.free)
}

func orPlenty(n int64) int64 {
	if n > 0 {
		return n
	}
	return 1 << 40
}

func (k *fakeKernel) Readable() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.err
}

func (k *fakeKernel) Allotment() float64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.cpus
}

func (k *fakeKernel) Demand([]int) (float64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.asked = append(k.asked, time.Now())
	return k.demand, k.err
}

func (k *fakeKernel) Bound() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.bound
}

func (k *fakeKernel) Busiest(int) (float64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.busiest, k.busiest > 0
}

// demandTimes are the moments Demand was asked, oldest first; its length is the count.
func (k *fakeKernel) demandTimes() []time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]time.Time(nil), k.asked...)
}

func (k *fakeKernel) wants(demand float64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.demand = demand
}

// starvedKernel is a kernel on which the worker's ffmpeg wanted 1.5 times its 4 CPUs: a throttled worker, or one starved by
// hogs. idleKernel is one on which it wanted a sixteenth of them: the CPU is not what slows its jobs.
func starvedKernel() *fakeKernel { return starvedKernelOn(4) }
func idleKernel() *fakeKernel    { return idleKernelOn(4) }

// starvedKernelOn and idleKernelOn are the same on a machine that may use cpus processors: a fresh worker starts at half
// their number, so a fixture whose job needs a start of 4 says it has 8 (see startFigure).
func starvedKernelOn(cpus float64) *fakeKernel {
	return &fakeKernel{cpus: cpus, demand: 1.5 * cpus}
}

func idleKernelOn(cpus float64) *fakeKernel { return &fakeKernel{cpus: cpus, demand: 0.25} }

// referenceProbe is the machine's own kernel with its CPUs probed at the reference's speed: a worker process of the
// tests starts at its CPUs as GOMAXPROCS sets them, whatever CPU the runner has.
type referenceProbe struct{ Kernel }

func (referenceProbe) Probe(context.Context) (float64, string, error) {
	return probeReference, probePinnedPair, nil
}

// Rehearse is fixed too, or a slow runner would be refused the 4K tone maps a fast one is given.
func (referenceProbe) Rehearse(context.Context) (float64, error) { return fastRehearsal, nil }
