package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/metrics"
	playback "jellyscale/internal/spec"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// clock is a progress's time, moved by hand.
type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func newProgress() (*progress, *clock) {
	c := &clock{at: time.Unix(1000, 0)}
	return &progress{now: c.now, began: c.at}, c
}

// emit writes a block as ffmpeg does, in pieces that cut a line in two.
func emit(t *testing.T, p *progress, film float64) {
	t.Helper()
	text := fmt.Sprintf("frame=1\nout_time_us=%d\nspeed=1.0x\nprogress=continue\n", int64(film*1e6))
	for _, piece := range []string{text[:11], text[11:]} {
		if _, err := p.Write([]byte(piece)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProgressSpeedIsFilmPerRunningSecond(t *testing.T) {
	p, c := newProgress()
	if _, ok := p.speed(); ok {
		t.Fatal("a job with no output has a speed")
	}
	emit(t, p, 0)
	c.at = c.at.Add(500 * time.Millisecond)
	emit(t, p, 0.4)
	if _, ok := p.speed(); ok {
		t.Fatal("under a second of running is not a speed yet")
	}
	// 0.8x for ten seconds, the UHD case.
	for i := 1; i <= 20; i++ {
		c.at = c.at.Add(500 * time.Millisecond)
		emit(t, p, 0.4+0.4*float64(i))
	}
	speed, ok := p.speed()
	if !ok || speed < 0.79 || speed > 0.81 {
		t.Fatalf("speed %v, %v; want 0.8", speed, ok)
	}
	// It follows the job: now it encodes 3 seconds of film per second.
	for i := 1; i <= 40; i++ {
		c.at = c.at.Add(500 * time.Millisecond)
		emit(t, p, 8.4+1.5*float64(i))
	}
	if speed, _ := p.speed(); speed < 2.9 || speed > 3.1 {
		t.Fatalf("speed %v; want 3 once the job has sped up", speed)
	}
}

// A job that makes 1.4x but whose output came in bursts over its first two
// seconds must not read as slow enough for helpers.
func TestSpeedOverWaitsForTheSpanBeforeJudging(t *testing.T) {
	p, c := newProgress()
	emit(t, p, 0)
	c.at = c.at.Add(1500 * time.Millisecond)
	emit(t, p, 1.4) // A burst that ends 0.9x short of the rate to come.
	if speed, ok := p.speed(); !ok || speed > 1 {
		t.Fatalf("speed %v, %v; want the early reading under 1x, which the check below must not act on", speed, ok)
	}
	if _, ok := p.speedOver(helpSpan); ok {
		t.Fatal("1.5 seconds is judged before helpSpan")
	}
	for i := 1; i <= 4; i++ {
		c.at = c.at.Add(time.Second)
		emit(t, p, 1.4+1.4*float64(i))
	}
	if speed, ok := p.speedOver(helpSpan); !ok || speed < 1.2 {
		t.Fatalf("speed %v, %v after helpSpan; want 1.2x or more", speed, ok)
	}
}

// A job whose first output is a few seconds coming has made nothing: it is
// starting, and does not ask for helpers.
func TestAJobThatHasMadeNothingYetAsksForNoHelp(t *testing.T) {
	p, c := newProgress()
	emit(t, p, 0)
	c.at = c.at.Add(time.Duration(helpSpan+1) * time.Second)
	emit(t, p, 0)
	w := &Worker{}
	if w.needsHelp(claimed{progress: p}) {
		t.Fatal("a job that has made no film asks for helpers")
	}
	c.at = c.at.Add(time.Duration(helpSpan+1) * time.Second)
	emit(t, p, 2)
	if !w.needsHelp(claimed{progress: p}) {
		t.Fatal("a job at 0.25x asks for no helpers")
	}
}

// ffmpeg is stopped at the lead limit for as long as the viewers are behind, and
// that must not read as a slow encode: the next slice starts helpers for jobs
// below 1.2x.
func TestProgressSpeedIgnoresPausedTime(t *testing.T) {
	p, c := newProgress()
	emit(t, p, 0)
	for i := 1; i <= 4; i++ {
		c.at = c.at.Add(time.Second)
		emit(t, p, 2*float64(i)) // 2x.
	}
	p.pause(true)
	if p.pausedValue() != 1 {
		t.Fatal("paused job not reported paused")
	}
	c.at = c.at.Add(5 * time.Minute)
	if speed, _ := p.speed(); speed < 1.99 || speed > 2.01 {
		t.Fatalf("speed %v while paused; want the 2 it had", speed)
	}
	p.pause(false)
	if p.pausedValue() != 0 {
		t.Fatal("resumed job reported paused")
	}
	for i := 1; i <= 4; i++ {
		c.at = c.at.Add(time.Second)
		emit(t, p, 8+2*float64(i))
	}
	if speed, _ := p.speed(); speed < 1.99 || speed > 2.01 {
		t.Fatalf("speed %v after the pause; want 2", speed)
	}
}

// An ffmpeg that stops writing and is not paused is stuck, and must not keep
// the speed it had.
func TestProgressSpeedFallsWhenNoProgressArrives(t *testing.T) {
	p, c := newProgress()
	emit(t, p, 0)
	for i := 1; i <= 20; i++ {
		c.at = c.at.Add(500 * time.Millisecond)
		emit(t, p, 0.5*float64(i)) // 1x.
	}
	if speed, _ := p.speed(); speed < 0.99 || speed > 1.01 {
		t.Fatalf("speed %v before the stall; want 1", speed)
	}
	c.at = c.at.Add(10 * time.Second)
	if speed, ok := p.speed(); !ok || speed > 0.6 {
		t.Fatalf("speed %v, %v after 10 seconds without progress; want it halved or less", speed, ok)
	}
	c.at = c.at.Add(5 * time.Minute)
	if speed, _ := p.speed(); speed > 0.05 {
		t.Fatalf("speed %v after minutes without progress; want about 0", speed)
	}
}

func TestProgressIgnoresWhatIsNotATime(t *testing.T) {
	p, _ := newProgress()
	p.Write([]byte("out_time_us=N/A\nout_time_us=\nout_time=00:00:01\n")) //nolint:errcheck
	if len(p.samples) != 0 {
		t.Fatalf("samples from lines that carry no time: %v", p.samples)
	}
}

// histogramCount reads the count of the one series with these labels.
func histogramCount(t *testing.T, vec *prometheus.HistogramVec, labels ...string) uint64 {
	t.Helper()
	observer, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := observer.(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// endedWithResult sums jellyscale_transcode_jobs_ended_total over its causes
// for one result, since the metric is labelled by both.
func endedWithResult(t *testing.T, result string) float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	if err := registry.Register(jobsEnded); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "result" && label.GetValue() == result {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

func TestObserveSegmentSplitsByOutcome(t *testing.T) {
	for _, tc := range []struct {
		err           error
		source        string
		outcome, kind string
		copied        bool
	}{
		{nil, "store", "ok", "reencode", false},
		{nil, "started", "ok", "copy", true},
		{ErrTimeout, "waited", "timeout", "reencode", false},
		{FailedError{"x"}, "started", "failed", "reencode", false},
		{ErrBusy, "", "refused", "copy", true},
		{context.Canceled, "", "canceled", "reencode", false},
		{ErrSuperseded, "", "canceled", "reencode", false},
		{SupersededError{N: 523}, "", "canceled", "reencode", false},
		{errors.New("boom"), "", "error", "reencode", false},
	} {
		source := tc.source
		if source == "" {
			source = "none"
		}
		before := histogramCount(t, segmentWait, source, tc.kind, tc.outcome)
		observeSegment(context.Background(), time.Now(), tc.copied, tc.source, tc.err)
		if got := histogramCount(t, segmentWait, source, tc.kind, tc.outcome); got != before+1 {
			t.Errorf("%v from %q: %d observations, was %d", tc.err, tc.source, got, before)
		}
	}
}

func TestSlowSegmentRequestsAreStalls(t *testing.T) {
	defer func(was time.Duration) { stallAfter = was }(stallAfter)
	stallAfter = 50 * time.Millisecond
	stalls := segmentStalls.WithLabelValues("copy")
	refused := segmentRefused.WithLabelValues("no_worker")
	before, refusedBefore := counterValue(t, stalls), counterValue(t, refused)
	observeSegment(context.Background(), time.Now(), true, "store", nil)
	if counterValue(t, stalls) != before {
		t.Fatal("a quick request counted as a stall")
	}
	observeSegment(context.Background(), time.Now().Add(-time.Second), true, "waited", ErrNoWorker)
	if got := counterValue(t, stalls); got != before+1 {
		t.Fatalf("stalls %v, was %v", got, before)
	}
	if got := counterValue(t, refused); got != refusedBefore+1 {
		t.Fatalf("refusals %v, was %v", got, refusedBefore)
	}
}

// A stream that went on as an encode is counted where the operator scrapes, once each time.
func TestAFallbackIsCountedOnTheMetricsPage(t *testing.T) {
	scraped := func() string {
		recorder := httptest.NewRecorder()
		metrics.Handler(Collectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
		for _, line := range strings.Split(recorder.Body.String(), "\n") {
			if value, ok := strings.CutPrefix(line, "jellyscale_copy_fallbacks_total "); ok {
				return value
			}
		}
		t.Fatal("the metrics page has no jellyscale_copy_fallbacks_total")
		return ""
	}
	before, err := strconv.ParseFloat(scraped(), 64)
	if err != nil {
		t.Fatal(err)
	}
	CountFallback()
	if got := scraped(); got != strconv.FormatFloat(before+1, 'f', -1, 64) {
		t.Fatalf("after a fallback the page says %s, was %v", got, before)
	}
}

// Both the api's Watch and Segment's own refuse a stopped viewer; neither adds
// to the other's count, and observeSegment adds none.
func TestObserveSegmentDoesNotCountAStoppedRefusal(t *testing.T) {
	stopped := segmentRefused.WithLabelValues("stopped")
	before := counterValue(t, stopped)
	observeSegment(context.Background(), time.Now(), false, "waited", ErrStopped)
	if got := counterValue(t, stopped); got != before {
		t.Fatalf("observeSegment counted a stopped refusal (%v, was %v); Watch and ensure do", got, before)
	}
	if err := refusedAsStopped(context.Background()); !errors.Is(err, ErrStopped) || counterValue(t, stopped) != before+1 {
		t.Fatalf("refusedAsStopped: %v, count %v, was %v", err, counterValue(t, stopped), before)
	}
}

// A worker's budget and busy bytes are its own gauges, read at scrape time.
func TestWorkerBudgetMetrics(t *testing.T) {
	const (
		memoryBudget  = int64(256 << 20)
		scratchBudget = int64(128 << 20)
		storeBudget   = int64(512 << 20)
		memoryBusy    = int64(64 << 20)
		scratchBusy   = int64(32 << 20)
	)
	w := &Worker{MemoryBudget: memoryBudget + slotReserve, ScratchBudget: scratchBudget, Budget: storeBudget}
	ch := make(chan prometheus.Metric, 5)
	w.collectBudgets(ch, memoryBusy, scratchBusy)
	close(ch)
	want := map[string]float64{
		"jellyscale_transcode_memory_budget_bytes":  float64(memoryBudget),
		"jellyscale_transcode_memory_busy_bytes":    float64(memoryBusy),
		"jellyscale_transcode_scratch_budget_bytes": float64(scratchBudget),
		"jellyscale_transcode_scratch_busy_bytes":   float64(scratchBusy),
		"jellyscale_transcode_store_budget_bytes":   float64(storeBudget),
	}
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		desc := m.Desc().String()
		name := strings.TrimPrefix(desc, `Desc{fqName: "`)
		name, _, _ = strings.Cut(name, `"`)
		value, ok := want[name]
		if !ok {
			t.Errorf("unexpected budget metric %s", name)
			continue
		}
		if got := d.GetGauge().GetValue(); got != value {
			t.Errorf("%s = %v, want %v", name, got, value)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("missing budget metrics: %v", want)
	}
}

func TestSegmentRefusalReasonsArePreInitializedAndBounded(t *testing.T) {
	// Shared Collectors() must not export role-scoped metrics.
	shared := httptest.NewRecorder()
	metrics.Handler(Collectors()...).ServeHTTP(shared, httptest.NewRequest("GET", "/metrics", nil))
	for _, forbidden := range []string{
		"jellyscale_segment_requests_refused_total",
		"jellyscale_transcode_jobs_hardware_total",
	} {
		if strings.Contains(shared.Body.String(), forbidden) {
			t.Errorf("shared Collectors() unexpectedly exported %s", forbidden)
		}
	}

	recorder := httptest.NewRecorder()
	metrics.Handler(StreamCollectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, reason := range []string{
		"stopped", "no_worker", "other_version", "busy",
		"unavailable", "playback_ended", "stream_moved", "not_offered",
		"too_busy", "failed", "other",
	} {
		want := fmt.Sprintf(`jellyscale_segment_requests_refused_total{reason="%s"} `, reason)
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing pre-initialized %s", want)
		}
	}
	if strings.Contains(body, `reason="request_timed_out"`) {
		t.Errorf("/metrics unexpectedly exported dead reason request_timed_out")
	}

	dynamic := "secret-path-/films/invented-reel"
	other := segmentRefused.WithLabelValues("other")
	before := counterValue(t, other)
	CountSegmentRefusal(dynamic)
	if got := counterValue(t, other) - before; got != 1 {
		t.Errorf("unknown segment refusal reason added %v to other, want 1", got)
	}
	recorder = httptest.NewRecorder()
	metrics.Handler(StreamCollectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(recorder.Body.String(), dynamic) {
		t.Errorf("/metrics leaked dynamic refusal reason %q", dynamic)
	}
}

func TestSegmentRefusalTrackerPreventsDoubleCountAndRetryNoise(t *testing.T) {
	busy := segmentRefused.WithLabelValues("busy")
	noWorker := segmentRefused.WithLabelValues("no_worker")
	unavail := segmentRefused.WithLabelValues("unavailable")
	busyBefore := counterValue(t, busy)
	noWorkerBefore := counterValue(t, noWorker)
	unavailBefore := counterValue(t, unavail)

	// Retry that succeeds after ErrBusy must increment zero times.
	ctx, r := TrackSegmentRefusal(context.Background())
	observeSegment(ctx, time.Now(), false, "waited", ErrBusy)
	ResetSegmentRefusal(ctx)
	observeSegment(ctx, time.Now(), false, "store", nil)
	if counterValue(t, busy) != busyBefore {
		t.Errorf("busy incremented on successful retry")
	}

	// Retry that fails with ErrNoWorker commits only no_worker once (not busy, not unavailable).
	ctx, r = TrackSegmentRefusal(context.Background())
	observeSegment(ctx, time.Now(), false, "waited", ErrBusy)
	ResetSegmentRefusal(ctx)
	observeSegment(ctx, time.Now(), false, "waited", ErrNoWorker)
	RecordSegmentRefusal(ctx, "unavailable") // Must not overwrite more-specific no_worker.
	// Background keep-ahead detaching the tracker cannot overwrite the foreground refusal.
	stopped := segmentRefused.WithLabelValues("stopped")
	stoppedBefore := counterValue(t, stopped)
	bgCtx := WithoutSegmentRefusal(ctx)
	refusedAsStopped(bgCtx)
	if got := counterValue(t, stopped) - stoppedBefore; got != 1 {
		t.Errorf("detached bgCtx stopped rose by %v, want 1", got)
	}
	r.Commit("unavailable")
	if got := counterValue(t, busy) - busyBefore; got != 0 {
		t.Errorf("busy rose by %v, want 0", got)
	}
	if got := counterValue(t, noWorker) - noWorkerBefore; got != 1 {
		t.Errorf("no_worker rose by %v, want 1", got)
	}
	if got := counterValue(t, unavail) - unavailBefore; got != 0 {
		t.Errorf("unavailable rose by %v, want 0", got)
	}
}

func TestJobHardwareMetricsArePreInitializedAndTrackFallback(t *testing.T) {
	recorder := httptest.NewRecorder()
	metrics.Handler(WorkerCollectors()...).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, want := range []string{
		`jellyscale_transcode_jobs_hardware_total{decode="cpu",encode="cpu",kind="reencode"} `,
		`jellyscale_transcode_jobs_hardware_total{decode="vaapi",encode="cpu",kind="reencode"} `,
		`jellyscale_transcode_jobs_hardware_total{decode="cpu",encode="copy",kind="copy"} `,
		`jellyscale_transcode_jobs_hardware_total{decode="cpu",encode="cpu",kind="audio"} `,
		`jellyscale_transcode_jobs_hardware_total{decode="cpu",encode="copy",kind="audio"} `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing pre-initialized %s", want)
		}
	}

	// Copy and audio jobs never report VAAPI decode even if GPUDecode were populated.
	// Audio-copy jobs report encode="copy".
	w := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeHEVC: true}}}
	copyJob := claimed{ID: 1, Spec: metricTestSpec(true, false, DecodeHEVC)}
	audioEncodeJob := claimed{ID: 2, Kind: jobKindAudio, Spec: metricTestSpec(false, true, DecodeHEVC)}
	audioCopySpec := metricTestSpec(false, true, DecodeHEVC)
	audioCopySpec.AudioCopy = "aac"
	audioCopyJob := claimed{ID: 3, Kind: jobKindAudio, Spec: audioCopySpec}
	gpuJob := claimed{ID: 4, Spec: metricTestSpec(false, false, DecodeHEVC)}
	w.track(copyJob)
	w.track(audioEncodeJob)
	w.track(audioCopyJob)
	w.track(gpuJob)
	t.Cleanup(func() {
		w.untrack(1)
		w.untrack(2)
		w.untrack(3)
		w.untrack(4)
	})

	running := collectWorkerRunningHardware(t, w)
	if running[hardwareKey{"copy", "cpu", "copy"}] != 1 {
		t.Errorf("copy running = %v, want 1", running[hardwareKey{"copy", "cpu", "copy"}])
	}
	if running[hardwareKey{"audio", "cpu", "cpu"}] != 1 {
		t.Errorf("audio encode running = %v, want 1", running[hardwareKey{"audio", "cpu", "cpu"}])
	}
	if running[hardwareKey{"audio", "cpu", "copy"}] != 1 {
		t.Errorf("audio copy running = %v, want 1", running[hardwareKey{"audio", "cpu", "copy"}])
	}
	if running[hardwareKey{"reencode", "vaapi", "cpu"}] != 1 {
		t.Errorf("gpu reencode running = %v, want 1", running[hardwareKey{"reencode", "vaapi", "cpu"}])
	}
	if running[hardwareKey{"reencode", "cpu", "cpu"}] != 0 {
		t.Errorf("cpu reencode running = %v, want 0", running[hardwareKey{"reencode", "cpu", "cpu"}])
	}

	// Fallback through retryGPUOnCPU switches Worker.Collect immediately from vaapi to cpu.
	decode := gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC}
	var runningDuringFallback map[hardwareKey]float64
	err := w.retryGPUOnCPU(context.Background(), gpuJob, decode, ffmpegExit{err: errors.New("exit 1"), said: "Failed to initialise VAAPI connection"}, slog.New(slog.DiscardHandler), func() error {
		runningDuringFallback = collectWorkerRunningHardware(t, w)
		return nil
	})
	if err != nil {
		t.Fatalf("retryGPUOnCPU failed: %v", err)
	}
	if runningDuringFallback[hardwareKey{"reencode", "vaapi", "cpu"}] != 0 {
		t.Errorf("gpu reencode running during CPU retry = %v, want 0", runningDuringFallback[hardwareKey{"reencode", "vaapi", "cpu"}])
	}
	if runningDuringFallback[hardwareKey{"reencode", "cpu", "cpu"}] != 1 {
		t.Errorf("cpu reencode running during CPU retry = %v, want 1", runningDuringFallback[hardwareKey{"reencode", "cpu", "cpu"}])
	}
	if !jobCopied(audioCopySpec) {
		t.Errorf("jobCopied(audioCopySpec) = false, want true")
	}
	if jobCopied(metricTestSpec(false, true, "")) {
		t.Errorf("jobCopied(audioEncodeSpec) = true, want false")
	}
}

// collectWorkerRunningHardware calls the real Worker.Collect (with Pool == nil)
// and reads jellyscale_transcode_jobs_running_by_hardware.
func collectWorkerRunningHardware(t *testing.T, w *Worker) map[hardwareKey]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	w.Collect(ch)
	close(ch)
	out := map[hardwareKey]float64{}
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(m.Desc().String(), `"jellyscale_transcode_jobs_running_by_hardware"`) {
			continue
		}
		var key hardwareKey
		for _, lbl := range d.GetLabel() {
			switch lbl.GetName() {
			case "kind":
				key.kind = lbl.GetValue()
			case "decode":
				key.decode = lbl.GetValue()
			case "encode":
				key.encode = lbl.GetValue()
			}
		}
		out[key] = d.GetGauge().GetValue()
	}
	if len(out) != len(jobHardwareSeries) {
		t.Fatalf("got %d hardware running series, want %d: %v", len(out), len(jobHardwareSeries), out)
	}
	return out
}

func metricTestSpec(copied, audio bool, gpu DecodeProfile) playback.Spec {
	return playback.Spec{Copy: copied, AudioOnly: audio, GPUDecode: gpu}
}
