package transcode

import "time"

// A worker learns what it holds from the jobs it runs. Capacity is the price a worker keeps at
// 1.2 times real time, E = sum(price x speed) / 1.2, in the unit the prices and the admission bound are in. The design, with
// its measurements and the reasons for each number, is in docs/transcoding.md ("Learning capacity").
//
// The estimator is the arithmetic only: a sample goes in, with the time it was taken at, and the figure comes out. It reads
// no clock and touches no process, so the worker's sampler (capacity_sampler.go) and the unit tests drive it alike.

const (
	// admissionBound is the speed, in film seconds per second, a job must make to be held.
	admissionBound = 1.2
	// cpuKnee is the share of its processors that a worker's ffmpeg must want for a slow job to be the CPU's doing: a job that
	// waits for a read or a store wants 0.44 or less of them, one that is starved 1.86 or more (docs/transcoding.md).
	cpuKnee = 0.9
	// starvedThread is the share of a window a slow job's busiest thread must be runnable for the job to show the CPU slows
	// it, on a worker with no CPU quota: input-paced jobs read 0.06 to 0.10, starved or slow-CPU jobs 0.70 to 1.0
	// (docs/engine/workers.md).
	starvedThread = 0.5
	// evidenceStarved is what a lowering learned from the slow jobs' own threads says, in the worker's log.
	evidenceStarved = "per-job CPU starvation"
	// evidencePaused is what a lowering learned from jobs paused at their lead says.
	evidencePaused = "paused jobs' CPU per film-second"
	// deadBand is the margin either way inside which a sample neither lowers nor raises the figure: E repeats to 3% from run
	// to run, and the x264 rows sit within 14% of their median.
	deadBand = 0.1
	// samplesToLower consecutive low samples lower the figure, to their mean. A burst of load of 8 s or less cannot make so
	// many (a sample is a 10 s window taken every 3 s).
	samplesToLower = 7
	// samplesToRise consecutive samples that show more raise it, to the least of them.
	samplesToRise = 3
	// jobMatures is how long after its first output a job's speed counts: the length of a job's warm-up, and of the young
	// restarts of a store that holds puts for a lease.
	jobMatures = 15 * time.Second
	// floorOfStart is the least a figure falls to, as a share of its start (of half a whole quota's, Worker.least): a bad
	// sample cannot zero a worker.
	floorOfStart = 0.25
	// firstGapLeases is the first wait before a lowered figure that no job has tested rises by time; it doubles each time
	// a job shows the rise wrong, up to longestGap.
	firstGapLeases = 30
	longestGap     = 7 * 24 * time.Hour
)

// learnJob is a running job as one sample sees it.
type learnJob struct {
	Price    float64       // playback.Spec.Cost of the job.
	Speed    float64       // ffmpeg's own speed over the sample's window, paused time left out.
	Age      time.Duration // Since the job's first output, at the sample.
	Paused   bool          // At its lead at any moment of the window.
	Copy     bool          // A copy: left out of the sum, voids nothing.
	Audio    bool          // An independent audio-only job: left out of the sum, voids nothing.
	Fallback bool          // An HEVC or AV1 fallback: its CPU is not what its price says, so its speed is never a sample.
	// Provisional: the job's price is a guess for a source nobody measured, so its speed would
	// teach the worker more than it holds. The sample is void.
	Provisional bool
	// GPUPure: a pure hardware decode + VPP + encode job whose CPU use is
	// negligible; skipped like Copy/Audio so concurrent CPU jobs keep learning.
	GPUPure bool
	// Class is the kind of re-encode (playback.Spec.CapacityClass): its speed teaches
	// that class's rating. Empty for a copy or a kind that has no class.
	Class string
	// Busiest is the share of the window its busiest ffmpeg thread was runnable (on a CPU plus on a run queue); 0 when unread.
	Busiest float64
	// CPU is the seconds its ffmpeg spent on a CPU while it made Film seconds of film, since the sampler first saw that
	// process; both 0 when unread. They price a job paused at its lead, whose speed says nothing of the CPU.
	CPU, Film float64
}

// learnSample is what the worker saw over one window.
type learnSample struct {
	At         time.Time
	Allotment  float64 // CPUs the worker may use.
	Quota      bool    // A CPU quota bounds the worker, whose throttling shows as demand at it.
	Demand     float64 // CPU-seconds per second its transcode ffmpeg processes wanted: on a CPU plus on a run queue.
	Jobs       []learnJob
	JobEnded   bool // A job ended in the window.
	Extraction bool // The worker's own extraction ran at any moment of the window.
	Unreadable bool // The kernel's figures could not be read.
}

// What a sample is void for. A void sample moves nothing and leaves the streaks as they were.
const (
	voidNotCPUBound = "not_cpu_bound"
	voidPaused      = "paused"
	voidMixedLoad   = "mixed_load"
	voidUnreadable  = "unreadable"
	voidProvisional = "provisional_price"
	voidWarmup      = "warm_up"
)

// startFigure is the figure a worker begins from: an operator's ceiling when it is below the CPUs, else the whole of a
// CPU quota or restricted CPU set, else half the CPUs it may use. A quota or set is what the operator gave the worker, and a
// job that wants more than it is throttled, or queued, into demand at it, which lowers the figure in seven samples. Without one, half is honest where
// every processor is not: the machine is shared. The worker scales an assumed figure by its start-up probe's speed
// (Worker.start) and learns up from its own jobs, to at most the CPUs it may use at that speed (capacityEstimator.AllowUpTo).
// ceiling 0 is none.
func startFigure(allotment, ceiling float64, limited bool) (figure float64, source string) {
	switch {
	case ceiling > 0 && ceiling < allotment:
		return ceiling, sourceCeiling
	case limited:
		return allotment, sourceAssumed
	}
	return allotment / 2, sourceAssumed
}

// streak is a run of consecutive samples that point the same way.
type streak struct {
	n          int
	sum, least float64
	starved    bool // A sample of it counted only by the slow jobs' own threads.
	paused     bool // A sample of it priced jobs paused at their lead by their CPU.
	extraction bool // A sample of it had the worker's own extraction in its window.
}

func (s *streak) add(estimate float64) {
	if s.n == 0 || estimate < s.least {
		s.least = estimate
	}
	s.n++
	s.sum += estimate
}

func (s *streak) mean() float64 { return s.sum / float64(s.n) }

func (s *streak) reset() { *s = streak{} }

type capacityEstimator struct {
	start, figure float64
	// most is the highest figure a sample may raise to: the CPUs the worker may
	// use, which a start below them leaves room to learn up to.
	most   float64
	floor  float64 // The lowest figure a sample may lower to.
	high   float64 // The figure a timed rise returns to: what jobs confirmed, or an unrefuted start.
	source string
	// confirmedHigh is the highest figure clean samples or a rise from evidence have confirmed; a timed rise
	// never returns above it. lowerOnly says a declared figure may be lowered by jobs but never raised by them;
	// declared is the pod's request, an upper bound for a timed rise. moved is whether a sample has moved the
	// figure, and settled whether one with no extraction in its window has: only a figure that has not been
	// settled is lowered beside an extraction.
	confirmedHigh             float64
	moved, settled, lowerOnly bool
	declared                  float64

	low, rise streak
	confirmed int // Consecutive samples at or above 0.9 of the figure since a timed rise.

	// A timed rise returns the figure to its start when no job has tested the lowered one for gap. pendingRise is
	// the rise a job has not yet confirmed or refuted. failedRises counts the refuted ones since the last confirmation.
	firstGap, gap time.Duration
	anchor        time.Time // The later of the last move and the last sample that counted.
	pendingRise   bool
	failedRises   int
	failedNow     bool

	evidence string // What the last move learned from, when it is not the worker's whole demand.
}

func newCapacityEstimator(start float64, source string, lease time.Duration, at time.Time) *capacityEstimator {
	gap := firstGapLeases * lease
	return &capacityEstimator{start: start, figure: start, most: start, floor: floorOfStart * start, high: start, source: source, firstGap: gap, gap: gap, anchor: at}
}

// AllowUpTo lets a worker's figure learn up to most, the CPUs it may use, which its start is below.
func (e *capacityEstimator) AllowUpTo(most float64) {
	if most > e.most {
		e.most = most
	}
}

// Declare makes the figure a pod's declared CPU capacity: jobs may only lower it, and an idle gap may
// return it to the calibrated start, never to a figure jobs never confirmed.
func (e *capacityEstimator) Declare(declared float64) {
	e.lowerOnly, e.declared = true, declared
	e.most = e.figure
	e.high = e.start
}

// Restart moves the start to what a later probe found, and the floor with it. A declared worker's ceiling is its
// calibrated declared start: before clean job evidence it follows the reading either way, and a faster reading after
// jobs ran raises the ceiling again (the figure with it, unless a clean job lowered it). An assumed worker keeps a
// settled figure against a slower reading; the first probe after a failed start replaces the reference-speed start,
// capping the rise target so an unconfirmed worker cannot snap back to it.
func (e *capacityEstimator) Restart(start, floor float64, first bool) {
	if e.lowerOnly {
		cal := min(start, e.declared)
		switch {
		case first || !e.settled:
			// No clean job has settled the figure: follow the calibration, as on the first probe. A figure a
			// genuine job lowered stays; one above the new calibration, from the failed probe's raw start, does not.
			e.start, e.floor, e.high = cal, floor, cal
			if !e.moved || (first && e.figure > cal) {
				e.figure = cal
			}
		case cal > e.start:
			// A faster idle probe after jobs ran: raise the start and the ceiling to what the CPUs now read.
			// Jobs never raise a declared figure, so raise it only if no clean job lowered it.
			e.start, e.floor = cal, floor
			e.high = max(e.high, cal)
			if !e.moved {
				e.figure = cal
			}
		}
		return
	}
	if start <= e.start && !first && e.settled {
		return
	}
	e.start, e.floor = start, floor
	switch {
	case !e.settled && !e.moved:
		e.figure, e.high = start, start
	case first:
		// The failed start probe counted the CPUs at the reference speed; a job may have lowered the figure since.
		// Keep what jobs confirmed, but not the raw start an unconfirmed worker would snap back to.
		e.high = max(min(e.high, start), e.confirmedHigh)
	}
}

// AllowDownTo lets a worker's figure learn down to floor, below a quarter of its start.
func (e *capacityEstimator) AllowDownTo(floor float64) {
	if floor < e.floor {
		e.floor = floor
	}
}

// SetFirstGap overrides the initial timed-rise wait (default firstGapLeases * lease).
func (e *capacityEstimator) SetFirstGap(gap time.Duration) {
	if gap > 0 {
		e.firstGap, e.gap = gap, gap
	}
}

func (e *capacityEstimator) Figure() float64 { return e.figure }

// tested says whether the worker's jobs have moved the figure or confirmed it.
func (e *capacityEstimator) tested() bool { return e.moved || e.settled }

// Evidence is what the last move learned from when it was not the worker's whole demand, else "".
func (e *capacityEstimator) Evidence() string { return e.evidence }

// Source is where the figure comes from: what the worker started from until a sample has moved it, then "learned".
func (e *capacityEstimator) Source() string {
	if e.moved {
		return "learned"
	}
	return e.source
}

// TakeFailedRise reports, once, that the last move was a lowering that refuted a timed rise, and how many have been
// refuted since one was confirmed.
func (e *capacityEstimator) TakeFailedRise() (refuted int, failed bool) {
	failed, e.failedNow = e.failedNow, false
	return e.failedRises, failed
}

// Observe takes one sample and says why it was void, if it was.
func (e *capacityEstimator) Observe(s learnSample) (void string) {
	// The clock of a timed rise (Tick) runs only while nothing stops the worker from learning. A sample taken while its own
	// extraction runs is void for a settled figure and teaches an unsettled one only a lowering, so it cannot say that
	// no job has tested the figure: it holds the clock, and the gap resumes when the extraction has been out of the sample's
	// window. Samples void for any other reason leave the clock alone, as the design record has it: a rise is due when no
	// sample has counted for the gap (docs/transcoding.md, section 4).
	if s.Extraction {
		e.anchor = s.At
	}
	if s.Unreadable {
		return voidUnreadable
	}
	var jobs []learnJob
	for _, job := range s.Jobs {
		if !job.Copy && !job.Audio && !job.GPUPure {
			jobs = append(jobs, job)
		}
	}
	if void := voidOf(jobs, s.JobEnded); void != "" {
		return void
	}
	if anyPaused(jobs) {
		return e.observePaused(jobs, s)
	}
	cpuBound := s.Demand >= cpuKnee*s.Allotment
	slow, price, held := false, 0.0, 0.0
	for _, job := range jobs {
		slow = slow || job.Speed < admissionBound
		price += job.Price
		held += job.Price * job.Speed / admissionBound
	}
	// Without a CPU quota the allotment may be CPUs that others share, which a worker's ffmpeg may never want 0.9 of, so a
	// slow job counts too when each slow job's own busiest thread was runnable for most of the window: a job that waits on
	// its input or store is blocked, not runnable, whatever its neighbours do. A CPU set, even one of its own, keeps this
	// rule: busy neighbours on a shared set take CPU without raising the demand. A worker with a quota keeps the demand alone.
	starved := slow && !cpuBound && !s.Quota && slowJobsStarved(jobs)
	cpuBound = cpuBound || starved
	switch {
	case slow && !cpuBound:
		return voidNotCPUBound
	case !cpuBound:
		held = price // Every job holds its price at least; the speed of a job that did not want the CPU is no capacity.
	}
	beside := s.Extraction
	if beside && e.settled {
		return ""
	}
	lowers := slow && held < (1-deadBand)*e.figure
	rises := held > (1+deadBand)*e.figure
	if beside && !lowers {
		e.low.reset()
		return ""
	}
	if !beside {
		e.anchor = s.At
	}
	if held >= (1-deadBand)*e.figure && !lowers {
		e.confirmed++
	} else {
		e.confirmed = 0
	}
	// Three clean samples that hold the figure settle it, a start too: from then on an extraction cannot move it,
	// and a timed rise may return to it after a lowering.
	if e.confirmed >= samplesToRise {
		e.settled = true
		e.confirmedHigh = max(e.confirmedHigh, e.figure)
	}
	switch {
	case lowers:
		e.rise.reset()
		e.low.add(held)
		e.low.starved = e.low.starved || starved
		e.low.extraction = e.low.extraction || s.Extraction
		if e.low.n >= samplesToLower {
			e.lower(e.low.mean(), s)
		}
	case rises:
		e.low.reset()
		e.rise.add(held)
		if e.rise.n >= samplesToRise {
			e.raise(e.rise.least, s.At)
		}
	default:
		e.low.reset()
		e.rise.reset()
	}
	if e.pendingRise && e.confirmed >= samplesToRise {
		e.confirmRise()
	}
	return ""
}

// slowJobsStarved says whether every job under the admission bound shows, by its busiest thread, that the CPU slowed it.
func slowJobsStarved(jobs []learnJob) bool {
	for _, job := range jobs {
		if job.Speed < admissionBound && job.Busiest < starvedThread {
			return false
		}
	}
	return true
}

// voidOf says why the jobs of a sample cannot be read as the worker's capacity, or "".
func voidOf(jobs []learnJob, ended bool) string {
	if len(jobs) == 0 {
		return voidMixedLoad
	}
	void := ""
	for _, job := range jobs {
		switch {
		case job.Provisional:
			// The price is a guess: the speed it implies is no evidence of what the worker holds.
			return voidProvisional
		case job.Age < jobMatures:
			void = voidWarmup
		case job.Fallback:
			void = voidMixedLoad
		}
	}
	if ended {
		void = voidMixedLoad
	}
	return void
}

func anyPaused(jobs []learnJob) bool {
	for _, job := range jobs {
		if job.Paused {
			return true
		}
	}
	return false
}

// pausedLeast is the film the paused jobs of a sample must have made, together, for their CPU to price it: a few
// seconds of a job's start, which seeks and fills the encoder, cost more than they make.
const pausedLeast = 10.0

// observePaused learns from a sample in which a job waited at its lead, so its speed says nothing of the CPU: what its
// jobs' CPU made instead. If the worker's CPUs all made film at the rate these jobs did, it would hold
// allotment x (price x film) / CPU at real time. A worker that runs lightly spends less CPU per film-second than a full
// one (turbo, idle SMT siblings), so this only lowers the figure, never raises it: what the start-up probe found is
// the ceiling, and a paused sample corrects it when real films cost more.
func (e *capacityEstimator) observePaused(jobs []learnJob, s learnSample) (void string) {
	var cpu, film, work float64
	for _, job := range jobs {
		cpu, film, work = cpu+job.CPU, film+job.Film, work+job.Price*job.Film
	}
	if s.Extraction || cpu <= 0 || film < pausedLeast {
		return voidPaused
	}
	held := s.Allotment * work / cpu / admissionBound
	e.anchor = s.At
	if held >= (1-deadBand)*e.figure {
		e.low.reset()
		return ""
	}
	e.rise.reset()
	e.low.add(held)
	e.low.paused = true
	if e.low.n >= samplesToLower {
		e.lower(e.low.mean(), s)
	}
	return ""
}

func (e *capacityEstimator) lower(mean float64, s learnSample) {
	starved, paused, extraction := e.low.starved, e.low.paused, e.low.extraction
	e.low.reset()
	figure := max(mean, e.floor)
	if figure >= e.figure {
		return
	}
	if e.pendingRise {
		e.gap = min(2*e.gap, longestGap)
		e.failedRises++
		e.failedNow = true
	} else {
		e.gap, e.failedRises = e.firstGap, 0
	}
	e.pendingRise = false
	e.figure, e.moved, e.anchor = figure, true, s.At
	// A lowering from job evidence bounds an assumed figure's timed rise to what jobs confirmed, never to a start
	// they refuted. One whose window had the worker's own extraction is not job evidence: leave the rise to the
	// unrefuted figure. A declared figure keeps its calibrated start as the ceiling jobs may only lower from.
	if !extraction && !e.lowerOnly {
		e.high = max(figure, e.confirmedHigh)
	}
	e.settled = e.settled || !extraction
	e.evidence = ""
	switch {
	case paused:
		e.evidence = evidencePaused
	case starved:
		e.evidence = evidenceStarved
	}
}

func (e *capacityEstimator) raise(least float64, at time.Time) {
	e.rise.reset()
	if e.lowerOnly {
		return
	}
	figure := min(least, e.most)
	if figure <= e.figure {
		return
	}
	e.figure, e.moved, e.settled, e.anchor = figure, true, true, at
	e.evidence = ""
	e.high = max(e.high, figure)
	e.confirmedHigh = max(e.confirmedHigh, figure)
	e.confirmRise()
}

// confirmRise is a rise that jobs showed right: the next lowering starts the gaps again.
func (e *capacityEstimator) confirmRise() {
	e.pendingRise, e.confirmed = false, 0
	e.gap, e.failedRises = e.firstGap, 0
}

// Hold keeps a timed rise waiting while another sample of the worker counts or the
// worker's own extraction is in the window, as Observe holds its own figure's clock.
func (e *capacityEstimator) Hold(at time.Time) { e.anchor = at }

// Tick makes a timed rise if one is due: the figure is lowered, no sample has counted for the gap, so it returns to its
// start for a job to test.
func (e *capacityEstimator) Tick(at time.Time) (rose bool) {
	if e.figure >= e.high || at.Sub(e.anchor) < e.gap {
		return false
	}
	// A rise by time is no clean sample: the figure it returns to has not been tested, so it is not held against an
	// extraction (it may be lowered beside one, never raised) until three clean samples confirm it, or a rise from evidence.
	e.figure, e.anchor, e.settled, e.evidence = e.high, at, false, ""
	e.pendingRise, e.confirmed = true, 0
	e.low.reset()
	e.rise.reset()
	return true
}
