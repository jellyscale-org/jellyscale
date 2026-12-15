package transcode

import (
	"context"
	"math"
	"sync"
	"time"

	"jellyscale/internal/mediatool"
)

// What a worker has learned of its own capacity (D-064). The estimator (capacity_learn.go) is the arithmetic; this
// is the worker's side of it: a sample at each heartbeat while a job runs, the figure written to the worker's row when it
// moves, and what the operator reads of it.

// reasonOwnExtraction is the slow-job reason of a re-encode under real time beside its worker's own extraction (D-070).
const reasonOwnExtraction = "own_extraction"

// writeEvery is the least time between two writes of a moved figure to the worker's row.
const writeEvery = 15 * time.Second

// voidLogEvery is the least time between two lines saying why capacity samples are ignored, and voidSummaryEvery how
// long one reason may go unspoken again once its samples have been counted into a line.
const voidLogEvery = time.Minute
const voidSummaryEvery = 5 * time.Minute

// capacityLearning is the worker's capacity. estimator is the sampler's alone; the rest is read by the row, /metrics and the
// log, and is what the worker holds: the figure its row has, which is what admission counts.
type capacityLearning struct {
	estimator  *capacityEstimator
	unreadable bool
	// speed is reference cores per CPU, from the lowest probe score seen (probed, CPU-seconds per film-second); 0 until a
	// probe has run, and while none could, which probeErr says. probes says the worker probes at all, and probedAt when
	// it last did. speed is under mu once the worker runs; the rest is the sampler's.
	speed, probed float64
	probeErr      error
	probeHow      string // How the probe that gave probed ran (probeCPU).
	probes        bool
	probedAt      time.Time

	mu      sync.Mutex
	held    float64
	source  string
	wroteAt time.Time
	logged  float64
	// voidReason is the last void reason sampled, voidCount the samples of it taken since the log last spoke of
	// ignored samples, and voidAt when it last did.
	voidReason string
	voidCount  int
	voidAt     time.Time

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
	// A worker that transcodes and counts its CPUs probes them once, before its row is written, so that admission never
	// counts it at the reference speed it may not have.
	if _, source := w.start(); (source == sourceAssumed || source == sourceDeclared) && w.Segments != nil {
		w.capacity.probes, w.capacity.probedAt = true, time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		w.capacity.probed, w.capacity.probeHow, w.capacity.probeErr = w.kernel().Probe(ctx)
		cancel()
		if w.capacity.probeErr != nil {
			w.capacity.probed = 0
		}
		if w.capacity.probeErr == nil {
			w.capacity.speed = speedOf(w.capacity.probed)
		}
	}
	start, source := w.start()
	w.capacity.estimator = newCapacityEstimator(start, source, w.lease(), time.Now())
	if source == sourceDeclared {
		declared, _ := declaredCPU(w.kernel().Allotment())
		w.capacity.estimator.Declare(declared)
	} else {
		w.capacity.estimator.AllowUpTo(w.most())
	}
	w.capacity.estimator.AllowDownTo(w.least())
	w.capacity.estimator.SetFirstGap(w.RiseGap)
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
	}
}

// heldCapacity is the figure the worker's row holds and where it comes from.
func (w *Worker) heldCapacity() (float64, string) {
	w.setID()
	w.capacity.mu.Lock()
	defer w.capacity.mu.Unlock()
	return w.capacity.held, w.capacity.source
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
			w.reprobe(ctx, now, mediatool.Extracting)
			w.sampleCapacity(ctx, now)
		case <-ctx.Done():
			return
		}
	}
}

func (w *Worker) sampleCapacity(ctx context.Context, now time.Time) {
	estimator := w.capacity.estimator
	before := estimator.Figure()
	if sample, ok := w.sample(now); ok {
		w.noteVoid(estimator.Observe(sample), now)
	}
	estimator.Tick(now)
	if refuted, failed := estimator.TakeFailedRise(); failed {
		attrs := []any{"before", before, "after", estimator.Figure(), "refuted", refuted}
		if refuted >= 2 {
			attrs = append(attrs, "note", "the timed rise keeps failing; set worker.cores to what the worker holds to end the retries")
		}
		w.Log.Warn("transcode capacity timed rise failed", attrs...)
	}
	w.publishCapacity(ctx, now)
}

// Load beside a probe only makes it read slow, so the worker probes again while it is idle and keeps the lowest score:
// at most once an hour, and only when it runs no job and has run none for a minute, so it takes no job's CPU.
const (
	reprobeEvery = time.Hour
	reprobeIdle  = time.Minute
)

// reprobe probes the worker's CPUs again if it is due and the worker is idle, and moves its start to what the reading
// shows: a start no job has confirmed or settled follows the newest reading, slower or faster; jobs' evidence then
// keeps the fastest reading, so a busy neighbour cannot undo what they showed. extracting says whether the process
// ran an extraction within a window (mediatool.Extracting).
func (w *Worker) reprobe(ctx context.Context, now time.Time, extracting func(window time.Duration) bool) {
	if !w.capacity.probes || now.Sub(w.capacity.probedAt) < reprobeEvery {
		return
	}
	w.liveMu.Lock()
	idle := len(w.live) == 0 && now.Sub(w.endedAt) >= reprobeIdle
	w.liveMu.Unlock()
	if !idle || extracting(speedWindow*time.Second) {
		return
	}
	w.capacity.probedAt = now
	score, how, err := w.kernel().Probe(ctx)
	if err != nil {
		w.Log.Warn("transcode capacity probe failed", "error", err, "kept", w.capacity.probed)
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
	first := w.capacity.probed <= 0 // Every probe before failed, so the start is still counted at the reference speed.
	kept := w.capacity.probed
	evidence := w.capacity.estimator.moved || w.capacity.estimator.settled
	if first || !evidence || score < kept {
		kept = score
	}
	w.Log.Info("transcode capacity probed", "probe", score, "how", how, "kept", kept, "speed", speedOf(kept))
	if kept == w.capacity.probed {
		return
	}
	w.capacity.mu.Lock()
	w.capacity.probed, w.capacity.probeErr, w.capacity.probeHow, w.capacity.speed = kept, nil, how, speedOf(kept)
	w.capacity.mu.Unlock()
	start, _ := w.start()
	w.capacity.estimator.Restart(start, w.least(), first)
	w.publishCapacity(ctx, now)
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

// sample is what the worker's running jobs show now, if any run.
func (w *Worker) sample(now time.Time) (learnSample, bool) {
	var jobs []learnJob
	var pids, jobPIDs []int
	var films []float64
	var ids []int64
	w.liveMu.Lock()
	for id, job := range w.live {
		speed, age, paused, pid := job.progress.forLearning(now)
		jobs = append(jobs, learnJob{Price: job.cost, Speed: speed, Age: age, Paused: paused, Copy: job.copied, Fallback: job.fallback, Provisional: job.provisional})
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
		Extraction: mediatool.Extracting(speedWindow * time.Second), Unreadable: w.capacity.unreadable}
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
	figure := w.capacity.estimator.Figure()
	w.capacity.mu.Lock()
	held, wroteAt := w.capacity.held, w.capacity.wroteAt
	w.capacity.mu.Unlock()
	if figure == held || now.Sub(wroteAt) < orDefault(w.CapacityWriteEvery, writeEvery) {
		return
	}
	jobCtx, ok := w.jobContext()
	if !ok {
		return
	}
	writeCtx, cancel := context.WithTimeout(jobCtx, w.lease())
	defer cancel()
	tag, err := w.Pool.Exec(writeCtx, `UPDATE transcode_nodes SET cores = $3, slots = $4 WHERE id = $1 AND session = $2`,
		w.ID, sessionOf(jobCtx), figure, int(math.Ceil(figure)))
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	source := w.capacity.estimator.Source()
	w.capacity.mu.Lock()
	before := w.capacity.logged
	w.capacity.held, w.capacity.source, w.capacity.wroteAt = figure, source, now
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
}
