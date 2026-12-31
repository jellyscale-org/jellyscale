package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
)

// What a worker has learned of its own capacity. The estimator (capacity_learn.go) is the arithmetic; this
// is the worker's side of it: a sample at each heartbeat while a job runs, the figure written to the worker's row when it
// moves, and what the operator reads of it.

// reasonOwnExtraction is the slow-job reason of a re-encode under real time beside its worker's own extraction.
const reasonOwnExtraction = "own_extraction"

// writeEvery is the least time between two writes of a moved figure to the worker's row.
const writeEvery = 15 * time.Second

// voidLogEvery is the least time between two lines saying why capacity samples are ignored, and voidSummaryEvery how
// long one reason may go unspoken again once its samples have been counted into a line.
const voidLogEvery = time.Minute
const voidSummaryEvery = 5 * time.Minute

// probeWindowSize is the number of undisturbed CPU probe readings kept in the
// rolling median window. With three readings a single outlying probe (slow or
// fast) cannot move the kept score, while two consecutive shifted readings
// update it promptly without lagging a real slowdown or recovery.
const probeWindowSize = 3

type probeReading struct {
	score float64
	how   string
}

// capacityLearning is the worker's capacity. estimator is the sampler's alone; the rest is read by the row, /metrics and the
// log, and is what the worker holds: the figure its row has, which is what admission counts.
type capacityLearning struct {
	estimator *capacityEstimator
	// estimators are the per-class ratings, seeded from the same start and
	// learning from samples of one class alone. The sampler's alone.
	estimators map[string]*capacityEstimator
	unreadable bool
	// speed is reference cores per CPU, from the kept probe score (probed, CPU-seconds per film-second); 0 until a
	// probe has run, and while none could, which probeErr says. probes says the worker probes at all, and probedAt when
	// it last did. probeWindow holds up to probeWindowSize recent undisturbed readings for rolling-median smoothing.
	// probeConfirmed is set once the rolling window has filled with undisturbed readings (or when the start-up
	// probe neither failed nor lowered speed below 1). speed is under mu once the worker runs; the rest is the sampler's.
	speed, probed  float64
	probeErr       error
	probeHow       string // How the probe that gave probed ran (probeCPU).
	probeWindow    []probeReading
	probes         bool
	probeConfirmed bool
	probedAt       time.Time
	// rehearsed is the fastest speed a rehearsal ran at (rehearsal.go), 0 before one has; under mu as speed is.
	// rehearsalConfirmed is set once the bounded post-startup confirmation passes finish (or a pass reads >= 1.0x, or the
	// start-up rehearsal did not restrict admission). hold is the cores an unproven start is held to (confirm), 0 where
	// none is, and support the samples in a row that would raise it; both are the sampler's.
	rehearsed, hold        float64
	rehearsalConfirmed     bool
	rehearsalConfirmPasses int
	support                streak

	mu            sync.Mutex
	held          float64
	heldClasses   map[string]float64
	loggedClasses map[string]float64
	source        string
	wroteAt       time.Time
	pendingStart  bool
	logged        float64
	// voidReason is the last void reason sampled, voidCount the samples of it taken since the log last spoke of
	// ignored samples, and voidAt when it last did.
	voidReason string
	voidCount  int
	voidAt     time.Time

	// gpuRehearsedAt is when the worker last ran an idle GPU pipeline rehearsal
	// retry (when uncalibrated). The sampler's alone.
	gpuRehearsedAt time.Time
	// since is, by job, the ffmpeg process the sampler saw last and its CPU and film when first seen. The sampler's alone.
	since map[int64]usage
}

// usage is a job's ffmpeg process and what it had used and made.
type usage struct {
	pid       int
	cpu, film float64
}

// initCapacity sets the start figure, once, as the worker's ID is set.
func (w *Worker) initCapacity() {
	initCtx := w.InitContext
	if initCtx == nil {
		initCtx = context.Background()
	}
	// A worker that transcodes and counts its CPUs probes them once, before its row is written, so that admission never
	// counts it at the reference speed it may not have.
	if _, source := w.start(); (source == sourceAssumed || source == sourceDeclared) && w.Segments != nil {
		w.capacity.probes, w.capacity.probedAt = true, time.Now()
		ctx, cancel := context.WithTimeout(initCtx, probeTimeout)
		w.capacity.probed, w.capacity.probeHow, w.capacity.probeErr = w.kernel().Probe(ctx)
		cancel()
		if w.capacity.probeErr == nil && !validProbeScore(w.capacity.probed) {
			w.capacity.probeErr = fmt.Errorf("invalid CPU probe score: %v", w.capacity.probed)
		}
		if w.capacity.probeErr != nil {
			w.capacity.probed = 0
		}
		if w.capacity.probeErr == nil {
			w.capacity.probeWindow = []probeReading{{score: w.capacity.probed, how: w.capacity.probeHow}}
			w.capacity.speed = speedAt(w.capacity.probed, w.capacity.probeHow)
		}
		w.capacity.probeConfirmed = w.capacity.probeErr == nil && w.capacity.speed >= 1
		if initCtx.Err() == nil {
			w.rehearse(initCtx)
		}
		w.capacity.rehearsalConfirmed = !w.rehearsalRestricts()
	}
	// GPU pipeline rehearsal runs independently of CPU probing so workers with
	// explicit worker.cores (sourceCeiling) still calibrate gpu_enc_budget.
	if w.GPU != nil && w.Segments != nil && initCtx.Err() == nil {
		w.capacity.gpuRehearsedAt = time.Now()
		w.GPU.rehearsePipeline(initCtx, w.Log)
	}
	start, source := w.start()
	newEstimator := func() *capacityEstimator {
		e := newCapacityEstimator(start, source, w.lease(), time.Now())
		if source == sourceDeclared {
			declared, _ := declaredCPU(w.kernel().Allotment())
			e.Declare(declared)
		} else {
			e.AllowUpTo(w.most())
		}
		e.AllowDownTo(w.least())
		e.SetFirstGap(w.RiseGap)
		return e
	}
	w.capacity.estimator = newEstimator()
	w.capacity.estimators = map[string]*capacityEstimator{}
	w.capacity.loggedClasses = map[string]float64{}
	for _, class := range playback.CapacityClasses() {
		w.capacity.estimators[class] = newEstimator()
		w.capacity.loggedClasses[class] = start
	}
	w.capacity.held, w.capacity.source, w.capacity.logged = start, source, start
	if source == sourceAssumed && w.kernel().Bound() == boundNone && w.Segments != nil && w.Log != nil {
		w.Log.Warn("transcode capacity is assumed from the processors", "cores", start,
			"note", "no CPU request is declared: set requests.cpu on the worker pod, or worker.cores in reference cores, so admission counts what it was given and not half a shared node")
	}
	if err := w.kernel().Readable(); err != nil {
		w.capacity.unreadable = true
		if w.Segments != nil && w.Log != nil {
			w.Log.Warn("transcode capacity cannot be learned", "error", err, "cores", start,
				"note", "the kernel's scheduler figures cannot be read, so a slow CPU cannot be told from a slow store: the capacity stays what the worker started with; set worker.cores to what it holds")
		}
	} else if (source == sourceAssumed || source == sourceDeclared) && w.Cores <= 0 && w.Segments != nil {
		// A start nothing has proven holds one dearest job until its jobs' CPU supports more (confirm). A configured
		// capacity is the operator's word, and a worker that cannot read its jobs' CPU could never be released.
		w.capacity.hold = dearestRow
	}
	w.capacity.heldClasses = w.classFigures()
}

// rehearsalRestricts reports whether the worker's rehearsal reading currently
// restricts 4K HDR tone-map admission.
func (w *Worker) rehearsalRestricts() bool {
	film := w.capacity.rehearsed * rehearsalToFilm
	return w.Cores <= 0 && film > 0 && film < 1
}

// rehearse runs the rehearsal of a worker no setting caps, while its reading could still restrict it, and keeps the
// fastest: load beside one only slows it.
func (w *Worker) rehearse(ctx context.Context) {
	learned := w.capacity.estimators[rehearsedClass] // None at the worker's start.
	if w.Cores > 0 || w.capacity.rehearsed*rehearsalToFilm >= 1 || learned != nil && learned.tested() {
		return
	}
	speed, err := w.kernel().Rehearse(ctx)
	if err != nil {
		if w.Log != nil {
			w.Log.Warn("transcode tone-map rehearsal failed", "error", err)
		}
		return
	}
	w.capacity.mu.Lock()
	defer w.capacity.mu.Unlock()
	w.capacity.rehearsed = max(w.capacity.rehearsed, speed)
}

// recordFailedRehearsalConfirm counts a failed early confirmation attempt and
// clears the unconfirmed flag once the bounded pass count is exhausted so a
// worker never stays rehearsal_unconfirmed indefinitely.
func (w *Worker) recordFailedRehearsalConfirm() bool {
	if w.capacity.rehearsalConfirmed {
		return false
	}
	w.capacity.rehearsalConfirmPasses++
	if w.capacity.rehearsalConfirmPasses < maxRehearsalConfirmPasses {
		return false
	}
	w.capacity.mu.Lock()
	w.capacity.rehearsalConfirmed = true
	w.capacity.mu.Unlock()
	if w.Log != nil {
		w.Log.Warn("transcode tone-map rehearsal confirmation exhausted after errors; keeping start-up reading",
			"speed", w.capacity.rehearsed*rehearsalToFilm)
	}
	return true
}

// confirmRehearsal re-runs the rehearsal during an idle reprobe, ignores
// readings disturbed by a job or extraction starting beside it, and reports
// whether the published rehearsal or confirmation state changed.
func (w *Worker) confirmRehearsal(ctx context.Context, now time.Time, extracting func(window time.Duration) bool) bool {
	learned := w.capacity.estimators[rehearsedClass]
	if w.Cores > 0 || w.capacity.rehearsed*rehearsalToFilm >= 1 || learned != nil && learned.tested() {
		return false
	}
	before := w.capacity.rehearsed
	wasConfirmed := w.capacity.rehearsalConfirmed
	speed, err := w.kernel().Rehearse(ctx)
	if err != nil {
		cleared := w.recordFailedRehearsalConfirm()
		if w.Log != nil {
			w.Log.Warn("transcode tone-map rehearsal failed", "error", err)
		}
		return cleared
	}
	w.liveMu.Lock()
	disturbed := len(w.live) > 0 || w.endedAt.After(now) || extracting(time.Since(now))
	w.liveMu.Unlock()
	if disturbed {
		if w.Log != nil {
			w.Log.Info("transcode tone-map rehearsal ignored", "speed", speed*rehearsalToFilm, "reason", "a job ran beside it")
		}
		return false
	}
	w.capacity.mu.Lock()
	w.capacity.rehearsed = max(w.capacity.rehearsed, speed)
	after := w.capacity.rehearsed
	film := after * rehearsalToFilm
	if !wasConfirmed {
		w.capacity.rehearsalConfirmPasses++
		if film >= 1 || w.capacity.rehearsalConfirmPasses >= maxRehearsalConfirmPasses {
			w.capacity.rehearsalConfirmed = true
		}
	}
	nowConfirmed := w.capacity.rehearsalConfirmed
	w.capacity.mu.Unlock()
	if w.Log != nil {
		if after > before {
			w.Log.Info("transcode tone-map rehearsal updated", "before", before*rehearsalToFilm, "speed", film)
		}
		if film < 1 && !wasConfirmed && nowConfirmed {
			w.Log.Warn("transcode tone-map rehearsal confirmed below real time", "speed", film,
				"note", "a 4K HDR tone map is not given to this worker alone, and is shared with a second or refused at Play, until a real one shows it can keep up")
		}
	}
	return after != before || nowConfirmed != wasConfirmed
}

// heldCapacity is the figure the worker's row holds and where it comes from.
func (w *Worker) heldCapacity() (float64, string) {
	w.setID()
	w.capacity.mu.Lock()
	defer w.capacity.mu.Unlock()
	return w.capacity.held, w.capacity.source
}

// heldClassCores is the per-class figures (and verified GPU capability flags)
// the worker's row holds.
func (w *Worker) heldClassCores() map[string]float64 {
	w.setID()
	w.capacity.mu.Lock()
	classes := make(map[string]float64, len(w.capacity.heldClasses))
	for class, figure := range w.capacity.heldClasses {
		if !strings.HasPrefix(class, gpuCapKeyPrefix) {
			classes[class] = figure
		}
	}
	w.capacity.mu.Unlock()
	for k, v := range w.gpuCapabilityFlags() {
		classes[k] = v
	}
	return classes
}

// capacitySource is the word for where the worker's capacity comes from, as the log and the labels of /metrics say it.
func (w *Worker) capacitySource() string {
	_, source := w.heldCapacity()
	return source
}

// cannotLearn says whether the kernel's figures could not be read at the worker's start.
func (w *Worker) cannotLearn() bool {
	w.setID()
	return w.capacity.unreadable
}

// learnCapacity takes a sample at each heartbeat, and makes a timed rise when one is due.
func (w *Worker) learnCapacity(ctx context.Context) {
	if w.Segments == nil {
		return
	}
	w.setID()
	ticker := time.NewTicker(w.heartbeat())
	defer ticker.Stop()
	for {
		select {
		case now := <-ticker.C:
			w.reprobe(ctx, now, w.extracting)
			w.sampleCapacity(ctx, now)
		case <-ctx.Done():
			return
		}
	}
}

func (w *Worker) sampleCapacity(ctx context.Context, now time.Time) {
	estimator := w.capacity.estimator
	before := estimator.Figure()
	classBefore := w.classFigures()
	if sample, ok := w.sample(now); ok {
		void := estimator.Observe(sample)
		w.noteVoid(void, now)
		w.observeClass(sample)
		w.confirm(sample)
		// A class rating's timed rise waits while the worker is busy with any
		// counted sample, not only one of its own class: an evening of another
		// class's plays must not release a lowered rating.
		if sample.Extraction || void == "" {
			for _, class := range w.capacity.estimators {
				class.Hold(now)
			}
		}
	}
	estimator.Tick(now)
	for _, class := range w.capacity.estimators {
		class.Tick(now)
	}
	if refuted, failed := estimator.TakeFailedRise(); failed {
		attrs := []any{"before", before, "after", estimator.Figure(), "refuted", refuted}
		if refuted >= 2 {
			attrs = append(attrs, "note", "the timed rise keeps failing; set worker.cores to what the worker holds to end the retries")
		}
		w.Log.Warn("transcode capacity timed rise failed", attrs...)
	}
	for _, class := range playback.CapacityClasses() {
		classEstimator := w.capacity.estimators[class]
		if classEstimator == nil {
			continue
		}
		refuted, failed := classEstimator.TakeFailedRise()
		if !failed {
			continue
		}
		attrs := []any{"class", class, "before", classBefore[class], "after", classEstimator.Figure(), "refuted", refuted}
		if refuted >= 2 {
			attrs = append(attrs, "note", "the timed rise keeps failing; set worker.cores to what the worker holds to end the retries")
		}
		w.Log.Warn("transcode capacity class timed rise failed", attrs...)
	}
	w.publishCapacity(ctx, now)
}

// Load beside a probe or rehearsal only makes it read slow, so the worker runs
// them again while idle: up to maxRehearsalConfirmPasses short passes when
// startup contention left a restricting reading (or failed probe), and at most
// once an hour thereafter, only when it runs no job and has run none for a
// minute so it takes no job's CPU.
const (
	reprobeEvery              = time.Hour
	reprobeConfirm            = 90 * time.Second
	reprobeIdle               = time.Minute
	maxRehearsalConfirmPasses = 3
)

// reprobeInterval is the wait before the next idle reprobe: short while an
// unconfirmed restricting start-up rehearsal or probe still needs confirmation,
// hourly thereafter.
func (w *Worker) reprobeInterval() time.Duration {
	learned := w.capacity.estimators[rehearsedClass]
	needRehearseConfirm := w.rehearsalRestricts() && !w.capacity.rehearsalConfirmed && w.capacity.rehearsalConfirmPasses < maxRehearsalConfirmPasses && (learned == nil || !learned.tested())
	needProbeConfirm := !w.capacity.probeConfirmed && (w.capacity.probeErr != nil || (w.capacity.speed > 0 && w.capacity.speed < 1))
	if needRehearseConfirm || needProbeConfirm {
		return orDefault(w.ReprobeConfirmEvery, reprobeConfirm)
	}
	return orDefault(w.ReprobeEvery, reprobeEvery)
}

// validProbeScore rejects non-positive and non-finite scores (NaN, 0, negative, ±Inf)
// before they can enter the rolling window or affect speed calculations.
func validProbeScore(score float64) bool {
	return score > 0 && !math.IsInf(score, 0)
}

// recordProbeReading appends an undisturbed reading to the rolling window
// (bounded to probeWindowSize) and returns the median reading by effective
// score. For a single reading it returns it immediately so boot and recovery
// from a failed start probe have zero delay; for two readings it keeps the
// first so a single outlier cannot move capacity before a third reading breaks
// the tie.
func (c *capacityLearning) recordProbeReading(score float64, how string) probeReading {
	reading := probeReading{score: score, how: how}
	if len(c.probeWindow) < probeWindowSize {
		c.probeWindow = append(c.probeWindow, reading)
	} else {
		copy(c.probeWindow, c.probeWindow[1:])
		c.probeWindow[probeWindowSize-1] = reading
	}
	if len(c.probeWindow) < probeWindowSize {
		return c.probeWindow[0]
	}
	a, b, d := c.probeWindow[0], c.probeWindow[1], c.probeWindow[2]
	if effectiveScore(a.score, a.how) > effectiveScore(b.score, b.how) {
		a, b = b, a
	}
	if effectiveScore(b.score, b.how) > effectiveScore(d.score, d.how) {
		b, d = d, b
	}
	if effectiveScore(a.score, a.how) > effectiveScore(b.score, b.how) {
		a, b = b, a
	}
	return b
}

// reprobe probes the worker's CPUs again if it is due and the worker is idle, smooths undisturbed readings with a
// rolling median of probeWindowSize so a single outlier (slow or fast) cannot sharply move capacity, and moves its
// start to what the median shows: a start no job has confirmed or settled follows the median reading, slower or faster;
// jobs' evidence then keeps the fastest median reading, so a busy neighbour cannot undo what they showed. When an
// early pass runs solely to confirm a restricting start-up rehearsal (probeConfirmed is already true), a slower CPU
// probe is neither adopted nor recorded in the rolling window so transient contention cannot halve the worker's cores
// or taint later hourly probes. extracting says whether the process ran an extraction within a window (mediatool.Extracting).
// rehearseGPUIdle retries an uncalibrated GPU pipeline rehearsal while the
// worker is idle (independent of CPU probing so sourceCeiling workers calibrate
// too) and ignores readings disturbed by concurrent jobs or extractions.
func (w *Worker) rehearseGPUIdle(ctx context.Context, now time.Time, extracting func(window time.Duration) bool) bool {
	if w.GPU == nil || w.Segments == nil || w.GPU.hasCalibratedBudget() {
		return false
	}
	interval := orDefault(w.ReprobeConfirmEvery, reprobeConfirm)
	if !w.capacity.gpuRehearsedAt.IsZero() && now.Sub(w.capacity.gpuRehearsedAt) < interval {
		return false
	}
	w.liveMu.Lock()
	idle := len(w.live) == 0 && now.Sub(w.endedAt) >= reprobeIdle
	w.liveMu.Unlock()
	if !idle || extracting(speedWindow*time.Second) {
		return false
	}
	w.capacity.gpuRehearsedAt = now
	speed, budget, err := w.GPU.rehearsePipelineSample(ctx, w.Log)
	if err != nil || budget <= 0 {
		return false
	}
	w.liveMu.Lock()
	disturbed := len(w.live) > 0 || w.endedAt.After(now) || extracting(time.Since(now))
	w.liveMu.Unlock()
	if disturbed {
		if w.Log != nil {
			w.Log.Info("GPU pipeline rehearsal ignored", "speed", speed, "reason", "a job ran beside it")
		}
		return false
	}
	return w.GPU.commitRehearsal(speed, budget, w.Log)
}

func (w *Worker) reprobe(ctx context.Context, now time.Time, extracting func(window time.Duration) bool) {
	gpuChanged := w.rehearseGPUIdle(ctx, now, extracting)
	interval := w.reprobeInterval()
	if !w.capacity.probes || now.Sub(w.capacity.probedAt) < interval {
		if gpuChanged {
			w.publishCapacityWith(ctx, now, false)
		}
		return
	}
	early := w.capacity.probeConfirmed && interval < orDefault(w.ReprobeEvery, reprobeEvery)
	w.liveMu.Lock()
	idle := len(w.live) == 0 && now.Sub(w.endedAt) >= reprobeIdle
	w.liveMu.Unlock()
	if !idle || extracting(speedWindow*time.Second) {
		if gpuChanged {
			w.publishCapacityWith(ctx, now, false)
		}
		return
	}
	w.capacity.probedAt = now
	score, how, err := w.kernel().Probe(ctx)
	if err == nil && !validProbeScore(score) {
		err = fmt.Errorf("invalid CPU probe score: %v", score)
	}
	if err != nil {
		w.capacity.probeConfirmed = true
		clearedRehearsal := w.recordFailedRehearsalConfirm()
		w.Log.Warn("transcode capacity probe failed", "error", err, "kept", w.capacity.probed)
		if clearedRehearsal {
			w.publishCapacityWith(ctx, now, false)
		}
		return
	}
	// A job claimed while the probe ran took CPU beside it, so its reading is slow and would be kept as the lowest.
	w.liveMu.Lock()
	disturbed := len(w.live) > 0 || w.endedAt.After(now) || extracting(time.Since(now))
	w.liveMu.Unlock()
	if disturbed {
		w.Log.Info("transcode capacity probe ignored", "probe", score, "kept", w.capacity.probed, "reason", "a job ran beside it")
		return
	}
	rehearsalChanged := w.confirmRehearsal(ctx, now, extracting) || gpuChanged
	first := w.capacity.probed <= 0 // Every probe before failed, so the start is still counted at the reference speed.
	kept, keptHow := w.capacity.probed, w.capacity.probeHow
	evidence := w.capacity.estimator.settled
	var candidate probeReading
	if first {
		w.capacity.probeWindow = []probeReading{{score: score, how: how}}
		candidate = w.capacity.probeWindow[0]
		w.capacity.probeConfirmed = speedAt(score, how) >= 1
	} else if early && effectiveScore(score, how) > effectiveScore(kept, keptHow) {
		candidate = probeReading{score: kept, how: keptHow}
	} else {
		candidate = w.capacity.recordProbeReading(score, how)
		if !w.capacity.probeConfirmed && len(w.capacity.probeWindow) >= probeWindowSize {
			w.capacity.probeConfirmed = true
		}
	}
	faster := effectiveScore(candidate.score, candidate.how) < effectiveScore(kept, keptHow)
	if first || (!evidence && !early) || faster {
		kept, keptHow = candidate.score, candidate.how
	}
	w.Log.Info("transcode capacity probed", "probe", score, "how", how, "kept", kept, "speed", speedAt(kept, keptHow))
	probeChanged := effectiveScore(kept, keptHow) != effectiveScore(w.capacity.probed, w.capacity.probeHow)
	if probeChanged {
		w.capacity.mu.Lock()
		w.capacity.probed, w.capacity.probeErr, w.capacity.probeHow, w.capacity.speed = kept, nil, keptHow, speedAt(kept, keptHow)
		w.capacity.mu.Unlock()
		start, _ := w.start()
		least := w.least()
		w.capacity.estimator.Restart(start, least, first)
		for _, class := range w.capacity.estimators {
			class.Restart(start, least, first)
		}
	}
	if probeChanged || rehearsalChanged {
		w.publishCapacityWith(ctx, now, probeChanged)
	}
}

// noteVoid says in the log why capacity samples are being ignored, without a line a sample: one line when the reason
// changes, one every voidSummaryEvery while it lasts with how many samples went unspoken since the last line, and a
// closing line when samples count again. Lines are at least voidLogEvery apart, so a reason that flaps sample to
// sample stays bounded; samples a flapping reason loses that way are not counted anywhere (shortcut: only the current
// reason's samples are tallied, which is exact while a reason lasts).
func (w *Worker) noteVoid(void string, now time.Time) {
	type ignored struct {
		reason string
		count  int
	}
	w.capacity.mu.Lock()
	prevReason, prevCount, lastLog := w.capacity.voidReason, w.capacity.voidCount, w.capacity.voidAt
	var spoke []ignored
	speak := func(reason string, count int) {
		spoke = append(spoke, ignored{reason, count})
		w.capacity.voidAt = now
	}
	switch {
	case void == "":
		if prevReason != "" && prevCount > 0 && now.Sub(lastLog) >= voidLogEvery {
			speak(prevReason, prevCount)
		}
		w.capacity.voidReason, w.capacity.voidCount = "", 0
	case void != prevReason:
		if prevReason != "" && prevCount > 0 && now.Sub(lastLog) >= voidLogEvery {
			speak(prevReason, prevCount)
		}
		w.capacity.voidReason, w.capacity.voidCount = void, 0
		if now.Sub(lastLog) >= voidLogEvery {
			speak(void, 1)
		} else {
			w.capacity.voidCount = 1
		}
	default:
		w.capacity.voidCount++
		if now.Sub(lastLog) >= voidSummaryEvery {
			speak(void, w.capacity.voidCount)
			w.capacity.voidCount = 0
		}
	}
	w.capacity.mu.Unlock()
	if w.Log == nil {
		return
	}
	for _, line := range spoke {
		w.Log.Info("transcode capacity samples ignored", "reason", line.reason, "samples", line.count)
	}
}

// confirm raises the cores an unproven start is held to (unconfirmedKey) as far as its jobs' CPU supports, over
// samplesToRise samples in a row: the CPUs that start counted, times the price of the film they made, over the CPU that
// took. It lets the hold go once they support nearly all of the start, or have moved or confirmed the figure itself.
func (w *Worker) confirm(s learnSample) {
	if w.capacity.hold == 0 {
		return
	}
	var jobs []learnJob
	var cpu, film, work float64
	for _, job := range s.Jobs {
		if !job.Copy && !job.Audio && !job.GPUPure {
			jobs = append(jobs, job)
			cpu, film, work = cpu+job.CPU, film+job.Film, work+job.Price*job.Film
		}
	}
	if !s.Unreadable && !s.Extraction && voidOf(jobs, s.JobEnded) == "" && cpu > 0 && film >= pausedLeast {
		cpus := s.Allotment // A declared request, where one is (sample).
		if declared, _ := declaredCPU(w.kernel().Allotment()); declared <= 0 {
			cpus, _ = startFigure(cpus, 0, w.kernel().Bound() != boundNone) // Half the processors where nothing bounds it.
		}
		if support := cpus * work / cpu; support > w.capacity.hold {
			w.capacity.support.add(support)
		} else {
			w.capacity.support.reset()
		}
	}
	if w.capacity.support.n >= samplesToRise {
		w.capacity.hold = w.capacity.support.least
		w.capacity.support.reset()
	}
	if e := w.capacity.estimator; e.tested() || w.capacity.hold >= (1-deadBand)*e.Figure() {
		w.capacity.hold = 0
	}
}

func (w *Worker) extracting(window time.Duration) bool {
	if w.Extracting != nil {
		return w.Extracting(window)
	}
	return mediatool.Extracting(window)
}

// sample is what the worker's running jobs show now, if any run.
func (w *Worker) sample(now time.Time) (learnSample, bool) {
	var jobs []learnJob
	var pids, jobPIDs []int
	var films []float64
	var ids []int64
	w.liveMu.Lock()
	for id, job := range w.live {
		speed, age, paused, pid := job.progress.forLearning(now)
		jobs = append(jobs, learnJob{Price: job.cost, Speed: speed, Age: age, Paused: paused, Copy: job.copied, Audio: job.audio, GPUPure: job.gpuPure, Fallback: job.fallback, Provisional: job.provisional, Class: job.class})
		jobPIDs = append(jobPIDs, pid)
		films = append(films, job.progress.filmSeconds())
		ids = append(ids, id)
		if pid != 0 {
			pids = append(pids, pid)
		}
	}
	ended := !w.endedAt.IsZero() && now.Sub(w.endedAt) < speedWindow*time.Second
	w.liveMu.Unlock()
	if len(jobs) == 0 {
		return learnSample{}, false
	}
	kernel := w.kernel()
	// A declared worker may use no more than its request, even on a larger node: price its jobs
	// against that share, not the host's allotment.
	allotment := kernel.Allotment()
	if declared, _ := declaredCPU(allotment); declared > 0 {
		allotment = declared
	}
	sample := learnSample{At: now, Allotment: allotment, Quota: kernel.Bound() == boundQuota, Jobs: jobs, JobEnded: ended,
		Extraction: w.extracting(speedWindow * time.Second), Unreadable: w.capacity.unreadable}
	if !sample.Unreadable {
		var err error
		sample.Demand, err = kernel.Demand(pids)
		sample.Unreadable = err != nil
		for i, pid := range jobPIDs {
			if pid != 0 {
				jobs[i].Busiest, _ = kernel.Busiest(pid) // None read is 0, which never shows a starved job.
			}
		}
	}
	w.usedSince(kernel, ids, jobPIDs, films, jobs)
	return sample, true
}

// usedSince fills each job's CPU and film since the sampler first saw its ffmpeg process, and forgets jobs that ended. A
// new process (a seek, the next chunk) starts the count again, as does one whose CPU cannot be read.
func (w *Worker) usedSince(kernel Kernel, ids []int64, pids []int, films []float64, jobs []learnJob) {
	seen := make(map[int64]usage, len(ids))
	for i, id := range ids {
		cpu, ok := kernel.CPU(pids[i])
		if pids[i] == 0 || !ok {
			continue
		}
		now := usage{pids[i], cpu, films[i]}
		first, known := w.capacity.since[id]
		if !known || first.pid != now.pid {
			first = now
		}
		seen[id] = first
		// A reused process ID or a film clock that restarted shows less than the first look: count nothing yet.
		cpu, film := now.cpu-first.cpu, now.film-first.film
		if cpu <= 0 || film <= 0 {
			cpu, film = 0, 0
		}
		jobs[i].CPU, jobs[i].Film = cpu, film
	}
	w.capacity.since = seen
}

// publishCapacity writes the figure the estimator holds to the worker's row, if it has moved and the last write was not
// within writeEvery. It is an UPDATE of the row of this worker's session and never an insert: a worker the reaper forgot
// stays forgotten, and registers again with the figure it holds (DOMAINS 25). The figure counts for the metrics, the log and
// the claim only once the row has it, so that all three say what the other replicas count.
func (w *Worker) publishCapacity(ctx context.Context, now time.Time) {
	w.publishCapacityWith(ctx, now, false)
}

func (w *Worker) publishCapacityWith(ctx context.Context, now time.Time, updateStart bool) {
	figure := w.capacity.estimator.Figure()
	start := w.capacity.estimator.start
	source := w.capacity.estimator.Source()
	classes := w.classFigures()
	w.capacity.mu.Lock()
	if updateStart {
		w.capacity.pendingStart = true
	}
	updateStart = w.capacity.pendingStart
	held, wroteAt := w.capacity.held, w.capacity.wroteAt
	// A restriction that ends is a key that goes.
	classMoved := !maps.Equal(w.capacity.heldClasses, classes)
	w.capacity.mu.Unlock()
	if (!updateStart && figure == held && !classMoved) || now.Sub(wroteAt) < orDefault(w.CapacityWriteEvery, writeEvery) {
		return
	}
	jobCtx, ok := w.jobContext()
	if !ok {
		return
	}
	raw, err := json.Marshal(classes)
	if err != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(jobCtx, w.lease())
	defer cancel()
	// Keep the previous higher start_cores after real jobs moved/learned the
	// figure, or when a settled unmoved figure exceeds a lower reprobe start;
	// an untested worker's slower idle reprobe must lower start_cores with
	// cores so admits() awards no dead-band bump.
	keepStart := source == sourceLearned || figure > start
	// A string, not []byte: pgx's simple protocol sends []byte as bytea hex, which is not jsonb.
	tag, err := w.Pool.Exec(writeCtx, `UPDATE transcode_nodes SET cores = $3, slots = $4, start_cores = CASE WHEN $6 THEN CASE WHEN $8 THEN GREATEST(start_cores, $5) ELSE $5 END ELSE start_cores END, class_cores = $7 WHERE id = $1 AND session = $2`,
		w.ID, sessionOf(jobCtx), figure, int(math.Ceil(figure)), start, updateStart, string(raw), keepStart)
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	w.capacity.mu.Lock()
	if updateStart && start == w.capacity.estimator.start {
		w.capacity.pendingStart = false
	}
	before := w.capacity.logged
	w.capacity.held, w.capacity.source, w.capacity.wroteAt = figure, source, now
	type classMove struct {
		class         string
		before, after float64
	}
	var movedClasses []classMove
	w.capacity.heldClasses = classes
	for _, class := range playback.CapacityClasses() {
		value, logged := classes[class], w.capacity.loggedClasses[class]
		if logged > 0 && math.Abs(value-logged) > logged/5 {
			w.capacity.loggedClasses[class] = value
			movedClasses = append(movedClasses, classMove{class: class, before: logged, after: value})
		}
	}
	moved := math.Abs(figure-before) > before/5
	if moved {
		w.capacity.logged = figure
	}
	w.capacity.mu.Unlock()
	if moved {
		attrs := []any{"before", before, "after", figure, "source", source}
		if evidence := w.capacity.estimator.Evidence(); evidence != "" {
			attrs = append(attrs, "evidence", evidence)
		}
		w.Log.Info("transcode capacity moved", attrs...)
	}
	for _, move := range movedClasses {
		w.Log.Info("transcode capacity class moved", "class", move.class, "before", move.before, "after", move.after, "source", source)
	}
}

// classFigures is every class estimator's current figure, and beside them what still restricts admission (the cores an
// unproven start is held to, and a rehearsal that could not keep a 4K tone map until a real one has said otherwise)
// and any verified GPU encode, VPP, and rate-control capability flags.
func (w *Worker) classFigures() map[string]float64 {
	gpuFlags := w.gpuCapabilityFlags()
	figures := make(map[string]float64, len(w.capacity.estimators)+2+len(gpuFlags))
	for class, estimator := range w.capacity.estimators {
		figures[class] = estimator.Figure()
	}
	if hold := w.capacity.hold; hold > 0 && w.capacity.estimator.Figure() > hold {
		figures[unconfirmedKey] = hold
	}
	if film := w.capacity.rehearsed * rehearsalToFilm; film > 0 && film < 1 && !w.capacity.estimators[rehearsedClass].tested() {
		figures[rehearsalKey] = film
		if !w.capacity.rehearsalConfirmed {
			figures[rehearsalUnconfirmedKey] = 1
		}
	}
	for k, v := range gpuFlags {
		figures[k] = v
	}
	return figures
}

// observeClass teaches the class's estimator when all of the sample's non-copy jobs
// are of one class. Mixed-class samples teach no class, only the overall figure.
func (w *Worker) observeClass(s learnSample) {
	class := ""
	for _, job := range s.Jobs {
		if job.Copy || job.Audio || job.GPUPure {
			continue
		}
		if job.Class == "" || (class != "" && job.Class != class) {
			return
		}
		class = job.Class
	}
	if class == "" {
		return
	}
	if estimator := w.capacity.estimators[class]; estimator != nil {
		estimator.Observe(s)
	}
}
