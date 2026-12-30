// The benchmark command: repeatable, client-independent server-side playback
// measurements against any live deployment using only the published v1 HTTP
// playback contract. It discovers or accepts explicit titles/versions for each
// scenario, drives playback directly over HTTP (no browser or client app
// dependency), optionally probes picture quality and Prometheus metrics, and
// writes benchmark.json and benchmark.md outside the repository checkout.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// allBenchmarkScenarios lists the ten benchmark scenarios in suite order.
var allBenchmarkScenarios = []string{
	"direct-play",
	"remux",
	"audio-convert",
	"cpu-transcode",
	"gpu-transcode",
	"concurrent",
	"seek",
	"worker-loss",
	"cold-subtitle",
	"prepared",
}

// benchmarkStatus distinguishes measured outcomes from unrun/unavailable ones.
const (
	benchPass         = "pass"
	benchFail         = "fail"
	benchSkipped      = "skipped"
	benchNotAvailable = "not-available"
)

// benchmarkOptions configures one benchmark run.
type benchmarkOptions struct {
	Target          string
	TokenFile       string
	ApproverFile    string
	ExtraTokenFiles []string
	Out             string
	Scenarios       []string

	// Per-scenario explicit title or title@version selectors.
	DirectTitle        string
	RemuxTitle         string
	AudioConvertTitle  string
	CPUTranscodeTitle  string
	GPUTranscodeTitle  string
	PreparedTitle      string
	SeekTitle          string
	WorkerLossTitle    string
	ColdSubtitleTitle  string
	ColdSubtitleTrack  string
	ConcurrentTitles   []string
	ConcurrentMode     string // "mixed" or "transcode"
	Concurrency        int
	SustainDuration    time.Duration
	MinSustainDuration time.Duration
	MinSegments        int
	MinDeliveryRatio   float64
	MaxStalls          int
	MaxStallMs         int64
	MaxStartupMs       int64
	MaxRecoveryMs      int64
	BufferSeconds      float64
	SeekCount          int
	SeekModes          []string
	MaxSeekErrorMs     int64
	MaxRetries         int
	RetryBudget        time.Duration
	RequestTimeout     time.Duration
	SubtitleTimeout    time.Duration
	KillCommand        string
	WorkerLossWait     time.Duration
	Logs               []string
	SignInWait         time.Duration
	SourceDir          string
	SourceMap          map[string]string // title name -> relative or absolute source path
	QualitySeconds     int
	MetricsURLs        []string
	ResourceCommand    string
	CommitSHA          string
	HardwareNote       string
	GPUEncodeCapable   bool
	RequireAllMeasured bool
}

func (opt *benchmarkOptions) defaults() {
	if len(opt.Scenarios) == 0 {
		opt.Scenarios = append([]string(nil), allBenchmarkScenarios...)
	}
	if opt.Concurrency == 0 {
		opt.Concurrency = 3
	}
	if opt.ConcurrentMode == "" {
		opt.ConcurrentMode = "mixed"
	}
	if opt.SustainDuration == 0 {
		opt.SustainDuration = 30 * time.Second
	}
	if opt.MinSustainDuration == 0 {
		opt.MinSustainDuration = opt.SustainDuration
	}
	if opt.MinSegments == 0 {
		opt.MinSegments = 3
	}
	if opt.MinDeliveryRatio == 0 {
		opt.MinDeliveryRatio = 1.0
	}
	if opt.MaxRecoveryMs == 0 {
		opt.MaxRecoveryMs = 15000
	}
	if opt.BufferSeconds == 0 {
		opt.BufferSeconds = 10.0
	}
	if opt.SeekCount == 0 {
		opt.SeekCount = 5
	}
	if len(opt.SeekModes) == 0 {
		opt.SeekModes = []string{"direct-play", "remux", "cpu-transcode", "prepared"}
	}
	if opt.MaxSeekErrorMs == 0 {
		opt.MaxSeekErrorMs = 15000
	}
	if opt.MaxRetries == 0 {
		opt.MaxRetries = 5
	}
	if opt.RetryBudget == 0 {
		opt.RetryBudget = 30 * time.Second
	}
	if opt.RequestTimeout == 0 {
		opt.RequestTimeout = 30 * time.Second
	}
	if opt.SubtitleTimeout == 0 {
		opt.SubtitleTimeout = 90 * time.Second
	}
	if opt.WorkerLossWait == 0 {
		opt.WorkerLossWait = 30 * time.Second
	}
	if opt.SignInWait == 0 {
		opt.SignInWait = 10 * time.Minute
	}
	if opt.QualitySeconds == 0 {
		opt.QualitySeconds = 10
	}
}

func (opt benchmarkOptions) validate() error {
	if opt.Target == "" {
		return fmt.Errorf("give --target URL, the deployment to benchmark")
	}
	if parsed, err := url.Parse(opt.Target); err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("--target %q must be an absolute URL such as http://localhost:8420", opt.Target)
	}
	if opt.TokenFile == "" {
		return fmt.Errorf("give --token-file FILE, outside the repository, for the TV credential")
	}
	if repoPath(opt.TokenFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", opt.TokenFile)
	}
	if opt.ApproverFile != "" && repoPath(opt.ApproverFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", opt.ApproverFile)
	}
	for _, extra := range opt.ExtraTokenFiles {
		if repoPath(extra) {
			return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", extra)
		}
	}
	if opt.Out == "" {
		return fmt.Errorf("give --out DIR, outside the repository, for benchmark.json and benchmark.md")
	}
	if repoPath(opt.Out) {
		return fmt.Errorf("the output directory %s is inside the repository: keep benchmark outputs outside it", opt.Out)
	}
	validScenarios := make(map[string]bool, len(allBenchmarkScenarios))
	for _, name := range allBenchmarkScenarios {
		validScenarios[name] = true
	}
	for _, name := range opt.Scenarios {
		if !validScenarios[name] {
			return fmt.Errorf("unknown scenario %q: choose from %s", name, strings.Join(allBenchmarkScenarios, ", "))
		}
	}
	if opt.Concurrency < 1 {
		return fmt.Errorf("--concurrency is %d, want at least 1", opt.Concurrency)
	}
	maxConcurrent := 8 * (1 + len(opt.ExtraTokenFiles))
	if opt.Concurrency > maxConcurrent {
		return fmt.Errorf("--concurrency %d exceeds per-device limit (%d streams across %d token file(s)); supply --extra-token-files", opt.Concurrency, maxConcurrent, 1+len(opt.ExtraTokenFiles))
	}
	if opt.ConcurrentMode != "mixed" && opt.ConcurrentMode != "transcode" {
		return fmt.Errorf("--concurrent-mode is %q, want mixed or transcode", opt.ConcurrentMode)
	}
	if opt.SustainDuration <= 0 {
		return fmt.Errorf("--sustain-duration must be positive")
	}
	if opt.MinSustainDuration < 0 {
		return fmt.Errorf("--min-sustain-duration cannot be negative")
	}
	if opt.MinSegments < 2 {
		return fmt.Errorf("--min-segments is %d, want at least 2 so a single segment cannot pass sustained playback", opt.MinSegments)
	}
	if opt.MinDeliveryRatio < 0 {
		return fmt.Errorf("--min-delivery-ratio cannot be negative")
	}
	if opt.MaxStalls < 0 || opt.MaxStallMs < 0 || opt.MaxStartupMs < 0 || opt.MaxRecoveryMs < 0 || opt.MaxSeekErrorMs < 0 {
		return fmt.Errorf("threshold flags (--max-stalls, --max-stall-ms, --max-startup-ms, --max-recovery-ms, --max-seek-error-ms) cannot be negative")
	}
	if opt.BufferSeconds <= 0 {
		return fmt.Errorf("--buffer-seconds must be positive")
	}
	if opt.MaxRetries < 1 || opt.RetryBudget <= 0 {
		return fmt.Errorf("--max-retries must be >= 1 and --retry-budget must be positive")
	}
	validSeekModes := map[string]bool{
		"direct-play": true, "remux": true, "cpu-transcode": true, "gpu-transcode": true, "prepared": true,
	}
	for _, sm := range opt.SeekModes {
		if !validSeekModes[sm] {
			return fmt.Errorf("unknown --seek-modes entry %q", sm)
		}
	}
	if opt.SeekCount < 1 {
		return fmt.Errorf("--seek-count must be at least 1")
	}
	if opt.RequestTimeout <= 0 || opt.SubtitleTimeout <= 0 || opt.WorkerLossWait <= 0 {
		return fmt.Errorf("--request-timeout, --subtitle-timeout, and --worker-loss-wait must be positive")
	}
	if opt.QualitySeconds < 1 {
		return fmt.Errorf("--quality-seconds must be at least 1")
	}
	for _, rawURL := range opt.MetricsURLs {
		if parsed, err := url.Parse(rawURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("--metrics-urls entry %q must be an http/https URL", rawURL)
		}
	}
	return nil
}

// titleSelector holds an optional explicit title name (or ID) and version ID.
type titleSelector struct {
	Title     string
	VersionID string
}

func parseTitleSelector(raw string) titleSelector {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return titleSelector{}
	}
	if idx := strings.LastIndex(raw, "@"); idx > 0 && idx < len(raw)-1 {
		return titleSelector{
			Title:     strings.TrimSpace(raw[:idx]),
			VersionID: strings.TrimSpace(raw[idx+1:]),
		}
	}
	return titleSelector{Title: raw}
}

// parseSourceMap parses comma-separated "Title=/abs/or/rel/file.mkv" mappings.
func parseSourceMap(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	result := make(map[string]string)
	for _, entry := range splitComma(raw) {
		eq := strings.Index(entry, "=")
		if eq <= 0 || eq == len(entry)-1 {
			return nil, fmt.Errorf("invalid --source-map entry %q: expected TITLE=PATH", entry)
		}
		key := strings.TrimSpace(entry[:eq])
		val := strings.TrimSpace(entry[eq+1:])
		result[key] = val
	}
	return result, nil
}

func apiVersion(api *client) string {
	if api != nil && api.Version != "" {
		return api.Version
	}
	return "v1"
}

// benchmarkCmd parses flags for `tools/pilot benchmark`.
func benchmarkCmd(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("benchmark", flag.ContinueOnError)
	var opt benchmarkOptions
	var scenariosText, concurrentTitlesText, extraTokensText, metricsText, sourceMapText, seekModesText string
	var logs stringList

	flags.StringVar(&opt.Target, "target", "", "the deployment URL, e.g. http://localhost:8420 (required)")
	flags.StringVar(&opt.TokenFile, "token-file", "", "the TV credential file, outside the repository (required)")
	flags.StringVar(&opt.ApproverFile, "approver-token-file", "", "optional phone credential file to auto-approve TV sign-in")
	flags.StringVar(&extraTokensText, "extra-token-files", "", "comma-separated extra TV credential files for high-concurrency runs")
	flags.StringVar(&opt.Out, "out", "", "output directory outside the repository for benchmark.json and benchmark.md (required)")
	flags.StringVar(&scenariosText, "scenarios", "", "comma-separated scenarios to run (default: all 10)")

	flags.StringVar(&opt.DirectTitle, "direct-title", "", "title (or title@versionId) for direct-play")
	flags.StringVar(&opt.RemuxTitle, "remux-title", "", "title (or title@versionId) for remux")
	flags.StringVar(&opt.AudioConvertTitle, "audio-convert-title", "", "title (or title@versionId) for audio-convert")
	flags.StringVar(&opt.CPUTranscodeTitle, "cpu-transcode-title", "", "title (or title@versionId) for cpu-transcode")
	flags.StringVar(&opt.GPUTranscodeTitle, "gpu-transcode-title", "", "title (or title@versionId) for gpu-transcode (defaults to cpu-transcode title)")
	flags.StringVar(&opt.PreparedTitle, "prepared-title", "", "title (or title@versionId) for prepared")
	flags.StringVar(&opt.SeekTitle, "seek-title", "", "title (or title@versionId) for seek")
	flags.StringVar(&opt.WorkerLossTitle, "worker-loss-title", "", "title (or title@versionId) for worker-loss")
	flags.StringVar(&opt.ColdSubtitleTitle, "cold-subtitle-title", "", "title (or title@versionId) for cold-subtitle")
	flags.StringVar(&opt.ColdSubtitleTrack, "cold-subtitle-track", "", "explicit subtitle trackId for cold-subtitle")
	flags.StringVar(&concurrentTitlesText, "concurrent-titles", "", "comma-separated titles (or title@versionId) for concurrent")
	flags.StringVar(&opt.ConcurrentMode, "concurrent-mode", "mixed", "concurrent workload mix: mixed or transcode")
	flags.IntVar(&opt.Concurrency, "concurrency", 3, "number of concurrent streams for the concurrent scenario")

	flags.DurationVar(&opt.SustainDuration, "sustain-duration", 30*time.Second, "sustained real-time playback window per scenario")
	flags.DurationVar(&opt.MinSustainDuration, "min-sustain-duration", 0, "minimum elapsed sustained playback required to pass (defaults to --sustain-duration)")
	flags.IntVar(&opt.MinSegments, "min-segments", 3, "minimum media segments/chunks required to pass sustained playback (>= 2)")
	flags.Float64Var(&opt.MinDeliveryRatio, "min-delivery-ratio", 1.0, "minimum consumed/downloaded real-time delivery ratio required to pass")
	flags.IntVar(&opt.MaxStalls, "max-stalls", 0, "maximum allowed real-time stalls per sustained scenario")
	flags.Int64Var(&opt.MaxStallMs, "max-stall-ms", 0, "maximum allowed total stall duration in ms (0 disables when --max-stalls > 0)")
	flags.Int64Var(&opt.MaxStartupMs, "max-startup-ms", 0, "optional maximum allowed time to first media segment in ms (0 disables)")
	flags.Int64Var(&opt.MaxRecoveryMs, "max-recovery-ms", 15000, "maximum allowed worker-loss recovery latency in ms")
	flags.Float64Var(&opt.BufferSeconds, "buffer-seconds", 10.0, "bounded player forward buffer size in seconds")
	flags.IntVar(&opt.SeekCount, "seek-count", 5, "number of forward/backward seeks per seek mode")
	flags.StringVar(&seekModesText, "seek-modes", "", "comma-separated seek modes: direct-play,remux,cpu-transcode,gpu-transcode,prepared")
	flags.Int64Var(&opt.MaxSeekErrorMs, "max-seek-error-ms", 15000, "maximum allowed offset between requested seek target and delivered media start")
	flags.IntVar(&opt.MaxRetries, "max-retries", 5, "maximum retry attempts per playlist/segment/subtitle fetch")
	flags.DurationVar(&opt.RetryBudget, "retry-budget", 30*time.Second, "maximum elapsed retry deadline per fetch loop")
	flags.DurationVar(&opt.RequestTimeout, "request-timeout", 30*time.Second, "HTTP timeout for individual segment and API requests")
	flags.DurationVar(&opt.SubtitleTimeout, "subtitle-timeout", 90*time.Second, "total polling budget for cold subtitle extraction")
	flags.StringVar(&opt.KillCommand, "kill-command", "", "operator shell command for worker-loss (supports {worker}, {job}, {playback}, {pod})")
	flags.DurationVar(&opt.WorkerLossWait, "worker-loss-wait", 30*time.Second, "post-kill observation window for worker-loss recovery")
	flags.Var(&logs, "log", "optional server log file (may repeat; label as worker=FILE) to identify job holders for worker-loss")
	flags.DurationVar(&opt.SignInWait, "sign-in-wait", 10*time.Minute, "timeout waiting for TV sign-in approval")

	flags.StringVar(&opt.SourceDir, "source-dir", "", "optional local directory containing source media files for SSIM/PSNR/VMAF")
	flags.StringVar(&sourceMapText, "source-map", "", "optional comma-separated TITLE=PATH mappings for picture-quality checks")
	flags.IntVar(&opt.QualitySeconds, "quality-seconds", 10, "bounded window in seconds decoded for picture-quality checks")
	flags.StringVar(&metricsText, "metrics-urls", "", "comma-separated Prometheus /metrics URLs for before/during/after snapshots")
	flags.StringVar(&opt.ResourceCommand, "resource-command", "", "optional shell command capturing resource stats before/during/after each scenario")
	flags.StringVar(&opt.CommitSHA, "commit-sha", "", "optional deployment commit SHA recorded in the report")
	flags.StringVar(&opt.HardwareNote, "hardware-note", "", "optional deployment hardware summary recorded in the report")
	flags.BoolVar(&opt.GPUEncodeCapable, "gpu-encode-capable", false, "declare that target cluster includes a qualified VAAPI hardware encode worker (gpu-transcode still requires observed vaapi encode counter delta > 0)")
	flags.BoolVar(&opt.RequireAllMeasured, "require-all-measured", false, "exit non-zero if any requested scenario is skipped or not-available")

	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("benchmark takes no positional arguments: %v", flags.Args())
	}
	if scenariosText != "" {
		opt.Scenarios = splitComma(scenariosText)
	}
	if seekModesText != "" {
		opt.SeekModes = splitComma(seekModesText)
	}
	if concurrentTitlesText != "" {
		opt.ConcurrentTitles = splitComma(concurrentTitlesText)
	}
	if extraTokensText != "" {
		opt.ExtraTokenFiles = splitComma(extraTokensText)
	}
	if metricsText != "" {
		opt.MetricsURLs = splitComma(metricsText)
	}
	if sourceMapText != "" {
		parsedMap, err := parseSourceMap(sourceMapText)
		if err != nil {
			return err
		}
		opt.SourceMap = parsedMap
	}
	opt.Logs = logs
	return runBenchmark(ctx, opt)
}

// benchmarkReport is the complete benchmark.json payload.
type benchmarkReport struct {
	TargetNetwork   string                    `json:"targetNetwork"`
	StartedAt       string                    `json:"startedAt"`
	FinishedAt      string                    `json:"finishedAt"`
	CommitSHA       string                    `json:"commitSha,omitempty"`
	HardwareNote    string                    `json:"hardwareNote,omitempty"`
	ClientRuntime   string                    `json:"clientRuntime"`
	SustainDuration string                    `json:"sustainDuration"`
	LibVMAFAvail    bool                      `json:"libvmafAvailable"`
	QualityNote     string                    `json:"qualityNote,omitempty"`
	Summary         benchmarkSummary          `json:"summary"`
	Scenarios       []benchmarkScenarioResult `json:"scenarios"`
}

type benchmarkSummary struct {
	Total        int `json:"total"`
	Passed       int `json:"passed"`
	Failed       int `json:"failed"`
	NotAvailable int `json:"notAvailable"`
	Skipped      int `json:"skipped"`
}

// benchmarkScenarioResult captures every metric for one scenario execution.
type benchmarkScenarioResult struct {
	Name         string            `json:"name"`
	Status       string            `json:"status"` // pass, fail, not-available, skipped
	Reason       string            `json:"reason,omitempty"`
	TitleLabel   string            `json:"titleLabel,omitempty"`
	VersionID    string            `json:"versionId,omitempty"`
	StartedAt    string            `json:"startedAt"`
	DurationMs   int64             `json:"durationMs"`
	Assertions   []benchmarkAssert `json:"assertions,omitempty"`
	Playback     *playbackSummary  `json:"playback,omitempty"`
	Startup      *startupMetrics   `json:"startup,omitempty"`
	Sustained    *sustainedMetrics `json:"sustained,omitempty"`
	Waits        *waitPercentiles  `json:"waits,omitempty"`
	TTFBWaits    *waitPercentiles  `json:"ttfbWaits,omitempty"`
	Stalls       *stallMetrics     `json:"stalls,omitempty"`
	Recovery     *recoveryMetrics  `json:"recovery,omitempty"`
	Subtitle     *subtitleMetrics  `json:"subtitle,omitempty"`
	Prepared     *preparedMetrics  `json:"prepared,omitempty"`
	Quality      *qualityMetrics   `json:"quality,omitempty"`
	Resources    *resourceDelta    `json:"resources,omitempty"`
	Comparison   *gpuCPUComparison `json:"comparison,omitempty"`
	Streams      []streamResult    `json:"streams,omitempty"`
	HTTPStatuses map[string]int    `json:"httpStatuses,omitempty"`
	Notes        []string          `json:"notes,omitempty"`
}

type benchmarkAssert struct {
	Check  string `json:"check"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

type playbackSummary struct {
	Delivery         string   `json:"delivery"`
	HowAs            string   `json:"howAs"`
	PictureSent      string   `json:"pictureSent"`
	PictureCodec     string   `json:"pictureCodec"`
	PictureWidth     int      `json:"pictureWidth"`
	PictureHeight    int      `json:"pictureHeight"`
	FilmHDR          string   `json:"filmHdr,omitempty"`
	ShownRange       string   `json:"shownRange,omitempty"`
	RangePreserved   string   `json:"rangePreservation,omitempty"`
	SoundSent        string   `json:"soundSent"`
	SoundCodec       string   `json:"soundCodec,omitempty"`
	SoundChannels    int      `json:"soundChannels,omitempty"`
	Why              []string `json:"why,omitempty"`
	RenditionID      string   `json:"renditionId,omitempty"`
	LengthMs         int64    `json:"lengthMs"`
	SeparateAudio    bool     `json:"separateAudio,omitempty"`
	AudioRenditions  int      `json:"audioRenditions,omitempty"`
	SubtitleTrackCnt int      `json:"subtitleTrackCount,omitempty"`
}

type startupMetrics struct {
	PlayResponseMs int64 `json:"playResponseMs"`
	PlaylistMs     int64 `json:"playlistMs,omitempty"`
	FirstSegmentMs int64 `json:"firstSegmentMs,omitempty"`
	FirstByteMs    int64 `json:"firstByteMs"`
}

type sustainedMetrics struct {
	ElapsedMs          int64   `json:"elapsedMs"`
	FilmDurationMs     int64   `json:"filmDurationMs"`
	DownloadedMs       int64   `json:"downloadedDurationMs"`
	ConsumedMs         int64   `json:"consumedDurationMs"`
	BufferCapSec       float64 `json:"bufferCapSeconds"`
	BitrateEstimated   bool    `json:"bitrateEstimated"`
	DeliveryRatio      float64 `json:"deliveryRatio"`
	EffectiveKbps      float64 `json:"effectiveKbps"`
	BytesFetched       int64   `json:"bytesFetched"`
	SegmentCount       int     `json:"segmentCount"`
	PlaylistFetches    int     `json:"playlistFetches"`
	InitBytes          int64   `json:"initBytes,omitempty"`
	StreamMoves        int     `json:"streamMoves,omitempty"`
	ReportsSent        int     `json:"reportsSent"`
	ReportFailures     int     `json:"reportFailures"`
	AggregateBytes     int64   `json:"aggregateBytes,omitempty"`
	AggregateKbps      float64 `json:"aggregateKbps,omitempty"`
	Concurrency        int     `json:"concurrency,omitempty"`
	MinBufferAheadSec  float64 `json:"minBufferAheadSeconds"`
	LastBufferAheadSec float64 `json:"lastBufferAheadSeconds"`
}

type waitPercentiles struct {
	Count int   `json:"count"`
	P50Ms int64 `json:"p50Ms"`
	P95Ms int64 `json:"p95Ms"`
	P99Ms int64 `json:"p99Ms"`
	MaxMs int64 `json:"maxMs"`
}

type stallMetrics struct {
	Count   int   `json:"count"`
	TotalMs int64 `json:"totalMs"`
	MaxMs   int64 `json:"maxMs"`
}

type seekHop struct {
	Mode            string `json:"mode"`
	TargetMs        int64  `json:"targetMs"`
	LandedMs        int64  `json:"landedMs"`
	LandingErrorMs  int64  `json:"landingErrorMs"`
	LandingVerified bool   `json:"landingVerified"`
	LandingNote     string `json:"landingNote,omitempty"`
	PlayMs          int64  `json:"playMs"`
	FirstByteMs     int64  `json:"firstByteMs"`
	FirstSegMs      int64  `json:"firstSegmentMs"`
	TotalMs         int64  `json:"totalMs"`
	Stalled         bool   `json:"stalled"`
	Delivery        string `json:"delivery"`
	Error           string `json:"error,omitempty"`
	PostSeekSegs    int    `json:"postSeekSegments"`
	PostSeekBytes   int64  `json:"postSeekBytes"`
}

type recoveryMetrics struct {
	Kind                  string    `json:"kind"` // seek or worker-loss
	RecoveryMs            int64     `json:"recoveryMs,omitempty"`
	DroppedSegments       int       `json:"droppedSegments,omitempty"`
	RetriedRequests       int       `json:"retriedRequests"`
	Survived              bool      `json:"survived"`
	DisruptionObserved    bool      `json:"disruptionObserved,omitempty"`
	DisruptionSignal      string    `json:"disruptionSignal,omitempty"`
	PreKillLastSeq        int       `json:"preKillLastSeq,omitempty"`
	PostKillLastSeq       int       `json:"postKillLastSeq,omitempty"`
	PreKillBufferAheadSec float64   `json:"preKillBufferAheadSeconds,omitempty"`
	BeyondPreKillBuffer   bool      `json:"beyondPreKillBuffer,omitempty"`
	KillCommandRan        bool      `json:"killCommandRan,omitempty"`
	KillTimedOut          bool      `json:"killTimedOut,omitempty"`
	KillError             string    `json:"killError,omitempty"`
	WorkerID              string    `json:"workerId,omitempty"`
	ReplacementWorkerID   string    `json:"replacementWorkerId,omitempty"`
	JobID                 string    `json:"jobId,omitempty"`
	ReplacementJobID      string    `json:"replacementJobId,omitempty"`
	SeekHops              []seekHop `json:"seekHops,omitempty"`
	SeekLatencyP50Ms      int64     `json:"seekLatencyP50Ms,omitempty"`
	SeekLatencyP95Ms      int64     `json:"seekLatencyP95Ms,omitempty"`
	SeekLatencyMaxMs      int64     `json:"seekLatencyMaxMs,omitempty"`
}

type subtitleMetrics struct {
	TrackID            string `json:"trackId"`
	Delivery           string `json:"delivery"`
	CacheState         string `json:"cacheState"` // warm-cache, cold, failed
	FirstResponseMs    int64  `json:"firstResponseMs"`
	TimeToReadyMs      int64  `json:"timeToReadyMs"`
	Retries            int    `json:"retries"`
	SubtitlePreparing  int    `json:"subtitlePreparingResponses"`
	UnavailableRetries int    `json:"unavailableResponses"`
	Bytes              int64  `json:"bytes"`
	CueCount           int    `json:"cueCount,omitempty"`
	WindowCount        int    `json:"windowCount,omitempty"`
	FirstPackFetched   bool   `json:"firstPackFetched,omitempty"`
	FirstPackBytes     int64  `json:"firstPackBytes,omitempty"`
	FirstPackEmptyOK   bool   `json:"firstPackEmptyOk,omitempty"`
	FirstPackPreparing int    `json:"firstPackPreparing,omitempty"`
	PopulatedWindow    int    `json:"populatedWindow,omitempty"`
	PopulatedPackBytes int64  `json:"populatedPackBytes,omitempty"`
}

type preparedMetrics struct {
	SeparateAudio          bool   `json:"separateAudio"`
	HardwareVerified       bool   `json:"hardwareMetricsVerified"`
	NoNewVideoEncode       bool   `json:"noNewVideoEncode"`
	InitialRenditionID     string `json:"initialRenditionId,omitempty"`
	SwitchedRenditionID    string `json:"switchedRenditionId,omitempty"`
	ExpectedAudioTrackID   string `json:"expectedAudioTrackId,omitempty"`
	SwitchAttempted        bool   `json:"switchAttempted"`
	SwitchVerified         bool   `json:"switchVerified"`
	VideoContinued         bool   `json:"videoContinuedAfterSwitch"`
	PreSwitchVideoSeq      int    `json:"preSwitchVideoSeq,omitempty"`
	PostSwitchVideoSeq     int    `json:"postSwitchVideoSeq,omitempty"`
	SwitchedSegmentBytes   int64  `json:"switchedSegmentBytes,omitempty"`
	SwitchedSegmentLatency int64  `json:"switchedSegmentLatencyMs,omitempty"`
	DeliveryCheckStatus    int    `json:"deliveryCheckStatus,omitempty"`
	DeliveryAudioTrackID   string `json:"deliveryAudioTrackId,omitempty"`
}

type gpuCPUComparison struct {
	CPUFirstSegmentMs int64    `json:"cpuFirstSegmentMs"`
	GPUFirstSegmentMs int64    `json:"gpuFirstSegmentMs"`
	CPUDeliveryRatio  float64  `json:"cpuDeliveryRatio"`
	GPUDeliveryRatio  float64  `json:"gpuDeliveryRatio"`
	CPUKbps           float64  `json:"cpuEffectiveKbps"`
	GPUKbps           float64  `json:"gpuEffectiveKbps"`
	CPUVMAF           float64  `json:"cpuVmaf,omitempty"`
	GPUVMAF           float64  `json:"gpuVmaf,omitempty"`
	CPUSSIM           float64  `json:"cpuSsim,omitempty"`
	GPUSSIM           float64  `json:"gpuSsim,omitempty"`
	CPUPSNR           float64  `json:"cpuPsnr,omitempty"`
	GPUPSNR           float64  `json:"gpuPsnr,omitempty"`
	GPUWorkerProfiles []string `json:"gpuWorkerProfiles,omitempty"`
	GPUHardwareDelta  int64    `json:"gpuHardwareEncodeDelta"`
	CPUEncodeDelta    int64    `json:"cpuEncodeDelta"`
	TitleLabel        string   `json:"titleLabel,omitempty"`
	VersionID         string   `json:"versionId,omitempty"`
}

type streamResult struct {
	Index            int             `json:"index"`
	TitleLabel       string          `json:"titleLabel"`
	Mode             string          `json:"mode"`
	Delivery         string          `json:"delivery"`
	PictureSent      string          `json:"pictureSent"`
	SoundSent        string          `json:"soundSent"`
	FirstByteMs      int64           `json:"firstByteMs"`
	ElapsedMs        int64           `json:"elapsedMs"`
	BytesFetched     int64           `json:"bytesFetched"`
	SegmentCount     int             `json:"segmentCount"`
	BitrateEstimated bool            `json:"bitrateEstimated"`
	DeliveryRatio    float64         `json:"deliveryRatio"`
	Stalls           stallMetrics    `json:"stalls"`
	Waits            waitPercentiles `json:"waits"`
	Error            string          `json:"error,omitempty"`
	HTTPStatuses     map[string]int  `json:"httpStatuses,omitempty"`
}

// discoveredTitle carries metadata from GET /api/v1/films and GET /api/v1/titles/{id}.
type discoveredTitle struct {
	ID       string
	Name     string
	Label    string // Safe anonymized label for published reports (e.g., title-01).
	Versions []richVersion
}

type richVersion struct {
	ID       string
	State    string
	LengthMs int64
	Picture  *richPicture
	Tracks   []richTrack
}

type richPicture struct {
	Codec  string `json:"codec"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	HDR    string `json:"hdr"`
}

type richTrack struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Codec       string  `json:"codec"`
	Profile     string  `json:"profile,omitempty"`
	Atmos       bool    `json:"atmos,omitempty"`
	Language    *string `json:"language"`
	Channels    *int    `json:"channels"`
	Text        bool    `json:"text"`
	Image       bool    `json:"image"`
	Beside      bool    `json:"beside"`
	Default     bool    `json:"default"`
	DerivedFrom string  `json:"derivedFrom,omitempty"`
}

func (v richVersion) defaultAudio() (richTrack, bool) {
	var first richTrack
	hasFirst := false
	for _, tr := range v.Tracks {
		if tr.Kind != "audio" {
			continue
		}
		if !hasFirst {
			first = tr
			hasFirst = true
		}
		if tr.Default {
			return tr, true
		}
	}
	return first, hasFirst
}

func (v richVersion) audioCount() int {
	n := 0
	for _, tr := range v.Tracks {
		if tr.Kind == "audio" {
			n++
		}
	}
	return n
}

func (v richVersion) hasSubtitle() bool {
	for _, tr := range v.Tracks {
		if tr.Kind == "subtitle" {
			return true
		}
	}
	return false
}

func (v richVersion) firstSubtitle(preferText bool) (richTrack, bool) {
	var fallback richTrack
	hasFallback := false
	for _, tr := range v.Tracks {
		if tr.Kind != "subtitle" {
			continue
		}
		if !hasFallback {
			fallback = tr
			hasFallback = true
		}
		if preferText && tr.Text && !tr.Beside && tr.DerivedFrom == "" {
			return tr, true
		}
		if !preferText && tr.Image && !tr.Beside {
			return tr, true
		}
	}
	return fallback, hasFallback
}

// runBenchmark executes the selected benchmark scenarios and writes benchmark.json + benchmark.md.
func runBenchmark(ctx context.Context, opt benchmarkOptions) error {
	opt.defaults()
	if err := opt.validate(); err != nil {
		return err
	}
	api := newClient(opt.Target)
	api.RequestTimeout = opt.RequestTimeout
	api.HTTP = &http.Client{
		Timeout:       opt.RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Populate contract version from GET /api when published; default to v1.
	if idGot, idErr := api.Send(ctx, http.MethodGet, "/api", "", nil); idErr == nil && idGot.Status == http.StatusOK {
		var ident struct {
			Versions []string `json:"versions"`
			Version  string   `json:"version"`
		}
		if json.Unmarshal(idGot.Body, &ident) == nil {
			if ident.Version != "" {
				api.Version = ident.Version
			} else if len(ident.Versions) > 0 && ident.Versions[len(ident.Versions)-1] != "" {
				api.Version = ident.Versions[len(ident.Versions)-1]
			}
		}
	}
	if vocab, err := readRefusals(ctx, opt.Target); err == nil {
		refusalVocabulary = vocab
	} else {
		return fmt.Errorf("reading target contract: %w", err)
	}

	signInCtx, cancelSignIn := context.WithTimeout(ctx, opt.SignInWait)
	token, err := api.EnsureToken(signInCtx, opt.TokenFile, opt.ApproverFile, "Pilot Benchmark")
	cancelSignIn()
	if err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	tokens := []string{token}
	for i, path := range opt.ExtraTokenFiles {
		extraCtx, cancelExtra := context.WithTimeout(ctx, opt.SignInWait)
		extraTok, err := api.EnsureToken(extraCtx, path, opt.ApproverFile, fmt.Sprintf("Pilot Benchmark %d", i+2))
		cancelExtra()
		if err != nil {
			return fmt.Errorf("signing in extra token %d: %w", i+2, err)
		}
		tokens = append(tokens, extraTok)
	}

	wantedTitles, onlyWanted := explicitTitlesFor(opt)
	library, err := discoverBenchmarkLibrary(ctx, api, token, wantedTitles, onlyWanted)
	if err != nil {
		return fmt.Errorf("discovering deployment library: %w", err)
	}

	hasVMAF, vmafNote := detectLibVMAF(ctx)
	startedAt := time.Now().UTC()
	rep := benchmarkReport{
		TargetNetwork:   networkClass(opt.Target),
		StartedAt:       startedAt.Format(time.RFC3339),
		CommitSHA:       opt.CommitSHA,
		HardwareNote:    opt.HardwareNote,
		ClientRuntime:   fmt.Sprintf("go-http/%s (%s/%s)", runtime.Version(), runtime.GOOS, runtime.GOARCH),
		SustainDuration: opt.SustainDuration.String(),
		LibVMAFAvail:    hasVMAF,
		QualityNote:     vmafNote,
	}

	runner := &benchmarkRunner{
		opt:     opt,
		api:     api,
		tokens:  tokens,
		library: library,
		hasVMAF: hasVMAF,
		httpClient: &http.Client{
			Timeout:       opt.RequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}

	for _, name := range opt.Scenarios {
		res := runner.runScenario(ctx, name)
		rep.Scenarios = append(rep.Scenarios, res)
		switch res.Status {
		case benchPass:
			rep.Summary.Passed++
		case benchFail:
			rep.Summary.Failed++
		case benchNotAvailable:
			rep.Summary.NotAvailable++
		case benchSkipped:
			rep.Summary.Skipped++
		}
		rep.Summary.Total++
		fmt.Printf("[%s] %s", res.Name, res.Status)
		if res.Reason != "" {
			fmt.Printf(" (%s)", res.Reason)
		}
		fmt.Println()
	}

	rep.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	if err := rep.write(opt.Out); err != nil {
		return err
	}
	fmt.Printf("Wrote %s/benchmark.json and %s/benchmark.md.\n", opt.Out, opt.Out)
	if rep.Summary.Failed > 0 {
		return fmt.Errorf("benchmark completed with %d failed scenario(s)", rep.Summary.Failed)
	}
	if opt.RequireAllMeasured && (rep.Summary.Skipped > 0 || rep.Summary.NotAvailable > 0) {
		return fmt.Errorf("benchmark had %d skipped and %d not-available scenario(s) with --require-all-measured", rep.Summary.Skipped, rep.Summary.NotAvailable)
	}
	return nil
}

func explicitTitlesFor(opt benchmarkOptions) (map[string]bool, bool) {
	wanted := map[string]bool{}
	allExplicit := true
	add := func(raw string) {
		sel := parseTitleSelector(raw)
		if sel.Title == "" {
			allExplicit = false
			return
		}
		wanted[sel.Title] = true
	}
	for _, sc := range opt.Scenarios {
		switch sc {
		case "direct-play":
			add(opt.DirectTitle)
		case "remux":
			add(opt.RemuxTitle)
		case "audio-convert":
			add(opt.AudioConvertTitle)
		case "cpu-transcode":
			add(opt.CPUTranscodeTitle)
		case "gpu-transcode":
			if opt.GPUTranscodeTitle != "" {
				add(opt.GPUTranscodeTitle)
			} else {
				add(opt.CPUTranscodeTitle)
			}
		case "prepared":
			add(opt.PreparedTitle)
		case "seek":
			add(opt.SeekTitle)
		case "worker-loss":
			add(opt.WorkerLossTitle)
		case "cold-subtitle":
			add(opt.ColdSubtitleTitle)
		case "concurrent":
			if len(opt.ConcurrentTitles) == 0 {
				allExplicit = false
			} else {
				for _, raw := range opt.ConcurrentTitles {
					add(raw)
				}
			}
		}
	}
	return wanted, allExplicit
}

func discoverBenchmarkLibrary(ctx context.Context, api *client, token string, wanted map[string]bool, onlyWanted bool) ([]discoveredTitle, error) {
	films, err := api.Films(ctx, token)
	if err != nil {
		return nil, err
	}
	sort.Slice(films, func(i, j int) bool {
		if films[i].Name != films[j].Name {
			return films[i].Name < films[j].Name
		}
		return films[i].ID < films[j].ID
	})
	out := make([]discoveredTitle, 0, len(films))
	for i, film := range films {
		if onlyWanted && !wanted[film.Name] && !wanted[film.ID] {
			continue
		}
		path := strings.ReplaceAll("/api/"+apiVersion(api)+"/titles/{titleId}", "{titleId}", film.ID)
		got, err := api.Send(ctx, http.MethodGet, path, token, nil)
		if err != nil {
			return nil, fmt.Errorf("reading title %d: %w", i+1, err)
		}
		if got.Status != http.StatusOK {
			continue
		}
		var detail struct {
			Versions []struct {
				ID       string       `json:"id"`
				State    string       `json:"state"`
				LengthMs *int64       `json:"lengthMs"`
				Picture  *richPicture `json:"picture"`
				Tracks   []richTrack  `json:"tracks"`
			} `json:"versions"`
		}
		if err := json.Unmarshal(got.Body, &detail); err != nil {
			return nil, fmt.Errorf("decoding title %d: %w", i+1, err)
		}
		dt := discoveredTitle{
			ID:    film.ID,
			Name:  film.Name,
			Label: fmt.Sprintf("title-%02d", i+1),
		}
		for _, v := range detail.Versions {
			if v.State != "" && v.State != "ready" {
				continue
			}
			rv := richVersion{
				ID:      v.ID,
				State:   v.State,
				Picture: v.Picture,
				Tracks:  v.Tracks,
			}
			if v.LengthMs != nil {
				rv.LengthMs = *v.LengthMs
			}
			dt.Versions = append(dt.Versions, rv)
		}
		if len(dt.Versions) > 0 {
			out = append(out, dt)
		}
	}
	return out, nil
}

func (rep benchmarkReport) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "benchmark.json"), append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "benchmark.md"), []byte(rep.markdown()), 0o644)
}

func (rep benchmarkReport) markdown() string {
	var b strings.Builder
	b.WriteString("# Server-side playback benchmark\n\n")
	fmt.Fprintf(&b, "- Target network: `%s`\n", rep.TargetNetwork)
	fmt.Fprintf(&b, "- Started: `%s` | Finished: `%s`\n", rep.StartedAt, rep.FinishedAt)
	if rep.CommitSHA != "" {
		fmt.Fprintf(&b, "- Commit SHA: `%s`\n", rep.CommitSHA)
	}
	if rep.HardwareNote != "" {
		fmt.Fprintf(&b, "- Hardware: %s\n", rep.HardwareNote)
	}
	fmt.Fprintf(&b, "- Consumer: `%s` | Sustain window: `%s` | libvmaf: `%v`\n", rep.ClientRuntime, rep.SustainDuration, rep.LibVMAFAvail)
	if rep.QualityNote != "" {
		fmt.Fprintf(&b, "- Picture quality note: %s\n", rep.QualityNote)
	}
	fmt.Fprintf(&b, "- Summary: **%d passed**, **%d failed**, **%d not-available**, **%d skipped** (total %d)\n\n",
		rep.Summary.Passed, rep.Summary.Failed, rep.Summary.NotAvailable, rep.Summary.Skipped, rep.Summary.Total)

	b.WriteString("| Scenario | Status | Title | Delivery / How | Play (ms) | First media (ms) | Ratio | Wait p50/p95/p99/max (ms) | Stalls | Notes / Reason |\n")
	b.WriteString("|---|---|---|---|---:|---:|---:|---|---|---|\n")
	for _, s := range rep.Scenarios {
		how := "-"
		if s.Playback != nil {
			how = fmt.Sprintf("%s (%s/%s)", s.Playback.Delivery, s.Playback.PictureSent, s.Playback.SoundSent)
		}
		playMs := "-"
		firstMs := "-"
		if s.Startup != nil {
			playMs = fmt.Sprintf("%d", s.Startup.PlayResponseMs)
			if s.Startup.FirstSegmentMs > 0 {
				firstMs = fmt.Sprintf("%d", s.Startup.FirstSegmentMs)
			} else {
				firstMs = fmt.Sprintf("%d", s.Startup.FirstByteMs)
			}
		}
		ratio := "-"
		if s.Sustained != nil && s.Sustained.ElapsedMs > 0 {
			ratio = fmt.Sprintf("%.2fx", s.Sustained.DeliveryRatio)
		}
		waits := "-"
		if s.Waits != nil && s.Waits.Count > 0 {
			waits = fmt.Sprintf("%d/%d/%d/%d", s.Waits.P50Ms, s.Waits.P95Ms, s.Waits.P99Ms, s.Waits.MaxMs)
		}
		stalls := "-"
		if s.Stalls != nil {
			stalls = fmt.Sprintf("%d (%dms)", s.Stalls.Count, s.Stalls.TotalMs)
		}
		note := s.Reason
		if note == "" && len(s.Notes) > 0 {
			note = strings.Join(s.Notes, "; ")
		}
		if note == "" {
			note = "-"
		}
		label := s.TitleLabel
		if label == "" {
			label = "-"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			s.Name, s.Status, label, how, playMs, firstMs, ratio, waits, stalls, note)
	}

	b.WriteString("\n## Scenario details\n\n")
	for _, s := range rep.Scenarios {
		fmt.Fprintf(&b, "### %s (`%s`)\n\n", s.Name, s.Status)
		if s.Reason != "" {
			fmt.Fprintf(&b, "- Reason: %s\n", s.Reason)
		}
		if s.Playback != nil {
			fmt.Fprintf(&b, "- Playback: delivery=`%s`, how.as=`%s`, picture=`%s %s %dx%d`",
				s.Playback.Delivery, s.Playback.HowAs, s.Playback.PictureSent,
				s.Playback.PictureCodec, s.Playback.PictureWidth, s.Playback.PictureHeight)
			if s.Playback.RangePreserved != "" {
				fmt.Fprintf(&b, " (hdr=`%s`, shown=`%s`, preservation=`%s`)",
					s.Playback.FilmHDR, s.Playback.ShownRange, s.Playback.RangePreserved)
			}
			fmt.Fprintf(&b, ", sound=`%s %s %dch`\n", s.Playback.SoundSent, s.Playback.SoundCodec, s.Playback.SoundChannels)
		}
		if s.Sustained != nil {
			fmt.Fprintf(&b, "- Sustained: elapsed=%dms, film=%dms, ratio=%.2fx, bitrate=%.1f kbps, segments=%d, bytes=%d, reports=%d (fail=%d)\n",
				s.Sustained.ElapsedMs, s.Sustained.FilmDurationMs, s.Sustained.DeliveryRatio,
				s.Sustained.EffectiveKbps, s.Sustained.SegmentCount, s.Sustained.BytesFetched,
				s.Sustained.ReportsSent, s.Sustained.ReportFailures)
		}
		if s.Subtitle != nil {
			fmt.Fprintf(&b, "- Subtitle: track=`%s`, delivery=`%s`, cache=`%s`, first=%dms, ready=%dms, retries=%d (`subtitle-preparing`=%d, `unavailable`=%d), bytes=%d, cues=%d\n",
				s.Subtitle.TrackID, s.Subtitle.Delivery, s.Subtitle.CacheState,
				s.Subtitle.FirstResponseMs, s.Subtitle.TimeToReadyMs, s.Subtitle.Retries,
				s.Subtitle.SubtitlePreparing, s.Subtitle.UnavailableRetries, s.Subtitle.Bytes, s.Subtitle.CueCount)
		}
		if s.Prepared != nil {
			fmt.Fprintf(&b, "- Prepared: separateAudio=%v, switchAttempted=%v, switchVerified=%v, initial=`%s`, switched=`%s`\n",
				s.Prepared.SeparateAudio, s.Prepared.SwitchAttempted, s.Prepared.SwitchVerified,
				s.Prepared.InitialRenditionID, s.Prepared.SwitchedRenditionID)
		}
		if s.Recovery != nil {
			fmt.Fprintf(&b, "- Recovery (`%s`): survived=%v, recoveryMs=%d, dropped=%d, retried=%d\n",
				s.Recovery.Kind, s.Recovery.Survived, s.Recovery.RecoveryMs,
				s.Recovery.DroppedSegments, s.Recovery.RetriedRequests)
		}
		if s.Quality != nil {
			if s.Quality.Probe != nil {
				fmt.Fprintf(&b, "- Media probe: codec=`%s`, %dx%d, pix_fmt=`%s` (%d-bit), color=`%s/%s/%s`, bitrate=%d bps\n",
					s.Quality.Probe.Codec, s.Quality.Probe.Width, s.Quality.Probe.Height,
					s.Quality.Probe.PixFmt, s.Quality.Probe.BitDepth, s.Quality.Probe.ColorSpace, s.Quality.Probe.ColorTransfer,
					s.Quality.Probe.ColorPrimaries, s.Quality.Probe.BitRateBps)
			}
			if s.Quality.HDRCheck != nil {
				fmt.Fprintf(&b, "- HDR preservation: expected=`%s`, actual=`%s`, passed=%v",
					s.Quality.HDRCheck.ExpectedRange, s.Quality.HDRCheck.ActualRange, s.Quality.HDRCheck.Passed)
				if len(s.Quality.HDRCheck.Mismatches) > 0 {
					fmt.Fprintf(&b, " (%s)", strings.Join(s.Quality.HDRCheck.Mismatches, "; "))
				}
				b.WriteString("\n")
			}
			if s.Quality.Measured {
				vmafText := "unavailable"
				if s.Quality.VMAF != nil {
					vmafText = fmt.Sprintf("%.2f", *s.Quality.VMAF)
				}
				fmt.Fprintf(&b, "- Picture quality (%ds window, frames=%d, ref=%d, dist=%d, toneMappedRef=%v): SSIM=%.4f, PSNR=%.2f dB, VMAF=%s\n",
					s.Quality.WindowSeconds, s.Quality.FramesCompared, s.Quality.RefFrames, s.Quality.DistFrames,
					s.Quality.ToneMappedReference, s.Quality.SSIM, s.Quality.PSNR, vmafText)
			} else if s.Quality.Note != "" {
				fmt.Fprintf(&b, "- Picture quality note: %s\n", s.Quality.Note)
			}
		}
		if s.Comparison != nil {
			fmt.Fprintf(&b, "- GPU vs CPU: CPU firstSeg=%dms (%.2fx) vs GPU firstSeg=%dms (%.2fx), vaapiEncDelta=%d\n",
				s.Comparison.CPUFirstSegmentMs, s.Comparison.CPUDeliveryRatio,
				s.Comparison.GPUFirstSegmentMs, s.Comparison.GPUDeliveryRatio,
				s.Comparison.GPUHardwareDelta)
		}
		if s.Resources != nil && len(s.Resources.Endpoints) > 0 {
			fmt.Fprintf(&b, "- Resources: CPU delta=%.2fs, memPeak=%d bytes, activeJobsDuring=%d, stallsDelta=%d, refusalsDelta=%d, storeBytes=%d, cpuEncDelta=%d, vaapiEncDelta=%d\n",
				s.Resources.CPUSecondsDelta, s.Resources.MemoryPeakBytes, s.Resources.ActiveJobsDuring,
				s.Resources.SegmentStallsDelta, s.Resources.RefusalsDelta, s.Resources.StoreBytesAfter,
				s.Resources.CPUEncodeDelta, s.Resources.VAAPIEncodeDelta)
			if len(s.Resources.ScrapeErrors) > 0 {
				fmt.Fprintf(&b, "- Scrape errors: %s\n", strings.Join(s.Resources.ScrapeErrors, "; "))
			}
		}
		if s.Resources != nil {
			for _, pair := range []struct {
				label string
				snap  *resourceSnapshot
			}{{"before", s.Resources.Before}, {"during", s.Resources.During}, {"after", s.Resources.After}} {
				if pair.snap == nil {
					continue
				}
				if pair.snap.CommandOut != "" {
					fmt.Fprintf(&b, "- Resource command (%s): `%s`\n", pair.label, strings.ReplaceAll(pair.snap.CommandOut, "\n", " | "))
				}
				if pair.snap.CommandErr != "" {
					fmt.Fprintf(&b, "- Resource command error (%s): %s\n", pair.label, pair.snap.CommandErr)
				}
			}
		}
		if len(s.Assertions) > 0 {
			b.WriteString("- Assertions:\n")
			for _, a := range s.Assertions {
				mark := "PASS"
				if !a.Passed {
					mark = "FAIL"
				}
				fmt.Fprintf(&b, "  - [%s] %s: %s\n", mark, a.Check, a.Detail)
			}
		}
		if len(s.HTTPStatuses) > 0 {
			keys := sortedStatusKeys(s.HTTPStatuses)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%d", k, s.HTTPStatuses[k]))
			}
			fmt.Fprintf(&b, "- HTTP statuses: %s\n", strings.Join(parts, ", "))
		}
		b.WriteString("\n")
	}

	b.WriteString("Values above are direct measurements from the published v1 playback contract. Skipped and not-available scenarios are never counted as passing.\n")
	return b.String()
}
