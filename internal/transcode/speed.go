package transcode

import (
	"fmt"
	"math"

	playback "jellyscale/internal/spec"
)

// The price table is in cores of one named reference machine (docs/engine/workers.md), and each
// worker advertises its capacity in those units. It starts from its CPU quota or restricted CPU set, half its processors
// when it has neither, each CPU at the speed its start-up probe found (probe.go), or worker.cores if that is fewer, and
// learns what it holds from the jobs it runs (capacity_learn.go, capacity_sampler.go). Load beside the probe makes it read
// slow, so the probe sets the start and never the ceiling a job's speed may raise the figure to.

// dearestRow is the price of the dearest non-provisional job in the table, the HEVC fallback of a 4K source (4.0 cores).
var dearestRow = playback.Spec{Recode: "hevc", Width: 1920, Height: 1080, SourceHeight: 2160}.Cost()

// Where a worker's capacity comes from, as the log and the labels of /metrics say it.
const (
	sourceAssumed  = "assumed"  // The CPUs it may use, each at the speed its probe found.
	sourceCeiling  = "ceiling"  // worker.cores, or Worker.Slots in tests, holds it below them.
	sourceDeclared = "declared" // The pod's CPU request, times the speed its probe found.
	sourceLearned  = "learned"  // Moved by what its jobs showed.
)

// start is the figure the worker begins from and where it comes from: worker.cores when it is at or below the CPUs it
// may use, else the pod's declared CPU request (each CPU at the speed its probe found, never above the CPUs the process
// may use), else its whole CPU quota or CPU set, else half its processors (startFigure). Worker.Slots, which capacity
// learning leaves as it was, is that many cores.
func (w *Worker) start() (float64, string) {
	if w.Cores <= 0 && w.Slots > 0 {
		return float64(w.Slots), sourceCeiling
	}
	if declared, _ := declaredCPU(w.kernel().Allotment()); declared > 0 {
		if w.Cores > 0 && w.Cores <= declared {
			return w.Cores, sourceCeiling
		}
		return min(declared*w.cpuSpeed(), declared), sourceDeclared
	}
	kernel := w.kernel()
	figure, source := startFigure(kernel.Allotment(), w.Cores, kernel.Bound() != boundNone)
	if source == sourceAssumed {
		figure *= w.cpuSpeed()
	}
	return figure, source
}

// cpuSpeed is reference cores per CPU the start-up probe found, 1 when it has not run or could not.
func (w *Worker) cpuSpeed() float64 {
	w.capacity.mu.Lock()
	defer w.capacity.mu.Unlock()
	if w.capacity.speed > 0 {
		return w.capacity.speed
	}
	return 1
}

// most is the highest figure the worker may learn up to: the CPUs it may use, or an operator's ceiling below them.
// Worker.Slots holds it where it started.
func (w *Worker) most() float64 {
	if w.Cores <= 0 && w.Slots > 0 {
		return float64(w.Slots)
	}
	declared, _ := declaredCPU(w.kernel().Allotment())
	if declared > 0 {
		if w.Cores > 0 && w.Cores <= declared {
			return w.Cores
		}
		return declared
	}
	allotment := w.kernel().Allotment()
	if w.Cores > 0 && w.Cores < allotment {
		return w.Cores
	}
	// Not scaled by the probe: one taken beside another tenant's load reads slow (1.03 against 0.65 CPU-seconds per
	// film-second on the same three CPUs), and only a job's evidence, never a paused sample, raises the figure.
	return allotment
}

// least is the lowest figure the worker may learn down to: a quarter of its start, where a whole quota counts as half, as
// for a worker without one, so that a quota of 16 can still learn below the dearest row.
func (w *Worker) least() float64 {
	start, source := w.start()
	if source == sourceDeclared || source == sourceAssumed && w.kernel().Bound() != boundNone {
		start /= 2
	}
	return floorOfStart * start
}

// cores is the figure the worker starts from. What it holds now is in registered.
func (w *Worker) cores() float64 {
	figure, _ := w.start()
	return figure
}

// registered is the cores and slots a worker row carries: the figure the worker holds, which is its start until a move.
// A worker without a transcode store runs no transcode, and has none. Slots are the cores rounded up, so that a replica of
// the release before, which counts a worker by slots > 0, counts this one.
func (w *Worker) registered() (cores float64, slots int) {
	if w.Segments == nil {
		return 0, 0
	}
	w.setID()
	cores, _ = w.heldCapacity()
	return cores, int(math.Ceil(cores))
}

// SayCapacity says once, at the worker's start, what capacity it counts and where it comes from, and says again, once,
// where that is below what the dearest job needs: the worker then refuses or shares that play, and the operator should
// read why from the start and not from a viewer's complaint. The same figures are on /metrics.
func (w *Worker) SayCapacity() {
	w.setID()
	if w.Segments == nil {
		return // No transcode store: no transcode, and no capacity.
	}
	cores, source := w.heldCapacity()
	allotment := w.kernel().Allotment()
	note := slotsNote(w.Cores, w.Slots, allotment)
	if source == sourceAssumed {
		note = assumedNote(w.Cores, w.kernel().Bound())
	}
	if source == sourceDeclared {
		declared, from := declaredCPU(w.kernel().Allotment())
		start, _ := w.start()
		note = fmt.Sprintf("the pod's declared CPU %s is %g cores: the probe calibrates each CPU to a %g-core start, jobs may lower the figure but never raise it, and an idle gap may return only to that start", from, declared, start)
	}
	attrs := []any{"cores", cores, "source", source, "processors", int(math.Ceil(allotment)), "quota", w.quota(), "bound", w.bound()}
	w.capacity.mu.Lock()
	probed, how, probeErr, rehearsed := w.capacity.probed, w.capacity.probeHow, w.capacity.probeErr, w.capacity.rehearsed
	w.capacity.mu.Unlock()
	if probed > 0 {
		attrs = append(attrs, "speed", w.cpuSpeed(), "probe", probed, "how", how)
	}
	if rehearsed > 0 {
		attrs = append(attrs, "rehearsal", rehearsed)
	}
	if note != "" {
		attrs = append(attrs, "note", note)
	}
	w.Log.Info("transcode capacity", attrs...)
	if probeErr != nil {
		w.Log.Warn("transcode capacity probe failed", "error", probeErr, "cores", cores,
			"note", "the worker counts each CPU at the reference speed, which overstates a slower CPU, until its jobs show what it holds; the probe needs ffmpeg on PATH")
	}
	if film := rehearsed * rehearsalToFilm; film > 0 && film < 1 {
		w.Log.Warn("transcode tone-map rehearsal below real time", "speed", film,
			"note", "will be confirmed while idle; until then a 4K HDR tone map is not given to this worker alone and Play treats the reading as temporary unless cores, memory or scratch fall short")
	}
	if w.belowDearest() {
		w.Log.Warn("transcode capacity below the dearest row", "cost", dearestRow, "cores", cores,
			"note", "plays that cost more than its cores are refused or shared with a second worker")
	}
}

// assumedNote is what the start line tells the operator of an assumed capacity. A worker.cores that is set, and so at or
// above the CPUs (below them it would hold the figure, source ceiling), is said not to be counted, rather than suggested.
func assumedNote(ceiling float64, bound string) string {
	limit := map[string]string{boundQuota: "CPU limit", boundCPUSet: "CPU set"}[bound]
	switch {
	case ceiling > 0 && bound != boundNone:
		return "worker.cores is at or above the " + limit + ", so it is not counted as written: the worker starts from its " + limit + ", each CPU at the speed its probe found, and learns what it holds from its jobs"
	case ceiling > 0:
		return "worker.cores is at or above the processors, so it is not counted as written: the worker starts from half its processors, each at the speed its probe found, and learns what it holds from its jobs"
	case bound != boundNone:
		return "the " + limit + " is counted whole, each CPU at the speed its probe found, until the worker's jobs show what it holds; set worker.cores to cap it"
	}
	return "no CPU limit at or below the processors bounds it: half the processors are counted, each at the speed its probe found, until the worker's jobs show what it holds; set worker.cores to cap it"
}

// slotsNote is what the start line tells the operator whose figure comes from Worker.Slots (which counts when worker.cores
// is not set) above the processors: slots count as that many cores even there, so the worker starts, and learns downward from, a
// figure the processors cannot give. It is "" for every other start.
func slotsNote(cores float64, slots int, allotment float64) string {
	if cores > 0 || float64(slots) <= allotment {
		return ""
	}
	return "Slots count as that many cores even above the processors, so learning starts there"
}

// quota is the CPU quota or CPU set that bounds the worker, which an assumed start counts whole; 0 when neither does and an
// assumed start is half the processors.
func (w *Worker) quota() float64 {
	if w.kernel().Bound() == boundNone {
		return 0
	}
	return w.kernel().Allotment()
}

// bound names what bounds the worker for the start line and /metrics: quota, cpuset or none.
func (w *Worker) bound() string {
	if bound := w.kernel().Bound(); bound != boundNone {
		return bound
	}
	return "none"
}

// belowDearest says whether the capacity the worker counts is below the dearest row of the price table.
func (w *Worker) belowDearest() bool {
	cores, _ := w.registered()
	return w.Segments != nil && cores < dearestRow
}
