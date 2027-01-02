package transcode

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	playback "jellyscale/internal/spec"
)

// Counters and histograms of events are package-level but not registered
// anywhere: Collectors hands them to whoever serves /metrics. What belongs to
// one Worker (its running jobs and slots) is read from it at scrape time, so
// no exit path of a job has to remember to clear anything.
var (
	jobsStarted = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_transcode_jobs_started_total", Help: "Transcode jobs a worker began."})
	jobsHardware = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_transcode_jobs_hardware_total",
		Help: "Transcode job runs started, by kind (reencode, copy, audio), decode (vaapi or cpu), and encode (vaapi, cpu, or copy). A job that falls back from GPU decode to CPU counts once under each decode mode.",
	}, []string{"kind", "decode", "encode"})
	jobsEnded = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_transcode_jobs_ended_total",
		Help: "Transcode jobs that ended, by result (done, failed, interrupted or helper_left_behind) and published cause."}, []string{"result", "cause"})
	reaped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_transcode_reaped_total",
		Help: "Workers forgotten and jobs cut short because a worker's liveness lock was gone."}, []string{"what"})
	extractions = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "jellyscale_extraction_jobs_running", Help: "Subtitle extractions and chapter-picture jobs running."}, []string{"kind"})

	segmentWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "jellyscale_segment_wait_seconds",
		Help:    "How long a segment request took. source: store (already there), waited (on a job that was queued or running), started (a job it started), none (ended before it looked). outcome: ok, timeout, failed, refused, canceled (the client left or asked for another segment), error.",
		Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 90}}, []string{"source", "kind", "outcome"})
	segmentStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_segment_stalls_total", Help: "Segment requests that took longer than 5 seconds, whatever their outcome."}, []string{"kind"})
	segmentRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_segment_requests_refused_total",
		Help: "Segment requests refused on stream, by bounded reason: stopped (a playlist or segment of an ended session), no_worker, other_version (workers run, none of the job's output version), busy (a segment that needed a job), unavailable (wait expired or store/database unavailable), playback_ended, stream_moved, not_offered, too_busy (link lookup bound reached), failed, or other.",
	}, []string{"reason"})
	copyFallbacks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_copy_fallbacks_total",
		Help: "Streams sent with their picture as it is that went on as an encode of the same codec, their film's keyframe index having proved wrong; one per stream."})
	conversionStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_conversion_stalls_total",
		Help: "Re-encodes that made no segment for the stall limit while their worker lived. counted=true: the stall is the film's own, and three at one place refuse it. counted=false: it is the worker's, and the viewer who waited gets one fresh job, unless a job of the spec stood still at the same place before."}, []string{"counted"})
	checkOpens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_transcode_check_opens_total",
		Help: "Made-store Stat checks made by a chunk check to see whether a segment is already stored, by location and result (ok, not_found, failed)."}, []string{"location", "result"})
	fallBehindEnds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_playback_fall_behind_total",
		Help: "Converted playbacks ended because the film fell behind real time, by the kind of app and cause (machine, store or film)."}, []string{"app", "cause"})
	preparedOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_prepared_outcomes_total",
		Help: "Prepared rendition outcomes on this worker: queued, ready, failed, preempted, evicted or regenerated (once per job, completion, eviction or regeneration), and budget_full or no_idle_worker (once per prepare pass that waits)."}, []string{"outcome"})
	textDerivations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_text_derivations_total",
		Help: "Text derivations of a picture subtitle track that ended, by path (ranged: the film's cue points led to the track, fallback: ffmpeg copied it out, none: the run ended before the film was read) and result (stored, refused for the film's own sake, canceled or failed)."}, []string{"path", "result"})
	textDerivationFilmBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_text_derivation_film_bytes_total",
		Help: "Bytes of films read to derive text from a picture subtitle track, by path (ranged or fallback)."}, []string{"path"})
	earlyStarts = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "jellyscale_conversion_early_starts_total",
		Help: "Viewers' conversion jobs queued before their ask for the piece, because the film made ended soon and no helper makes what follows: a sound track's, or one no worker had room for."})
	subtitleDelivery = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_subtitle_delivery_total",
		Help: "Subtitle delivery lookups by kind (webvtt, derived, or bitmap) and readiness (prepared: deliverable asset served immediately without extraction wait; warming: promoted an active proactive job or began rendering a bitmap manifest from already-indexed cues or a stored image track; cold: started a fresh full-source extraction, excluding refused tracks and repeated 503 polls)."}, []string{"kind", "readiness"})
	subtitleWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "jellyscale_subtitle_wait_seconds",
		Help:    "Viewer wait time for subtitle delivery requests on stream, by kind (webvtt, derived, or bitmap) and outcome (served, pending, or failed).",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60}}, []string{"kind", "outcome"})
	proactiveSubtitleJobs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_proactive_subtitle_jobs_total",
		Help: "Proactive background preparation jobs ended on this worker, by kind (text, beside, images, chapters, or pictures) and result (completed, failed, or yielded). Pre-initialized to 0 for all fifteen combinations on worker startup."}, []string{"kind", "result"})
)

// resultHelperLeft is the result of a helper stopped because no viewer is left for it.
const resultHelperLeft = "helper_left_behind"

// stallAfter is how long a segment request may take before it counts as a
// stall; jellyfin-web gives up on a request at 10 seconds.
var stallAfter = 5 * time.Second

type hardwareKey struct{ kind, decode, encode string }

var (
	segmentRefusalReasons = []string{
		"stopped",
		"no_worker",
		"other_version",
		"busy",
		"unavailable",
		"playback_ended",
		"stream_moved",
		"not_offered",
		"too_busy",
		"failed",
		"other",
	}
	jobHardwareSeries = []hardwareKey{
		{"reencode", "cpu", "cpu"},
		{"reencode", "vaapi", "cpu"},
		{"reencode", "cpu", "vaapi"},
		{"reencode", "vaapi", "vaapi"},
		{"copy", "cpu", "copy"},
		{"audio", "cpu", "cpu"},
		{"audio", "cpu", "copy"},
	}
)

// Collectors are the shared event metrics registered on every role.
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{jobsStarted, jobsEnded, reaped, extractions, segmentWait, segmentStalls, copyFallbacks, conversionStalls, checkOpens, fallBehindEnds, preparedOutcomes, textDerivations, textDerivationFilmBytes, earlyStarts, subtitleDelivery}
}

// CountSubtitleDelivery records a subtitle delivery readiness outcome:
// "prepared", "warming", or "cold".
func CountSubtitleDelivery(kind, readiness string) {
	subtitleDelivery.WithLabelValues(kind, readiness).Inc()
}

// ObserveSubtitleWait records viewer wait duration for a subtitle delivery
// request by kind ("webvtt", "derived", or "bitmap") and outcome ("served",
// "pending", or "failed").
func ObserveSubtitleWait(kind, outcome string, d time.Duration) {
	subtitleWait.WithLabelValues(kind, outcome).Observe(d.Seconds())
}

// StreamCollectors are the metrics served only on the stream role. It
// pre-initializes all bounded segment refusal reasons at 0 so Prometheus
// increase()/rate() sees 0 -> 1 on the first refusal after a rollout.
func StreamCollectors() []prometheus.Collector {
	for _, reason := range segmentRefusalReasons {
		segmentRefused.WithLabelValues(reason)
	}
	return []prometheus.Collector{segmentRefused, subtitleWait}
}

// WorkerCollectors are the metrics served only on the worker role. It
// pre-initializes all bounded hardware job and proactive subtitle series at 0
// so Prometheus increase()/rate() sees 0 -> 1 on the first run after a rollout.
func WorkerCollectors() []prometheus.Collector {
	for _, series := range jobHardwareSeries {
		jobsHardware.WithLabelValues(series.kind, series.decode, series.encode)
	}
	for _, kind := range []string{"text", "beside", "images", "chapters", "pictures"} {
		for _, result := range []string{"completed", "failed", "yielded"} {
			proactiveSubtitleJobs.WithLabelValues(kind, result)
		}
	}
	return []prometheus.Collector{jobsHardware, proactiveSubtitleJobs}
}

type segmentRefusalKey struct{}

// SegmentRefusal tracks the single bounded refusal reason for one HTTP
// getPlaybackSegment request so internal retries and outer wrappers never
// double-count or count requests that eventually succeed or cancel.
type SegmentRefusal struct {
	mu     sync.Mutex
	reason string
}

// TrackSegmentRefusal attaches a SegmentRefusal tracker to ctx.
func TrackSegmentRefusal(ctx context.Context) (context.Context, *SegmentRefusal) {
	refusal := &SegmentRefusal{}
	return context.WithValue(ctx, segmentRefusalKey{}, refusal), refusal
}

// WithoutSegmentRefusal detaches any SegmentRefusal tracker from ctx so
// background work (such as keep-ahead) cannot overwrite the foreground request.
func WithoutSegmentRefusal(ctx context.Context) context.Context {
	if segmentRefusalOf(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, segmentRefusalKey{}, (*SegmentRefusal)(nil))
}

func segmentRefusalOf(ctx context.Context) *SegmentRefusal {
	if ctx == nil {
		return nil
	}
	refusal, _ := ctx.Value(segmentRefusalKey{}).(*SegmentRefusal)
	return refusal
}

func normalizeSegmentRefusal(reason string) string {
	if !slices.Contains(segmentRefusalReasons, reason) {
		return "other"
	}
	return reason
}

func (r *SegmentRefusal) set(reason string) {
	reason = normalizeSegmentRefusal(reason)
	r.mu.Lock()
	r.reason = reason
	r.mu.Unlock()
}

func (r *SegmentRefusal) setIfEmpty(reason string) {
	reason = normalizeSegmentRefusal(reason)
	r.mu.Lock()
	if r.reason == "" {
		r.reason = reason
	}
	r.mu.Unlock()
}

func (r *SegmentRefusal) reset() {
	r.mu.Lock()
	r.reason = ""
	r.mu.Unlock()
}

// Commit increments jellyscale_segment_requests_refused_total once using the
// tracked reason, or fallback when nothing more specific was recorded.
func (r *SegmentRefusal) Commit(fallback string) {
	if r == nil {
		CountSegmentRefusal(fallback)
		return
	}
	r.mu.Lock()
	reason := r.reason
	r.reason = ""
	r.mu.Unlock()
	if reason == "" {
		reason = fallback
	}
	CountSegmentRefusal(reason)
}

// ResetSegmentRefusal clears any tracked refusal reason before an internal retry.
func ResetSegmentRefusal(ctx context.Context) {
	if r := segmentRefusalOf(ctx); r != nil {
		r.reset()
	}
}

// RecordSegmentRefusal records a fallback refusal reason on ctx when tracked,
// or increments the counter immediately when ctx has no tracker.
func RecordSegmentRefusal(ctx context.Context, reason string) {
	if r := segmentRefusalOf(ctx); r != nil {
		r.setIfEmpty(reason)
		return
	}
	CountSegmentRefusal(reason)
}

// CountSegmentRefusal counts a segment request refused with reason. Any reason
// outside the bounded vocabulary is counted as "other".
func CountSegmentRefusal(reason string) {
	segmentRefused.WithLabelValues(normalizeSegmentRefusal(reason)).Inc()
}

func decodeLabel(decode gpuDecode) string {
	if decode.on() {
		return "vaapi"
	}
	return "cpu"
}

func encodeLabel(copied, vaapi bool) string {
	switch {
	case copied:
		return "copy"
	case vaapi:
		return "vaapi"
	default:
		return "cpu"
	}
}

func jobCopied(spec playback.Spec) bool {
	return spec.Copy || (spec.AudioOnly && spec.AudioCopy != "")
}

func jobVAAPIEncoded(spec playback.Spec) bool {
	return !spec.Copy && !spec.AudioOnly && spec.Recode == "" && spec.Encoder == playback.EncoderH264VAAPI
}

// isPureVAAPI reports whether spec running with decode uses hardware decode,
// VPP filtering, and hardware encode without CPU decode, software tone-map,
// CPU scaling, or burned subtitles. Pure GPU jobs use negligible CPU and are
// skipped by CPU capacity learning like Copy/Audio jobs.
func isPureVAAPI(spec playback.Spec, decode gpuDecode) bool {
	if !jobVAAPIEncoded(spec) || !decode.on() || spec.Subtitle != nil {
		return false
	}
	if spec.ToneMap != "" {
		return spec.GPUToneMap && spec.GPUVPPScale
	}
	return spec.GPUVPPScale
}

func jobMetricKindFromClaimed(job claimed) string {
	if job.Kind == jobKindAudio || job.Spec.AudioOnly {
		return "audio"
	}
	return kindOf(job.Spec.Copy)
}

func countJobHardwareRun(kind string, decode gpuDecode, copied, vaapiEnc bool) {
	dec := decodeLabel(decode)
	enc := encodeLabel(copied, vaapiEnc)
	jobsHardware.WithLabelValues(kind, dec, enc).Inc()
}

// CountFallback counts a stream that went on as an encode of the same codec (jellyscale_copy_fallbacks_total).
func CountFallback() { copyFallbacks.Inc() }

// CountFallBehind counts a playback ended because its conversion fell behind
// real time. app is a kind from People's closed list.
func CountFallBehind(app, cause string) { fallBehindEnds.WithLabelValues(app, cause).Inc() }

func countReaped(workers []string, jobs []int64) {
	reaped.WithLabelValues("workers").Add(float64(len(workers)))
	reaped.WithLabelValues("jobs").Add(float64(len(jobs)))
}

// refusedAsStopped is ErrStopped, recorded (or counted when untracked). Watch
// and ensure return it, one or the other once per request, and the api calls
// Watch before it reads a segment, so recording here and not in observeSegment
// keeps each refusal to one.
func refusedAsStopped(ctx context.Context) error {
	if r := segmentRefusalOf(ctx); r != nil {
		r.set("stopped")
	} else {
		segmentRefused.WithLabelValues("stopped").Inc()
	}
	return ErrStopped
}

func kindOf(copied bool) string {
	if copied {
		return "copy"
	}
	return "reencode"
}

func jobMetricKind(job liveJob) string {
	if job.audio {
		return "audio"
	}
	return kindOf(job.copied)
}

// observeSegment records one segment request. source is "" if the request
// ended before it looked at the store.
func observeSegment(ctx context.Context, began time.Time, copied bool, source string, err error) {
	elapsed := time.Since(began)
	kind := kindOf(copied)
	outcome := "ok"
	var failed FailedError
	recordRefusal := func(reason string) {
		if r := segmentRefusalOf(ctx); r != nil {
			r.set(reason)
		} else {
			segmentRefused.WithLabelValues(reason).Inc()
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrTimeout):
		outcome = "timeout"
	case errors.As(err, &failed):
		outcome = "failed"
	case errors.Is(err, ErrStopped):
		outcome = "refused" // Counted where it was refused: see refusedAsStopped.
	case errors.Is(err, ErrNoWorker):
		outcome = "refused"
		recordRefusal("no_worker")
	case errors.Is(err, ErrOtherVersion):
		outcome = "refused"
		recordRefusal("other_version")
	case errors.Is(err, ErrBusy):
		outcome = "refused"
		recordRefusal("busy")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrSuperseded):
		outcome = "canceled"
	default:
		outcome = "error"
	}
	if source == "" {
		source = "none"
	}
	segmentWait.WithLabelValues(source, kind, outcome).Observe(elapsed.Seconds())
	if elapsed > stallAfter {
		segmentStalls.WithLabelValues(kind).Inc()
	}
}

// liveJob is what a worker knows of a job it is running, for /metrics.
type liveJob struct {
	copied      bool
	audio       bool   // An independent audio-only job: bounded separately and never teaches video capacity.
	audioCopy   bool   // Audio-only job that copies the audio stream without re-encoding.
	decode      string // "vaapi" or "cpu".
	vaapiEnc    bool   // Hardware-encoded with h264_vaapi.
	gpuPure     bool   // Pure hardware decode + VPP + encode (skipped by CPU learning).
	gpuEncUnits int    // GPU encode session units held while running.
	gpuDecUnits int    // VDBOX decode-only units held while running beside GPU encode.
	prepare     bool   // A lowest-class prepare job: its speed is not an admission guard.
	fallback    bool   // An HEVC or AV1 fallback of a copy (Spec.Recode): its speed is never a sample of the capacity.
	provisional bool   // A price guessed for an unmeasured source: its speed is never a sample of the capacity.
	class       string // The kind of re-encode whose rating its speed teaches (playback.Spec.CapacityClass).
	cost        float64
	shared      bool // A helper admission charges only its share of its cost.
	// memory and scratch are what the job holds of the worker's budgets.
	memory, scratch int64
	progress        *progress
	cancel          context.CancelCauseFunc
}

// liveCost is the core price a job holds while it runs with decode.
func (w *Worker) liveCost(job claimed, decode gpuDecode) float64 {
	cost := job.Spec.Cost()
	// A job this worker will decode on the GPU holds the smaller price: the
	// learner and the busy gauge must read the same cost admission counted.
	if decode.on() {
		cost = job.Spec.GPUCost(decode.profile)
		if job.Start != 0 {
			cost = job.Spec.RestartGPUCost(decode.profile)
		}
	}
	if job.Prepare {
		if registeredCores, _ := w.registered(); registeredCores > 0 {
			cost = min(cost, registeredCores)
		}
	}
	return cost
}

// setLiveCost updates an already tracked job's core price, decode mode, and VDBOX flags.
func (w *Worker) setLiveCost(job claimed, decode gpuDecode) {
	cost := w.liveCost(job, decode)
	gpuPure := isPureVAAPI(job.Spec, decode)
	gpuDecUnits := 0
	if decode.on() && !jobVAAPIEncoded(job.Spec) {
		gpuDecUnits = job.Spec.GPUDecodeUnits()
	}
	w.liveMu.Lock()
	if live, ok := w.live[job.ID]; ok {
		live.cost = cost
		live.decode = decodeLabel(decode)
		live.gpuPure = gpuPure
		live.gpuDecUnits = gpuDecUnits
		w.live[job.ID] = live
	}
	w.liveMu.Unlock()
}

// track notes that the worker runs the job, from the moment it claims it
// until untrack, and returns where ffmpeg's progress goes.
func (w *Worker) track(job claimed) *progress {
	decode := gpuDecode{}
	if !job.Spec.Copy && job.Spec.Recode == "" && !job.Spec.AudioOnly {
		decode = gpuForJob(w.GPU, DecodeProfile(job.Spec.GPUDecode), job.Start)
	}
	cost := w.liveCost(job, decode)
	w.liveMu.Lock()
	if w.live == nil {
		w.live = map[int64]liveJob{}
	}
	p := &progress{now: time.Now, began: time.Now()}
	memory, scratch, _ := job.Spec.Price() // A job that cannot be priced was never admitted, and holds nothing here.
	vaapiEnc := jobVAAPIEncoded(job.Spec)
	gpuDecUnits := 0
	if decode.on() && !vaapiEnc {
		gpuDecUnits = job.Spec.GPUDecodeUnits()
	}
	w.live[job.ID] = liveJob{copied: job.Spec.Copy, audio: job.Spec.AudioOnly, audioCopy: job.Spec.AudioOnly && job.Spec.AudioCopy != "", decode: decodeLabel(decode), vaapiEnc: vaapiEnc, gpuPure: isPureVAAPI(job.Spec, decode), gpuEncUnits: job.Spec.GPUEncodeUnits(), gpuDecUnits: gpuDecUnits, prepare: job.Prepare, fallback: job.Spec.Recode != "", provisional: job.Spec.Provisional() || job.Spec.DerivedPrice() || job.Prepare || vaapiEnc, class: job.Spec.CapacityClass(), cost: cost, shared: job.Shared,
		memory: memory, scratch: scratch, progress: p}
	w.liveMu.Unlock()
	if !job.Prepare {
		w.yieldProactive(errProactiveYield)
	}
	return p
}

// holding is the cores, the copies, the audio jobs, the GPU encode and decode-only VDBOX session units, the memory, the scratch and the count of the jobs the worker runs now.
func (w *Worker) holding() (cores float64, copies, audio, gpuEnc, gpuDec int, memory, scratch int64, live int) {
	w.liveMu.Lock()
	defer w.liveMu.Unlock()
	for _, job := range w.live {
		cost := job.cost
		if job.shared {
			cost *= shareFraction
		}
		cores += cost
		memory += job.memory
		scratch += job.scratch
		gpuEnc += job.gpuEncUnits
		gpuDec += job.gpuDecUnits
		if job.copied {
			copies++
		}
		if job.audio {
			audio++
		}
	}
	return cores, copies, audio, gpuEnc, gpuDec, memory, scratch, len(w.live)
}

func (w *Worker) untrack(id int64) {
	w.liveMu.Lock()
	delete(w.live, id)
	w.endedAt = time.Now()
	w.checkLiveEmptyLocked()
	w.liveMu.Unlock()
}

var (
	jobsRunningDesc         = prometheus.NewDesc("jellyscale_transcode_jobs_running", "Transcode jobs this worker runs, paused ones included, by kind (reencode, copy, audio).", []string{"kind"}, nil)
	jobsRunningHardwareDesc = prometheus.NewDesc("jellyscale_transcode_jobs_running_by_hardware", "Transcode jobs this worker runs, paused ones included, by kind (reencode, copy, audio), decode (vaapi or cpu), and encode (vaapi, cpu, or copy).", []string{"kind", "decode", "encode"}, nil)
	speedDesc               = prometheus.NewDesc("jellyscale_transcode_job_speed_ratio", "Seconds of film a running job encodes per second of its own running time, over its last 10 seconds. Time paused at the lead limit does not count. Absent until the job has run for a second.", []string{"job", "kind"}, nil)
	pausedDesc              = prometheus.NewDesc("jellyscale_transcode_job_paused", "1 while a job's ffmpeg is paused at its lead limit.", []string{"job"}, nil)
	coresDesc               = prometheus.NewDesc("jellyscale_transcode_cores", "This worker's overall capacity, in the reference machine's cores the jobs' prices are in (the figure its row holds): what it learned from its jobs, starting from its pod's declared CPU request (half its processors without one) times its probed speed, or worker.cores, whichever is less. Admission fits a classed job against the smaller of its class rating and this overall figure.", nil, nil)
	classCoresDesc          = prometheus.NewDesc("jellyscale_transcode_class_cores", "This worker's capacity rating for each kind of job (transcode_nodes.class_cores), in reference cores, starting from its calibrated start and learned from its jobs; admission fits a job of that class against the smaller of this and jellyscale_transcode_cores.", []string{"class"}, nil)
	assumedDesc             = prometheus.NewDesc("jellyscale_transcode_capacity_assumed", "1 while this worker's capacity is an assumed start (its whole CPU quota or CPU set, or half its processors without one, each CPU at the speed its start-up probe found) and nothing has moved it, 0 when it is declared, held by worker.cores or learned.", nil, nil)
	sourceDesc              = prometheus.NewDesc("jellyscale_transcode_capacity_source", "1 for where this worker's capacity comes from, 0 for the others: declared (the pod's CPU request in millicores from the Downward API, capped at the CPUs the process may use and times the speed its start-up probe found), assumed (half its processors, or a CPU quota or set, times that speed), ceiling (worker.cores holds it below them, or Worker.Slots is set: those count as that many cores even above them) or learned (moved by what its jobs showed).", []string{"source"}, nil)
	quotaDesc               = prometheus.NewDesc("jellyscale_transcode_capacity_quota_cores", "The CPUs that bound this worker, which an assumed start counts whole times its probed speed: its CPU quota (cgroup v2 cpu.max) or its CPU set when that is smaller than the machine's CPUs, whichever is less; 0 when neither bounds it, and an assumed start is then half its processors times that speed. The start line's bound says which.", nil, nil)
	unreadableDesc          = prometheus.NewDesc("jellyscale_transcode_capacity_unreadable", "1 when this worker cannot read the kernel's scheduler figures and so learns nothing: its capacity stays what it started as.", nil, nil)
	belowDearestDesc        = prometheus.NewDesc("jellyscale_transcode_capacity_below_dearest_row", "1 when this worker's capacity is below the dearest row of the price table (4.0 cores), 0 when not.", nil, nil)
	unhelpedDesc            = prometheus.NewDesc("jellyscale_transcode_unhelped_jobs_total", "Re-encodes of this worker that ran under 1.2 times real time and got no helper, counted once for each job and reason: lone_worker, helpers_off, no_room (no worker has the helper's cost free) or not_chunked (an HEVC or AV1 fallback, which is not cut into chunks); own_extraction counts a re-encode under real time beside the worker's own extraction, whether or not it got a helper. The capacity label is the source of the worker's capacity: declared, assumed, ceiling or learned.", []string{"reason", "capacity"}, nil)
	busyDesc                = prometheus.NewDesc("jellyscale_transcode_cores_busy", "Cores the jobs this worker runs cost, paused jobs included (docs/transcoding.md has the costs).", nil, nil)
	queueCoresDesc          = prometheus.NewDesc("jellyscale_transcode_queue_cores", "Cores the queued jobs cost, in the whole cluster: every worker reports the same number, so take one, not a sum. The signal to scale workers on.", nil, nil)
	storeBytesDesc          = prometheus.NewDesc("jellyscale_transcode_store_bytes", "Bytes the transcode store held when a worker's sweep last listed it, in the whole cluster: every worker reports the same number, so take one, not a sum. Absent until a sweep has listed it; a listing that fails leaves the last number.", nil, nil)
	queueDesc               = prometheus.NewDesc("jellyscale_transcode_queue_depth", "Transcode jobs waiting for a worker, in the whole cluster: every worker reports the same number, so take one, not a sum. Copies held back by their bound show here and hardly in queue_cores.", nil, nil)
	gpuProfileDesc          = prometheus.NewDesc("jellyscale_worker_gpu_decode_profile", "1 for each VAAPI decode profile this worker can currently use (h264, hevc, hevc10); none for a worker that found no usable render device. A profile temporarily disabled after a GPU decode fault is omitted until its cooldown expires.", []string{"profile"}, nil)
	drainingDesc            = prometheus.NewDesc("jellyscale_worker_draining", "1 while this worker is draining after SIGTERM or SIGINT and accepting no new work, 0 otherwise.", nil, nil)
	// Budgets and what this worker's running jobs hold of them, in bytes.
	memoryBudgetDesc       = prometheus.NewDesc("jellyscale_transcode_memory_budget_bytes", "This worker's memory budget for transcodes, in bytes, after subtracting the reserve its slotted jobs keep; 0 holds nothing.", nil, nil)
	memoryBusyDesc         = prometheus.NewDesc("jellyscale_transcode_memory_busy_bytes", "Bytes of this worker's memory budget the jobs it runs hold. The same figure admission counts.", nil, nil)
	scratchBudgetDesc      = prometheus.NewDesc("jellyscale_transcode_scratch_budget_bytes", "This worker's scratch budget for transcodes, in bytes; 0 holds nothing.", nil, nil)
	scratchBusyDesc        = prometheus.NewDesc("jellyscale_transcode_scratch_busy_bytes", "Bytes of this worker's scratch budget the jobs it runs hold. The same figure admission counts.", nil, nil)
	storeBudgetDesc        = prometheus.NewDesc("jellyscale_transcode_store_budget_bytes", "The made location's configured storage budget, in bytes, the same on every worker: take one, not a sum; 0 when no budget is set.", nil, nil)
	preparedRenditionsDesc = prometheus.NewDesc("jellyscale_prepared_renditions", "Prepared renditions in the cluster, by state (ready, in_progress, failed, evicted): every worker reports the same number, so take one, not a sum.", []string{"state"}, nil)
	uhdCopiesDesc          = prometheus.NewDesc("jellyscale_prepared_4k_files", "4K films and episodes that keep a 1080p copy, by state (ready, remaining), as the preparer's last pass found: every worker reports the same number, so take one, not a sum. Absent where no location asks for 1080p copies.", []string{"state"}, nil)
	uhdBudgetDesc          = prometheus.NewDesc("jellyscale_prepared_4k_needed_budget_bytes", "About the made.budget that would hold the 1080p copy of every 4K file, in bytes; above the configured store budget some are never made. Every worker reports the same number.", nil, nil)
)

func (w *Worker) Describe(chan<- *prometheus.Desc) {}

// collectBudgets reports this worker's memory and scratch budgets and what its
// running jobs hold of them, with the made location's configured budget.
func (w *Worker) collectBudgets(ch chan<- prometheus.Metric, memory, scratch int64) {
	memoryBudget, scratchBudget := w.budgets()
	ch <- prometheus.MustNewConstMetric(memoryBudgetDesc, prometheus.GaugeValue, float64(memoryBudget))
	ch <- prometheus.MustNewConstMetric(memoryBusyDesc, prometheus.GaugeValue, float64(memory))
	ch <- prometheus.MustNewConstMetric(scratchBudgetDesc, prometheus.GaugeValue, float64(scratchBudget))
	ch <- prometheus.MustNewConstMetric(scratchBusyDesc, prometheus.GaugeValue, float64(scratch))
	ch <- prometheus.MustNewConstMetric(storeBudgetDesc, prometheus.GaugeValue, float64(max(w.Budget, 0)))
}

// collectCapacity reports the worker's capacity as admission counts it, where it comes from, and the slow jobs counted under
// the source the capacity had when each was counted.
func (w *Worker) collectCapacity(ch chan<- prometheus.Metric) {
	cores, _ := w.registered()
	source := w.capacitySource()
	ch <- prometheus.MustNewConstMetric(coresDesc, prometheus.GaugeValue, cores)
	// The classes alone: the row also says what restricts them, which is no rating.
	held := w.heldClassCores()
	for _, class := range playback.CapacityClasses() {
		ch <- prometheus.MustNewConstMetric(classCoresDesc, prometheus.GaugeValue, held[class], class)
	}
	ch <- prometheus.MustNewConstMetric(assumedDesc, prometheus.GaugeValue, map[bool]float64{false: 0, true: 1}[source == sourceAssumed])
	for _, name := range []string{sourceAssumed, sourceCeiling, sourceDeclared, sourceLearned} {
		ch <- prometheus.MustNewConstMetric(sourceDesc, prometheus.GaugeValue, map[bool]float64{false: 0, true: 1}[source == name], name)
	}
	ch <- prometheus.MustNewConstMetric(quotaDesc, prometheus.GaugeValue, w.quota())
	ch <- prometheus.MustNewConstMetric(unreadableDesc, prometheus.GaugeValue, map[bool]float64{false: 0, true: 1}[w.cannotLearn()])
	ch <- prometheus.MustNewConstMetric(belowDearestDesc, prometheus.GaugeValue, map[bool]float64{false: 0, true: 1}[w.belowDearest()])
	for key, n := range w.unhelpedCounts() {
		ch <- prometheus.MustNewConstMetric(unhelpedDesc, prometheus.CounterValue, float64(n), key.reason, key.source)
	}
}

// Collect reports the worker's jobs and cores, and the cluster's queue.
func (w *Worker) Collect(ch chan<- prometheus.Metric) {
	w.liveMu.Lock()
	byKind := map[string]int{"reencode": 0, "copy": 0, "audio": 0}
	byHardware := make(map[hardwareKey]int, len(jobHardwareSeries))
	for _, series := range jobHardwareSeries {
		byHardware[series] = 0
	}
	for id, job := range w.live {
		kind := jobMetricKind(job)
		byKind[kind]++
		dec := job.decode
		if dec == "" {
			dec = "cpu"
		}
		byHardware[hardwareKey{kind, dec, encodeLabel(job.copied || (job.audio && job.audioCopy), job.vaapiEnc)}]++
		name := strconv.FormatInt(id, 10)
		if speed, ok := job.progress.speed(); ok {
			ch <- prometheus.MustNewConstMetric(speedDesc, prometheus.GaugeValue, speed, name, kind)
		}
		ch <- prometheus.MustNewConstMetric(pausedDesc, prometheus.GaugeValue, job.progress.pausedValue(), name)
	}
	w.liveMu.Unlock()
	busy, _, _, _, _, memory, scratch, _ := w.holding()
	for kind, n := range byKind {
		ch <- prometheus.MustNewConstMetric(jobsRunningDesc, prometheus.GaugeValue, float64(n), kind)
	}
	for _, series := range jobHardwareSeries {
		ch <- prometheus.MustNewConstMetric(jobsRunningHardwareDesc, prometheus.GaugeValue, float64(byHardware[series]), series.kind, series.decode, series.encode)
	}
	w.collectCapacity(ch)
	w.collectBudgets(ch, memory, scratch)
	if w.GPU != nil {
		for _, profile := range w.GPU.ProfileNames() {
			ch <- prometheus.MustNewConstMetric(gpuProfileDesc, prometheus.GaugeValue, 1, profile)
		}
	}
	ch <- prometheus.MustNewConstMetric(busyDesc, prometheus.GaugeValue, float64(busy))
	drainingVal := 0.0
	if w.isDraining() {
		drainingVal = 1
	}
	ch <- prometheus.MustNewConstMetric(drainingDesc, prometheus.GaugeValue, drainingVal)

	if w.Pool == nil {
		return
	}
	// Queue depth is cluster state in Postgres, so it is asked for here and not
	// kept: a count kept by each process would be wrong. Jobs older than the
	// queue timeout are not waited for any more and do not count.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var storeBytes *int64
	if err := w.Pool.QueryRow(ctx, "SELECT store_bytes FROM sweeps WHERE name = 'segments'").Scan(&storeBytes); err == nil && storeBytes != nil {
		ch <- prometheus.MustNewConstMetric(storeBytesDesc, prometheus.GaugeValue, float64(*storeBytes))
	}
	var prepReady, prepInProgress, prepFailed, prepEvicted int64
	if err := w.Pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE ready_at IS NOT NULL AND evicted_at IS NULL),
			count(*) FILTER (WHERE ready_at IS NULL AND evicted_at IS NULL AND attempts < $1),
			count(*) FILTER (WHERE ready_at IS NULL AND evicted_at IS NULL AND attempts >= $1),
			count(*) FILTER (WHERE evicted_at IS NOT NULL)
		FROM prepared_renditions`, preparedAttempts).Scan(&prepReady, &prepInProgress, &prepFailed, &prepEvicted); err == nil {
		ch <- prometheus.MustNewConstMetric(preparedRenditionsDesc, prometheus.GaugeValue, float64(prepReady), "ready")
		ch <- prometheus.MustNewConstMetric(preparedRenditionsDesc, prometheus.GaugeValue, float64(prepInProgress), "in_progress")
		ch <- prometheus.MustNewConstMetric(preparedRenditionsDesc, prometheus.GaugeValue, float64(prepFailed), "failed")
		ch <- prometheus.MustNewConstMetric(preparedRenditionsDesc, prometheus.GaugeValue, float64(prepEvicted), "evicted")
	}
	var uhdReady, uhdRemaining, uhdBudget int64
	if err := w.Pool.QueryRow(ctx, "SELECT ready, remaining, needed_bytes FROM sweeps WHERE name = 'copies'").Scan(&uhdReady, &uhdRemaining, &uhdBudget); err == nil {
		ch <- prometheus.MustNewConstMetric(uhdCopiesDesc, prometheus.GaugeValue, float64(uhdReady), "ready")
		ch <- prometheus.MustNewConstMetric(uhdCopiesDesc, prometheus.GaugeValue, float64(uhdRemaining), "remaining")
		ch <- prometheus.MustNewConstMetric(uhdBudgetDesc, prometheus.GaugeValue, float64(uhdBudget))
	}
	rows, err := w.Pool.Query(ctx, `SELECT cost::float8, CASE WHEN cost IS NULL THEN spec END FROM transcode_jobs WHERE state = 'queued'
		AND NOT prepare
		AND created_at > now() - make_interval(secs => $1)`, orDefault(w.QueueTimeout, queueTimeout).Seconds())
	if err != nil {
		return
	}
	defer rows.Close()
	var queued int
	var queuedCores float64
	for rows.Next() {
		var cost *float64
		var spec []byte
		if rows.Scan(&cost, &spec) != nil {
			return
		}
		queuedCost, err := costOf(cost, spec)
		if err != nil {
			return
		}
		queued, queuedCores = queued+1, queuedCores+queuedCost
	}
	if rows.Err() == nil {
		ch <- prometheus.MustNewConstMetric(queueDesc, prometheus.GaugeValue, float64(queued))
		ch <- prometheus.MustNewConstMetric(queueCoresDesc, prometheus.GaugeValue, queuedCores)
	}
}

// progress reads ffmpeg's -progress output and measures how fast the job
// encodes. ffmpeg's own speed counts its start-up and every pause at the lead
// limit, so a healthy job that paused would look slow; this one counts only
// the time the job could run.
type progress struct {
	mu        sync.Mutex
	now       func() time.Time // time.Now, unless a test says otherwise.
	began     time.Time
	pausedAt  time.Time // Zero unless paused.
	pausedFor time.Duration
	pending   []byte
	samples   []sample
	// firstAt is when ffmpeg first wrote its progress, lastPause when it was last stopped or let go on, and ffmpegPID the
	// process it runs now, or 0: what the worker's capacity sampler reads.
	firstAt, lastPause time.Time
	ffmpegPID          int
	// reads is the watch on the film's reads, and waits how long they had been waited on at each of samples. A pause's
	// share of that is pausedWaiting, and waitedAtPause is where the pause under way began.
	reads                        *readWatch
	waits                        []time.Duration
	pausedWaiting, waitedAtPause time.Duration
}

// sample is how much film ffmpeg had written after active seconds of running.
type sample struct{ film, active float64 }

// speedWindow is how many running seconds a speed is measured over.
const speedWindow = 10

// Write takes ffmpeg's stdout, a block of key=value lines every half second.
func (p *progress) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = append(p.pending, b...)
	for {
		line, rest, found := bytes.Cut(p.pending, []byte("\n"))
		if !found {
			return len(b), nil
		}
		p.pending = append([]byte(nil), rest...)
		if micros, ok := bytes.CutPrefix(line, []byte("out_time_us=")); ok {
			if n, err := strconv.ParseInt(string(micros), 10, 64); err == nil {
				p.add(float64(n) / 1e6)
			}
		}
	}
}

// activeLocked is the time the job has run, without the time it was paused.
func (p *progress) activeLocked(now time.Time) float64 {
	paused := p.pausedFor
	if !p.pausedAt.IsZero() {
		paused += now.Sub(p.pausedAt)
	}
	return (now.Sub(p.began) - paused).Seconds()
}

func (p *progress) addFilm(film float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.add(film)
}

func (p *progress) add(film float64) {
	if p.firstAt.IsZero() {
		p.firstAt = p.now()
	}
	p.samples = append(p.samples, sample{film, p.activeLocked(p.now())})
	if p.reads != nil {
		p.waits = append(p.waits, p.readWaitedLocked(p.now()))
	}
	last := p.samples[len(p.samples)-1]
	// Keep the newest sample that is at least a window old, and all after it.
	for len(p.samples) > 1 && p.samples[1].active <= last.active-speedWindow {
		p.samples = p.samples[1:]
		if len(p.waits) > 0 {
			p.waits = p.waits[1:]
		}
	}
}

// pause says that ffmpeg was stopped or let go on.
func (p *progress) pause(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.lastPause = now
	switch {
	case on && p.pausedAt.IsZero():
		p.pausedAt = now
		if p.reads != nil {
			p.waitedAtPause = p.reads.waitedBy(now)
		}
	case !on && !p.pausedAt.IsZero():
		p.pausedFor += now.Sub(p.pausedAt)
		p.pausedAt = time.Time{}
		if p.reads != nil {
			p.pausedWaiting += p.reads.waitedBy(now) - p.waitedAtPause
		}
	}
}

// filmSeconds is how much film ffmpeg had written, as its last progress said.
func (p *progress) filmSeconds() float64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.samples) == 0 {
		return 0
	}
	return p.samples[len(p.samples)-1].film
}

func (p *progress) pausedValue() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pausedAt.IsZero() {
		return 0
	}
	return 1
}

// speed is film seconds per running second over the window, if the job has run
// for a second or more since its first sample. It is measured up to now, so a
// job whose ffmpeg stalls (and is not paused) sees its speed fall to nothing
// and not stay at the last good value.
func (p *progress) speed() (float64, bool) { return p.speedOver(1) }

// speedOver is speed, unless the job has run less than span seconds since its
// first sample. ffmpeg's output comes in bursts, and a speed over a second or
// two of a job's start swings by a third either way.
func (p *progress) speedOver(span float64) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.samples) < 2 {
		return 0, false
	}
	first, last := p.samples[0], p.samples[len(p.samples)-1]
	active := p.activeLocked(p.now())
	if active-first.active < span {
		return 0, false
	}
	return (last.film - first.film) / (active - first.active), true
}

// setPID says which process is the job's ffmpeg now, and 0 when none is.
func (p *progress) setPID(pid int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ffmpegPID = pid
}

// forLearning is what the job shows a sample of the worker's capacity: its speed, how long since its first output, whether
// it was paused at any moment of the speed's window, and the process it runs. A job with no speed yet is as young as it is.
func (p *progress) forLearning(now time.Time) (speed float64, age time.Duration, paused bool, pid int) {
	speed, _ = p.speed()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.firstAt.IsZero() && speed > 0 {
		age = now.Sub(p.firstAt)
	}
	paused = !p.pausedAt.IsZero() || now.Sub(p.lastPause) < speedWindow*time.Second
	return speed, age, paused, p.ffmpegPID
}

// filmWaitShare is how much of its running time a job must have waited on a read of the film for the film's storage
// to be what holds it: most of it. Anything less is judged the machine's, which is the safer answer, as a film's
// storage wrongly blamed would let the next Play back onto a worker that is too slow.
//
// shortcut: one share over one window, and only the worker's own read of the film is seen; raise the share if a slow
// machine is ever called a slow film.
const filmWaitShare = 0.75

// watch gives the job the watch on its film's reads. The reads are the worker's own, made for ffmpeg as ffmpeg takes
// them: a slow film leaves one in flight, and a slow or paced ffmpeg leaves the worker waiting to hand it the bytes.
func (p *progress) watch(read *readWatch) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads = read
}

// readWaitedLocked is how long a read has been in flight while the job could run.
func (p *progress) readWaitedLocked(now time.Time) time.Duration {
	if !p.pausedAt.IsZero() {
		return p.waitedAtPause - p.pausedWaiting
	}
	return p.reads.waitedBy(now) - p.pausedWaiting
}

// waitingOnFilm says the job was below real time over a whole window and spent most of it waiting on the film.
func (p *progress) waitingOnFilm() bool {
	if speed, ok := p.speedOver(speedWindow); !ok || speed >= 1 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reads == nil || len(p.waits) != len(p.samples) {
		return false
	}
	now := p.now()
	ran := p.activeLocked(now) - p.samples[0].active
	return (p.readWaitedLocked(now) - p.waits[0]).Seconds() >= filmWaitShare*ran
}
