// The caps command: measures viewer-chosen bitrate limits (maxBitrate),
// mid-playback bandwidth drops, and the server work a limit causes (jobs,
// unique specs, copy vs re-encode, CPU, stored bytes, object-store traffic).
// All traffic passes through a local reverse proxy that counts exact media
// bytes per phase and enforces deterministic downstream bandwidth throttling
// without kernel privileges.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jellyscale/tools/internal/probeclient"
)

type capsOptions struct {
	Target          string
	TokenFile       string
	ApproverFile    string
	ExtraTokenFiles []string
	Out             string
	Titles          []string
	Caps            []int64
	MultiCaps       []int64
	DeviceProfile   string
	Hold            time.Duration
	SeekAt          time.Duration
	DropAfter       time.Duration
	DropKbps        int64
	DropHold        time.Duration
	DropRecover     time.Duration
	Logs            []string
	MadeDir         string
	StorageProxyURL string
	WorkerCPU       string
	Timeout         time.Duration
	SignInWait      time.Duration
	BrowserDir      string
	HLSPath         string
}

func (set *capsOptions) defaults() {
	if len(set.Caps) == 0 {
		set.Caps = []int64{0, 8_000_000, 4_000_000, 2_000_000, 1_000_000}
	}
	if set.DeviceProfile == "" {
		set.DeviceProfile = "phone"
	}
	if set.Hold == 0 {
		set.Hold = 25 * time.Second
	}
	if set.DropHold == 0 {
		set.DropHold = 25 * time.Second
	}
	if set.Timeout == 0 {
		set.Timeout = 120 * time.Second
	}
	if set.SignInWait == 0 {
		set.SignInWait = 10 * time.Minute
	}
	if set.HLSPath == "" {
		set.HLSPath = filepath.Join(set.BrowserDir, "node_modules", "hls.js", "dist", "hls.min.js")
	}
}

func (set capsOptions) validate() error {
	if set.Target == "" {
		return fmt.Errorf("give --target URL, the deployment to measure")
	}
	if set.TokenFile == "" {
		return fmt.Errorf("give --token-file FILE, outside the repository, for the TV credential")
	}
	if repoPath(set.TokenFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", set.TokenFile)
	}
	if set.ApproverFile != "" && repoPath(set.ApproverFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", set.ApproverFile)
	}
	for _, extra := range set.ExtraTokenFiles {
		if repoPath(extra) {
			return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", extra)
		}
	}
	if set.Out == "" {
		return fmt.Errorf("give --out DIR for caps-results.json and caps-summary.md")
	}
	if len(set.Titles) == 0 {
		return fmt.Errorf("give --titles NAME[,NAME...] to measure")
	}
	if set.DeviceProfile != "phone" && set.DeviceProfile != "4k-hdr" {
		return fmt.Errorf("--device-profile is %q, want phone or 4k-hdr", set.DeviceProfile)
	}
	if set.Hold <= 0 || set.Timeout <= 0 || set.DropHold <= 0 {
		return fmt.Errorf("--hold, --drop-hold, and --timeout must be positive")
	}
	if set.DropAfter < 0 || set.DropRecover < 0 || set.SeekAt < 0 {
		return fmt.Errorf("--drop-after, --drop-recover-after, and --seek-at cannot be negative")
	}
	if set.DropAfter > 0 && set.DropKbps <= 0 {
		return fmt.Errorf("--drop-after requires a positive --drop-kbps")
	}
	for _, capBps := range set.Caps {
		if capBps < 0 {
			return fmt.Errorf("--caps values cannot be negative: %d", capBps)
		}
	}
	for _, capBps := range set.MultiCaps {
		if capBps < 0 {
			return fmt.Errorf("--multi-caps values cannot be negative: %d", capBps)
		}
	}
	if len(set.MultiCaps) > 0 && len(set.MultiCaps) > 1+len(set.ExtraTokenFiles) {
		return fmt.Errorf("--multi-caps has %d viewers but only %d token file(s); pass --extra-token-files for the remaining viewers", len(set.MultiCaps), 1+len(set.ExtraTokenFiles))
	}
	return nil
}

func parseCapsList(text string) ([]int64, error) {
	var caps []int64
	for _, part := range splitComma(text) {
		val, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a bitrate in bps: %w", part, err)
		}
		if val < 0 {
			return nil, fmt.Errorf("bitrate %d cannot be negative", val)
		}
		caps = append(caps, val)
	}
	return caps, nil
}

func capsCmd(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("caps", flag.ContinueOnError)
	var set capsOptions
	var titlesText, capsText, multiText, extraText string
	var logs stringList
	flags.StringVar(&set.Target, "target", "", "the deployment's address, e.g. http://localhost:8420")
	flags.StringVar(&set.TokenFile, "token-file", "", "the TV credential's file, outside the repository (required)")
	flags.StringVar(&set.ApproverFile, "approver-token-file", "", "a phone credential file that approves the TV codes itself")
	flags.StringVar(&extraText, "extra-token-files", "", "more TV credential files, comma-separated, for concurrent --multi-caps viewers")
	flags.StringVar(&set.Out, "out", "", "the folder for caps-results.json and caps-summary.md (required)")
	flags.StringVar(&titlesText, "titles", "", "film names to measure, comma-separated (required)")
	flags.StringVar(&capsText, "caps", "", "maxBitrate values in bps, comma-separated; 0 is uncapped (default: 0,8000000,4000000,2000000,1000000)")
	flags.StringVar(&multiText, "multi-caps", "", "optional concurrent multi-viewer caps in bps on the first title, comma-separated")
	flags.StringVar(&set.DeviceProfile, "device-profile", "phone", "client device statement: phone or 4k-hdr")
	flags.DurationVar(&set.Hold, "hold", 25*time.Second, "how long each cap trial plays before stopping")
	flags.DurationVar(&set.SeekAt, "seek-at", 0, "optional forward seek offset during playback to measure seek recovery")
	flags.DurationVar(&set.DropAfter, "drop-after", 0, "throttle media downloads after this duration of playback (0 disables drop trial)")
	flags.Int64Var(&set.DropKbps, "drop-kbps", 1500, "throttled downstream media bandwidth in kbps during bandwidth drop")
	flags.DurationVar(&set.DropHold, "drop-hold", 25*time.Second, "how long to continue playing after the bandwidth drop")
	flags.DurationVar(&set.DropRecover, "drop-recover-after", 0, "optional duration after drop before lifting throttle to measure recovery")
	flags.Var(&logs, "log", "a server log file; may be given more than once")
	flags.StringVar(&set.MadeDir, "made-dir", "", "optional disk made-output folder for stored byte delta per trial")
	flags.StringVar(&set.StorageProxyURL, "storage-proxy-url", "", "optional counting proxy /__counts__ URL for object-store deltas")
	flags.StringVar(&set.WorkerCPU, "worker-cpu", "", "cores each worker may use, published beside the measurements")
	flags.DurationVar(&set.Timeout, "timeout", 120*time.Second, "upper bound for one trial")
	flags.DurationVar(&set.SignInWait, "sign-in-wait", 10*time.Minute, "how long to wait for a TV code to be approved")
	flags.StringVar(&set.BrowserDir, "browser-dir", "test/browser", "the browser tier's folder, whose node_modules drive the reference player")
	flags.StringVar(&set.HLSPath, "hls-js", "", "hls.js itself (default: under --browser-dir)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("caps takes no words: %v", flags.Args())
	}
	set.Logs = logs
	set.Titles = splitComma(titlesText)
	if capsText != "" {
		parsed, err := parseCapsList(capsText)
		if err != nil {
			return fmt.Errorf("--caps: %w", err)
		}
		set.Caps = parsed
	}
	if multiText != "" {
		parsed, err := parseCapsList(multiText)
		if err != nil {
			return fmt.Errorf("--multi-caps: %w", err)
		}
		set.MultiCaps = parsed
	}
	if extraText != "" {
		set.ExtraTokenFiles = splitComma(extraText)
	}
	return runCaps(ctx, set)
}

// storageTally matches the counting proxy's per-method counters.
type storageTally struct {
	Requests int64 `json:"requests"`
	Up       int64 `json:"uploadedBodyBytes"`
	Down     int64 `json:"downloadedBodyBytes"`
}

// capServerMetrics captures server-side deltas across one trial.
type capServerMetrics struct {
	WorkerCPUSec     *float64                `json:"workerCpuSeconds,omitempty"`
	JobsQueued       int                     `json:"jobsQueued"`
	JobsJoined       int                     `json:"jobsJoined"`
	JobsStarted      int                     `json:"jobsStarted"`
	JobsCopy         int                     `json:"jobsCopy"`
	JobsReencode     int                     `json:"jobsReencode"`
	UniqueSpecs      int                     `json:"uniqueSpecs"`
	OutputVersions   []string                `json:"outputVersions,omitempty"`
	BehindWarnings   int                     `json:"behindWarnings"`
	RefusalsLogged   int                     `json:"refusalsLogged"`
	RefusalCauses    []string                `json:"refusalCauses,omitempty"`
	MadeBytesDelta   *int64                  `json:"madeBytesDelta,omitempty"`
	StorageDelta     map[string]storageTally `json:"storageDelta,omitempty"`
	WorkerCapacities []workerCapacity        `json:"workerCapacities,omitempty"`
}

// capDeliverySummary captures what Play promised in how/picture/sound.
type capDeliverySummary struct {
	Delivery          string   `json:"delivery,omitempty"`
	HowAs             string   `json:"howAs,omitempty"`
	Why               []string `json:"why,omitempty"`
	PictureCodec      string   `json:"pictureCodec,omitempty"`
	PictureWidth      int      `json:"pictureWidth,omitempty"`
	PictureHeight     int      `json:"pictureHeight,omitempty"`
	PictureRange      string   `json:"pictureRange,omitempty"`
	RangePreservation string   `json:"rangePreservation,omitempty"`
	SoundCodec        string   `json:"soundCodec,omitempty"`
	SoundChannels     int      `json:"soundChannels,omitempty"`
	RenditionID       string   `json:"renditionId,omitempty"`
	RenditionBitrate  int64    `json:"renditionBitrate,omitempty"`
}

// capTrialResult is the complete measurement of one cap, drop, or viewer run.
type capTrialResult struct {
	Kind                      string             `json:"kind"` // cap, bandwidth-drop, multi-viewer
	Title                     string             `json:"title"`
	MaxBitrateBps             int64              `json:"maxBitrateBps"`
	DropKbps                  int64              `json:"dropKbps,omitempty"`
	Status                    string             `json:"status"` // ok, refused, error
	RefusalReason             string             `json:"refusalReason,omitempty"`
	RefusalAction             string             `json:"refusalAction,omitempty"`
	HTTPStatus                int                `json:"httpStatus,omitempty"`
	PlaybackID                string             `json:"playbackId,omitempty"`
	Delivered                 capDeliverySummary `json:"delivered,omitempty"`
	PlayResponseMs            *int64             `json:"playResponseMs,omitempty"`
	FirstSegmentMs            *int64             `json:"firstSegmentMs,omitempty"`
	FirstFrameMs              *int64             `json:"firstFrameMs,omitempty"`
	SeekMs                    *int64             `json:"seekMs,omitempty"`
	PlayedFilmS               float64            `json:"playedFilmS"`
	StallCount                int                `json:"stallCount"`
	StallTotalMs              int64              `json:"stallTotalMs"`
	MaxStallMs                int64              `json:"maxStallMs"`
	StallsBeforeDrop          int                `json:"stallsBeforeDrop,omitempty"`
	StallsDuringDrop          int                `json:"stallsDuringDrop,omitempty"`
	StallDuringDropMs         int64              `json:"stallDuringDropMs,omitempty"`
	StallsAfterRecov          int                `json:"stallsAfterRecovery,omitempty"`
	RecoveryAfterUnthrottleMs *int64             `json:"recoveryAfterUnthrottleMs,omitempty"`
	BufferAheadAtDropS        *float64           `json:"bufferAheadAtDropS,omitempty"`
	MinBufferAheadS           *float64           `json:"minBufferAheadS,omitempty"`
	MediaBytes                int64              `json:"mediaBytes"`
	MediaRequests             int64              `json:"mediaRequests"`
	EffectiveKbps             float64            `json:"effectiveKbps"`
	BytesInitial              int64              `json:"bytesInitial,omitempty"`
	BytesThrottled            int64              `json:"bytesThrottled,omitempty"`
	BytesRecovered            int64              `json:"bytesRecovered,omitempty"`
	HLSStallEvents            int                `json:"hlsStallEvents"`
	HLSFatalErrors            []string           `json:"hlsFatalErrors,omitempty"`
	HLSNonFatalErrors         []string           `json:"hlsNonFatalErrors,omitempty"`
	Error                     string             `json:"error,omitempty"`
	Server                    capServerMetrics   `json:"server"`
}

type capMultiRun struct {
	Title   string           `json:"title"`
	CapsBps []int64          `json:"capsBps"`
	Viewers []capTrialResult `json:"viewers"`
	Server  capServerMetrics `json:"server"`
}

type capsReport struct {
	TargetNetwork      string           `json:"targetNetwork"`
	StartedAt          string           `json:"startedAt"`
	Evidence           string           `json:"evidence"`
	DeviceProfile      string           `json:"deviceProfile"`
	WorkerCPU          string           `json:"workerCpu"`
	MinimumMaxBitrate  *int64           `json:"minimumMaxBitrate,omitempty"`
	HoldMs             int64            `json:"holdMs"`
	SeekAtMs           int64            `json:"seekAtMs,omitempty"`
	DropAfterMs        int64            `json:"dropAfterMs,omitempty"`
	DropKbps           int64            `json:"dropKbps,omitempty"`
	DropHoldMs         int64            `json:"dropHoldMs,omitempty"`
	DropRecoverAfterMs int64            `json:"dropRecoverAfterMs,omitempty"`
	Trials             []capTrialResult `json:"trials"`
	MultiViewer        []capMultiRun    `json:"multiViewer,omitempty"`
}

func (rep capsReport) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "caps-results.json"), append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "caps-summary.md"), []byte(rep.markdown()), 0o644)
}

func (rep capsReport) markdown() string {
	var out strings.Builder
	out.WriteString("# Bandwidth drop and viewer cap baseline\n\n")
	fmt.Fprintf(&out, "Target network: %s. Started: %s. Device profile: %s. Worker CPU: %s.\n", rep.TargetNetwork, rep.StartedAt, rep.DeviceProfile, rep.WorkerCPU)
	if rep.MinimumMaxBitrate != nil {
		fmt.Fprintf(&out, "Server minimum `maxBitrate`: %d bps.\n", *rep.MinimumMaxBitrate)
	}
	fmt.Fprintf(&out, "\nEvery browser timing here is %s.\n\n", rep.Evidence)
	out.WriteString("| Kind | Title | Cap (bps) | Status | Delivery / How | Picture | Sound | First frame | First seg | Seek | Played | Stalls (ms) | Media MB | Eff kbps | Jobs (Q/J/C/R) | Specs | CPU-s | Made MB |\n")
	out.WriteString("|---|---|---:|---|---|---|---|---:|---:|---:|---:|---|---:|---:|---|---:|---:|---:|\n")
	for _, t := range rep.Trials {
		capStr := "uncapped"
		if t.MaxBitrateBps > 0 {
			capStr = fmt.Sprint(t.MaxBitrateBps)
		}
		status := t.Status
		if t.RefusalReason != "" {
			status = "refused:" + t.RefusalReason
		}
		pic := "-"
		if t.Delivered.PictureWidth > 0 {
			pic = fmt.Sprintf("%s %dx%d %s", t.Delivered.PictureCodec, t.Delivered.PictureWidth, t.Delivered.PictureHeight, t.Delivered.PictureRange)
		}
		snd := "-"
		if t.Delivered.SoundCodec != "" {
			snd = fmt.Sprintf("%s %dch", t.Delivered.SoundCodec, t.Delivered.SoundChannels)
		}
		how := "-"
		if t.Delivered.Delivery != "" {
			how = t.Delivered.Delivery + "/" + t.Delivered.HowAs
		}
		cpuStr := "-"
		if t.Server.WorkerCPUSec != nil {
			cpuStr = fmt.Sprintf("%.1f", *t.Server.WorkerCPUSec)
		}
		madeStr := "-"
		if t.Server.MadeBytesDelta != nil {
			madeStr = fmt.Sprintf("%.1f", float64(*t.Server.MadeBytesDelta)/1e6)
		}
		fmt.Fprintf(&out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %.1fs | %d (%d) | %.1f | %.0f | %d/%d/%d/%d | %d | %s | %s |\n",
			t.Kind, t.Title, capStr, status, how, pic, snd,
			millisecondsOf(t.FirstFrameMs), millisecondsOf(t.FirstSegmentMs), millisecondsOf(t.SeekMs),
			t.PlayedFilmS, t.StallCount, t.StallTotalMs,
			float64(t.MediaBytes)/1e6, t.EffectiveKbps,
			t.Server.JobsQueued, t.Server.JobsJoined, t.Server.JobsCopy, t.Server.JobsReencode,
			t.Server.UniqueSpecs, cpuStr, madeStr)
	}
	for _, mv := range rep.MultiViewer {
		fmt.Fprintf(&out, "\n## Concurrent multi-viewer caps (%s)\n\n", mv.Title)
		fmt.Fprintf(&out, "Aggregate server work: jobs queued=%d joined=%d started=%d (copy=%d reencode=%d), uniqueSpecs=%d",
			mv.Server.JobsQueued, mv.Server.JobsJoined, mv.Server.JobsStarted, mv.Server.JobsCopy, mv.Server.JobsReencode, mv.Server.UniqueSpecs)
		if mv.Server.WorkerCPUSec != nil {
			fmt.Fprintf(&out, ", CPU=%.1fs", *mv.Server.WorkerCPUSec)
		}
		if mv.Server.MadeBytesDelta != nil {
			fmt.Fprintf(&out, ", made=%.1f MB", float64(*mv.Server.MadeBytesDelta)/1e6)
		}
		out.WriteString("\n\n| Cap (bps) | Status | Delivery / How | Picture | First frame | Stalls (ms) | Eff kbps |\n")
		out.WriteString("|---:|---|---|---|---:|---|---:|\n")
		for _, v := range mv.Viewers {
			capStr := "uncapped"
			if v.MaxBitrateBps > 0 {
				capStr = fmt.Sprint(v.MaxBitrateBps)
			}
			pic := "-"
			if v.Delivered.PictureWidth > 0 {
				pic = fmt.Sprintf("%s %dx%d %s", v.Delivered.PictureCodec, v.Delivered.PictureWidth, v.Delivered.PictureHeight, v.Delivered.PictureRange)
			}
			how := "-"
			if v.Delivered.Delivery != "" {
				how = v.Delivered.Delivery + "/" + v.Delivered.HowAs
			}
			fmt.Fprintf(&out, "| %s | %s | %s | %s | %s | %d (%d) | %.0f |\n",
				capStr, v.Status, how, pic, millisecondsOf(v.FirstFrameMs), v.StallCount, v.StallTotalMs, v.EffectiveKbps)
		}
	}
	return out.String()
}

// throttledWriter paces downstream HTTP response bytes at rateBps bytes/second
// when rateBps > 0, and counts bytes per active phase. It respects ctx.Done()
// so a cancelled client request stops immediately.
type throttledWriter struct {
	http.ResponseWriter
	ctx     context.Context
	limiter *bytePacer
	onBytes func(n int64)
	status  int
}

func (w *throttledWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *throttledWriter) Write(p []byte) (int, error) {
	const chunk = 16 * 1024
	total := 0
	for len(p) > 0 {
		if err := w.ctx.Err(); err != nil {
			return total, err
		}
		part := p
		if len(part) > chunk {
			part = part[:chunk]
		}
		if w.limiter != nil {
			if err := w.limiter.wait(w.ctx, len(part)); err != nil {
				return total, err
			}
		}
		n, err := w.ResponseWriter.Write(part)
		if n > 0 {
			total += n
			if w.onBytes != nil {
				w.onBytes(int64(n))
			}
		}
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

func (w *throttledWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// bytePacer is a mutex-guarded token bucket that shares a single downstream
// rate cap across concurrent HTTP segment/range requests.
type bytePacer struct {
	mu        sync.Mutex
	rateBps   float64 // bytes/sec; 0 = unlimited
	nextReady time.Time
}

func (p *bytePacer) setKbps(kbps int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if kbps <= 0 {
		p.rateBps = 0
		p.nextReady = time.Time{}
		return
	}
	p.rateBps = float64(kbps) * 1000.0 / 8.0
	p.nextReady = time.Now()
}

func (p *bytePacer) wait(ctx context.Context, n int) error {
	p.mu.Lock()
	rate := p.rateBps
	if rate <= 0 || n <= 0 {
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	if p.nextReady.Before(now) {
		p.nextReady = now
	}
	delay := time.Duration(float64(time.Second) * float64(n) / rate)
	sendAt := p.nextReady
	p.nextReady = sendAt.Add(delay)
	p.mu.Unlock()

	waitFor := time.Until(sendAt)
	if waitFor <= 0 {
		return nil
	}
	timer := time.NewTimer(waitFor)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type capProxy struct {
	server *httptest.Server
	pacer  *bytePacer
	phase  atomic.Value // "initial", "throttled", "recovered"

	playStartedAt  atomic.Int64
	playResponseMs atomic.Int64
	firstSegmentMs atomic.Int64
	mediaRequests  atomic.Int64
	mediaBytes     atomic.Int64
	bytesInitial   atomic.Int64
	bytesThrottled atomic.Int64
	bytesRecovered atomic.Int64
}

func newCapProxy(targetURL, page string) (*capProxy, error) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return nil, err
	}
	cp := &capProxy{pacer: &bytePacer{}}
	cp.phase.Store("initial")
	cp.playResponseMs.Store(-1)
	cp.firstSegmentMs.Store(-1)

	forward := httputil.NewSingleHostReverseProxy(target)
	forward.ErrorLog = log.New(capProxyLog{}, "", 0)
	director := forward.Director
	forward.Director = func(req *http.Request) {
		director(req)
		req.Host = target.Host
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
			return
		case "/__pilot/throttle":
			kbps, err := strconv.ParseInt(r.URL.Query().Get("kbps"), 10, 64)
			if err != nil || kbps <= 0 {
				http.Error(w, "invalid kbps", http.StatusBadRequest)
				return
			}
			cp.pacer.setKbps(kbps)
			cp.phase.Store("throttled")
			w.WriteHeader(http.StatusNoContent)
			return
		case "/__pilot/unthrottle":
			cp.pacer.setKbps(0)
			cp.phase.Store("recovered")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/playbacks") {
			start := time.Now()
			cp.playStartedAt.Store(start.UnixNano())
			forward.ServeHTTP(w, r)
			cp.playResponseMs.CompareAndSwap(-1, time.Since(start).Milliseconds())
			return
		}
		isMedia := strings.Contains(r.URL.Path, "/api/stream/") &&
			!strings.HasSuffix(r.URL.Path, ".m3u8") &&
			!strings.HasSuffix(r.URL.Path, ".vtt")
		if isMedia {
			cp.mediaRequests.Add(1)
			tw := &throttledWriter{
				ResponseWriter: w,
				ctx:            r.Context(),
				limiter:        cp.pacer,
				onBytes: func(n int64) {
					cp.mediaBytes.Add(n)
					switch cp.phase.Load().(string) {
					case "throttled":
						cp.bytesThrottled.Add(n)
					case "recovered":
						cp.bytesRecovered.Add(n)
					default:
						cp.bytesInitial.Add(n)
					}
					if started := cp.playStartedAt.Load(); started > 0 {
						cp.firstSegmentMs.CompareAndSwap(-1, (time.Now().UnixNano()-started)/int64(time.Millisecond))
					}
				},
			}
			forward.ServeHTTP(tw, r)
			return
		}
		forward.ServeHTTP(w, r)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	server := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: handler},
	}
	server.Start()
	cp.server = server
	return cp, nil
}

func (cp *capProxy) Close() { cp.server.Close() }

type capProxyLog struct{}

func (capProxyLog) Write(line []byte) (int, error) {
	cleaned := probeclient.LinkSecret.ReplaceAll(line, []byte("/api/stream/v1/playbacks/[redacted]/"))
	_, err := os.Stderr.Write(cleaned)
	return len(line), err
}

// summarizeCapLogs inspects records[from:] and counts conversion work and warnings.
func summarizeCapLogs(records []logRecord, from int) capServerMetrics {
	var out capServerMetrics
	if from > len(records) {
		from = len(records)
	}
	specs := map[string]bool{}
	versions := map[string]bool{}
	causes := map[string]bool{}
	for _, r := range records[from:] {
		switch r.Msg {
		case msgJobQueued:
			out.JobsQueued++
			if spec := r.Fields["spec"]; spec != "" {
				specs[spec] = true
			}
			if ov := r.Fields["output_version"]; ov != "" {
				versions[ov] = true
			}
		case msgJobJoined:
			out.JobsJoined++
		case msgJobStarted:
			if r.Fields["helper"] == "true" {
				continue
			}
			out.JobsStarted++
			if r.Fields["copy"] == "true" {
				out.JobsCopy++
			} else {
				out.JobsReencode++
			}
			if spec := r.Fields["spec"]; spec != "" {
				specs[spec] = true
			}
			if ov := r.Fields["output_version"]; ov != "" {
				versions[ov] = true
			}
		case msgRefused:
			out.RefusalsLogged++
			if c := r.Fields["cause"]; c != "" {
				causes[c] = true
			}
		case msgJobSlow:
			out.BehindWarnings++
		default:
			for _, prefix := range behindPrefixes {
				if strings.HasPrefix(r.Msg, prefix) {
					out.BehindWarnings++
					break
				}
			}
		}
	}
	out.UniqueSpecs = len(specs)
	for v := range versions {
		out.OutputVersions = append(out.OutputVersions, v)
	}
	sort.Strings(out.OutputVersions)
	for c := range causes {
		out.RefusalCauses = append(out.RefusalCauses, c)
	}
	sort.Strings(out.RefusalCauses)
	out.WorkerCapacities = workerCapacities(records)
	return out
}

func storageCountsDelta(before, after map[string]storageTally) map[string]storageTally {
	if before == nil || after == nil {
		return nil
	}
	delta := map[string]storageTally{}
	for k, a := range after {
		b := before[k]
		d := storageTally{
			Requests: a.Requests - b.Requests,
			Up:       a.Up - b.Up,
			Down:     a.Down - b.Down,
		}
		if d.Requests != 0 || d.Up != 0 || d.Down != 0 {
			delta[k] = d
		}
	}
	return delta
}

func dirSizeBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func readStorageCounts(ctx context.Context, proxyURL string) map[string]storageTally {
	if proxyURL == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL, nil)
	if err != nil {
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var counts map[string]storageTally
	if err := json.NewDecoder(resp.Body).Decode(&counts); err != nil {
		return nil
	}
	return counts
}

type serverSnapshot struct {
	logCount int
	cpuTicks int64
	cpuOK    bool
	madeSize int64
	madeOK   bool
	storage  map[string]storageTally
}

func takeServerSnapshot(ctx context.Context, set capsOptions) serverSnapshot {
	var snap serverSnapshot
	if len(set.Logs) > 0 {
		if text, err := readLogs(set.Logs); err == nil {
			snap.logCount = len(parseLogText(text))
			pids := workerPIDs(text)
			if len(pids) > 0 {
				if procs, err := readProc(); err == nil {
					var ticks int64
					found := false
					for _, sp := range pids {
						if wp := workerProcess(procs, sp); wp > 0 {
							ticks += cpuTicks(procs, wp)
							found = true
						}
					}
					if found {
						snap.cpuTicks = ticks
						snap.cpuOK = true
					}
				}
			}
		}
	}
	if set.MadeDir != "" {
		if size, err := dirSizeBytes(set.MadeDir); err == nil {
			snap.madeSize = size
			snap.madeOK = true
		}
	}
	if set.StorageProxyURL != "" {
		snap.storage = readStorageCounts(ctx, set.StorageProxyURL)
	}
	return snap
}

func diffServerSnapshots(ctx context.Context, set capsOptions, before serverSnapshot) capServerMetrics {
	after := takeServerSnapshot(ctx, set)
	var metrics capServerMetrics
	if len(set.Logs) > 0 {
		if text, err := readLogs(set.Logs); err == nil {
			metrics = summarizeCapLogs(parseLogText(text), before.logCount)
		}
	}
	if before.cpuOK && after.cpuOK && after.cpuTicks >= before.cpuTicks {
		secs := float64(after.cpuTicks-before.cpuTicks) / userHZ
		metrics.WorkerCPUSec = &secs
	}
	if before.madeOK && after.madeOK {
		d := after.madeSize - before.madeSize
		metrics.MadeBytesDelta = &d
	}
	if before.storage != nil && after.storage != nil {
		metrics.StorageDelta = storageCountsDelta(before.storage, after.storage)
	}
	return metrics
}

func fetchMinimumMaxBitrate(ctx context.Context, api *client) *int64 {
	got, err := api.Send(ctx, http.MethodGet, "/api", "", nil)
	if err != nil || got.Status != http.StatusOK {
		return nil
	}
	var identity struct {
		Minimums map[string]map[string]int64 `json:"minimums"`
	}
	if err := json.Unmarshal(got.Body, &identity); err != nil {
		return nil
	}
	if ops, ok := identity.Minimums["startPlayback"]; ok {
		if minBps, ok := ops["maxBitrate"]; ok {
			return &minBps
		}
	}
	return nil
}

const capsPageScript = `
function capsDevice(profile) {
  if (profile === "4k-hdr") {
    return {
      delivery: ["file", "hls"],
      file: { containers: ["mp4", "mkv", "mov"], choosesAudio: true, subtitles: [] },
      video: [
        { codec: "h264", profiles: ["constrained-baseline", "baseline", "main", "high"], maxLevel: 52, maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] },
        { codec: "hevc", profiles: ["main", "main10"], maxLevel: 153, maxWidth: 3840, maxHeight: 2160, maxFrameRate: 60, interlaced: false, ranges: ["sdr", "hdr10"], dolbyVisionProfiles: [] },
      ],
      audio: [
        { codec: "aac", maxChannels: 2 },
        { codec: "ac3", maxChannels: 6 },
      ],
    };
  }
  return {
    delivery: ["file", "hls"],
    file: { containers: ["mp4", "mkv", "mov"], choosesAudio: true, subtitles: [] },
    video: [
      { codec: "h264", profiles: ["constrained-baseline", "baseline", "main", "high"], maxLevel: 52, maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] },
    ],
    audio: [
      { codec: "aac", maxChannels: 2 },
    ],
  };
}

window.pilotCapPlay = async function pilotCapPlay(job) {
  const film = document.getElementById("film");
  const api = (path, method, body) => fetch(path, {
    method,
    headers: { "Content-Type": "application/json", "Authorization": "Bearer " + job.token },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const localLink = (raw) => {
    try {
      const u = new URL(raw, location.origin);
      return u.pathname + u.search;
    } catch { return raw; }
  };

  let hls = null;
  let started = null;
  let phase = "initial";
  let stallStart = null;
  let stallPhase = "initial";
  let unthrottleAt = null;
  let recoveryAfterUnthrottleMs = null;
  let stallCount = 0;
  let stallTotalMs = 0;
  let maxStallMs = 0;
  let stallsBeforeDrop = 0;
  let stallsDuringDrop = 0;
  let stallDuringDropMs = 0;
  let stallsAfterRecovery = 0;
  let hlsStallEvents = 0;
  const hlsFatal = [];
  const hlsNonFatal = [];
  let minBuf = null;
  let bufferAheadAtDropS = null;
  let seekMs = null;

  const endStall = (now) => {
    if (stallStart === null) return;
    const d = Math.round(now - stallStart);
    const sp = stallPhase;
    stallStart = null;
    if (d < 0) return;
    stallCount++;
    stallTotalMs += d;
    if (d > maxStallMs) maxStallMs = d;
    if (sp === "initial") stallsBeforeDrop++;
    else if (sp === "throttled") { stallsDuringDrop++; stallDuringDropMs += d; }
    else stallsAfterRecovery++;
  };

  const sampleBuf = () => {
    if (film.buffered.length === 0) return;
    const ahead = film.buffered.end(film.buffered.length - 1) - film.currentTime;
    if (ahead >= 0 && (minBuf === null || ahead < minBuf)) minBuf = ahead;
  };

  try {
    const reqBody = { titleId: job.titleId, device: capsDevice(job.deviceProfile) };
    if (job.maxBitrateBps > 0) reqBody.maxBitrate = job.maxBitrateBps;
    const pressed = performance.now();
    const answer = await api("/api/v1/playbacks", "POST", reqBody);
    const body = await answer.json();
    if (answer.status !== 201) {
      return {
        status: "refused",
        httpStatus: answer.status,
        refusalReason: body.reason || "",
        refusalAction: body.action || "",
      };
    }
    started = body;
    const pic = (body.how && body.how.picture) || {};
    const snd = (body.how && body.how.sound) || {};
    const delivered = {
      delivery: body.delivery || "",
      howAs: (body.how && body.how.as) || "",
      why: (body.how && body.how.why) || [],
      pictureCodec: pic.codec || "",
      pictureWidth: pic.width || 0,
      pictureHeight: pic.height || 0,
      pictureRange: pic.shown || pic.range || "",
      rangePreservation: pic.rangePreservation || "",
      soundCodec: snd.codec || "",
      soundChannels: snd.channels || 0,
      renditionId: (body.rendition && body.rendition.id) || "",
      renditionBitrate: (body.rendition && body.rendition.bitrate) || 0,
    };

    const isHls = body.delivery === "hls" || (body.mimeType || "").includes("mpegurl");
    const mediaUrl = localLink(body.link);
    if (isHls) {
      if (!window.Hls) throw new Error("hls-unavailable");
      hls = new Hls({ enableWorker: true });
      hls.on(Hls.Events.ERROR, (_, data) => {
        const label = (data && data.details) || "unknown";
        if (label === "bufferStalledError") hlsStallEvents++;
        if (data && data.fatal) hlsFatal.push(label);
        else hlsNonFatal.push(label);
      });
      hls.loadSource(mediaUrl);
      hls.attachMedia(film);
    } else {
      film.src = mediaUrl;
    }

    await new Promise((resolve, reject) => {
      const onMeta = () => resolve();
      const onErr = () => reject(new Error("media-error"));
      film.addEventListener("loadedmetadata", onMeta, { once: true });
      film.addEventListener("error", onErr, { once: true });
    });

    const firstShown = film.requestVideoFrameCallback
      ? new Promise((resolve) => film.requestVideoFrameCallback(() => resolve()))
      : new Promise((resolve) => film.addEventListener("loadeddata", resolve, { once: true }));
    await film.play();
    await firstShown;
    const firstFrameMs = Math.round(performance.now() - pressed);

    const onWaiting = () => { if (stallStart === null) { stallStart = performance.now(); stallPhase = phase; } };
    const onPlaying = () => {
      const now = performance.now();
      if (unthrottleAt !== null && recoveryAfterUnthrottleMs === null && stallStart !== null) {
        recoveryAfterUnthrottleMs = Math.round(now - unthrottleAt);
      }
      endStall(now);
    };
    film.addEventListener("waiting", onWaiting);
    film.addEventListener("stalled", onWaiting);
    film.addEventListener("playing", onPlaying);

    const startFilmPos = film.currentTime;
    let lastReportAt = performance.now();
    const reportEvery = Math.max(1000, Math.min(5000, Math.round((body.reportEveryMs || 10000) / 2)));
    const maybeReport = async (now) => {
      if (now - lastReportAt < reportEvery) return;
      lastReportAt = now;
      const posMs = Math.round((isHls ? (body.streamStartMs || 0) : (body.fileStartMs || 0)) + film.currentTime * 1000);
      await api("/api/v1/playbacks/" + body.id + "/reports", "POST", { positionMs: posMs, paused: false }).catch(() => {});
    };

    const waitLoop = async (ms) => {
      const until = performance.now() + ms;
      while (performance.now() < until) {
        const now = performance.now();
        sampleBuf();
        await maybeReport(now);
        await sleep(250);
      }
    };

    if (job.dropAfterMs > 0) {
      await waitLoop(job.dropAfterMs);
      if (film.buffered.length > 0) {
        bufferAheadAtDropS = Math.max(0, film.buffered.end(film.buffered.length - 1) - film.currentTime);
      }
      phase = "throttled";
      await fetch("/__pilot/throttle?kbps=" + job.dropKbps, { method: "POST" });
      if (job.dropRecoverAfterMs > 0 && job.dropRecoverAfterMs < job.dropHoldMs) {
        await waitLoop(job.dropRecoverAfterMs);
        phase = "recovered";
        unthrottleAt = performance.now();
        await fetch("/__pilot/unthrottle", { method: "POST" });
        await waitLoop(job.dropHoldMs - job.dropRecoverAfterMs);
      } else {
        await waitLoop(job.dropHoldMs);
      }
    } else if (job.seekAtMs > 0) {
      await waitLoop(Math.round(job.holdMs / 2));
      const seekStarted = performance.now();
      film.currentTime = Math.min(Math.max(0, (body.lengthMs / 1000) - 5), startFilmPos + job.seekAtMs / 1000);
      await new Promise((resolve) => {
        const done = () => resolve();
        film.addEventListener("seeked", done, { once: true });
        setTimeout(done, 30000);
      });
      await new Promise((resolve) => {
        if (film.requestVideoFrameCallback) film.requestVideoFrameCallback(() => resolve());
        else setTimeout(resolve, 200);
      });
      seekMs = Math.round(performance.now() - seekStarted);
      await waitLoop(Math.round(job.holdMs / 2));
    } else {
      await waitLoop(job.holdMs);
    }

    endStall(performance.now());
    film.removeEventListener("waiting", onWaiting);
    film.removeEventListener("stalled", onWaiting);
    film.removeEventListener("playing", onPlaying);
    const playedFilmS = Math.max(0, film.currentTime - startFilmPos);
    film.pause();
    if (hls) hls.destroy();
    await api("/api/v1/playbacks/" + body.id, "DELETE").catch(() => {});
    started = null;
    return {
      status: "ok",
      httpStatus: 201,
      playbackId: body.id,
      delivered,
      firstFrameMs,
      seekMs,
      playedFilmS,
      stallCount,
      stallTotalMs,
      maxStallMs,
      stallsBeforeDrop,
      stallsDuringDrop,
      stallDuringDropMs,
      stallsAfterRecovery,
      recoveryAfterUnthrottleMs,
      bufferAheadAtDropS,
      minBufferAheadS: minBuf,
      hlsStallEvents,
      hlsFatalErrors: hlsFatal,
      hlsNonFatalErrors: hlsNonFatal.slice(0, 10),
    };
  } catch (err) {
    endStall(performance.now());
    if (hls) hls.destroy();
    if (started) await api("/api/v1/playbacks/" + started.id, "DELETE").catch(() => {});
    return {
      status: "error",
      error: (err && err.message) || "player-error",
      stallCount,
      stallTotalMs,
      maxStallMs,
      hlsStallEvents,
      hlsFatalErrors: hlsFatal,
    };
  }
};
`

const capsDriverScript = `
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
try {
  const outcomes = await Promise.all(config.jobs.map(async (job) => {
    const context = await browser.newContext({ ignoreHTTPSErrors: true });
    try {
      const page = await context.newPage();
      await page.goto(job.front + "/", { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => typeof window.pilotCapPlay === "function", null, { timeout: 15000 });
      const res = await Promise.race([
        page.evaluate((asked) => window.pilotCapPlay(asked), job),
        new Promise((resolve) => setTimeout(() => resolve({ status: "error", error: "timeout" }), job.timeoutMs)),
      ]);
      return { index: job.index, ...res };
    } catch (err) {
      return { index: job.index, status: "error", error: (err && err.message) || "driver-error" };
    } finally {
      await context.close();
    }
  }));
  process.stdout.write(JSON.stringify(outcomes) + "\n");
} finally {
  await browser.close();
}
`

type capsBrowserJob struct {
	Index              int    `json:"index"`
	Front              string `json:"front"`
	TitleID            string `json:"titleId"`
	Token              string `json:"token"`
	MaxBitrateBps      int64  `json:"maxBitrateBps"`
	DeviceProfile      string `json:"deviceProfile"`
	HoldMs             int64  `json:"holdMs"`
	SeekAtMs           int64  `json:"seekAtMs"`
	DropAfterMs        int64  `json:"dropAfterMs"`
	DropKbps           int64  `json:"dropKbps"`
	DropHoldMs         int64  `json:"dropHoldMs"`
	DropRecoverAfterMs int64  `json:"dropRecoverAfterMs"`
	TimeoutMs          int64  `json:"timeoutMs"`
}

func (set capsOptions) pageHTML() (string, error) {
	hls, err := os.ReadFile(set.HLSPath)
	if err != nil {
		return "", fmt.Errorf("reading hls.js at %s: %w", set.HLSPath, err)
	}
	return fmt.Sprintf("<!doctype html>\n<meta charset=\"utf-8\">\n<title>Pilot caps player</title>\n<video id=\"film\" muted playsinline width=\"320\" height=\"180\"></video>\n<script>%s</script>\n<script>%s</script>\n", hls, capsPageScript), nil
}

func runCapsBrowserBatch(ctx context.Context, set capsOptions, jobs []capsBrowserJob) ([]capTrialResult, error) {
	dir, err := os.MkdirTemp("", "pilot-caps-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cfgPath := filepath.Join(dir, "config.json")
	cfgBytes, err := json.Marshal(map[string]any{"browserDir": set.BrowserDir, "jobs": jobs})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		return nil, err
	}
	scriptPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(scriptPath, []byte(capsDriverScript), 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "node", scriptPath, cfgPath)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(probeclient.LinkSecret.ReplaceAll(ee.Stderr, []byte("/api/stream/v1/playbacks/[redacted]/")))
		}
		return nil, fmt.Errorf("browser driver failed: %w %s", err, strings.TrimSpace(stderr))
	}
	var results []capTrialResult
	if err := json.Unmarshal(out, &results); err != nil {
		return nil, fmt.Errorf("parsing browser driver output: %w", err)
	}
	for i := range results {
		if results[i].RefusalReason != "" {
			results[i].RefusalReason = sanitizeRefusal(results[i].RefusalReason)
		}
	}
	return results, nil
}

func applyProxyStats(res *capTrialResult, cp *capProxy, elapsed time.Duration) {
	if pr := cp.playResponseMs.Load(); pr >= 0 {
		res.PlayResponseMs = &pr
	}
	if fs := cp.firstSegmentMs.Load(); fs >= 0 {
		res.FirstSegmentMs = &fs
	}
	res.MediaBytes = cp.mediaBytes.Load()
	res.MediaRequests = cp.mediaRequests.Load()
	res.BytesInitial = cp.bytesInitial.Load()
	res.BytesThrottled = cp.bytesThrottled.Load()
	res.BytesRecovered = cp.bytesRecovered.Load()
	if elapsed > 0 {
		res.EffectiveKbps = float64(res.MediaBytes) * 8.0 / 1000.0 / elapsed.Seconds()
	}
}

func runCaps(ctx context.Context, set capsOptions) error {
	set.defaults()
	if err := set.validate(); err != nil {
		return err
	}
	var err error
	if set.WorkerCPU, err = normalizeCores(set.WorkerCPU); err != nil {
		return fmt.Errorf("--worker-cpu: %w", err)
	}
	api := newClient(set.Target)
	vocabulary, err := readRefusals(ctx, set.Target)
	if err != nil {
		return err
	}
	refusalVocabulary = vocabulary

	ref := &player{Target: set.Target, BrowserDir: set.BrowserDir, HLSPath: set.HLSPath, Timeout: set.Timeout}
	if err := ref.CheckBrowserTools(ctx); err != nil {
		return err
	}
	page, err := set.pageHTML()
	if err != nil {
		return err
	}

	signInCtx, cancel := context.WithTimeout(ctx, set.SignInWait)
	token, err := api.EnsureToken(signInCtx, set.TokenFile, set.ApproverFile, "Pilot Caps A")
	cancel()
	if err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	tokens := []string{token}
	for i, path := range set.ExtraTokenFiles {
		sctx, scancel := context.WithTimeout(ctx, set.SignInWait)
		extra, err := api.EnsureToken(sctx, path, set.ApproverFile, fmt.Sprintf("Pilot Caps %d", i+2))
		scancel()
		if err != nil {
			return fmt.Errorf("signing in extra device %d: %w", i+1, err)
		}
		tokens = append(tokens, extra)
	}

	films, err := api.Films(ctx, token)
	if err != nil {
		return err
	}
	titleIDs := map[string]string{}
	var available []string
	for _, f := range films {
		titleIDs[f.Name] = f.ID
		available = append(available, f.Name)
	}
	sort.Strings(available)
	if err := requireTitles(titleIDs, set.Titles, available); err != nil {
		return err
	}

	rep := capsReport{
		TargetNetwork:      networkClass(set.Target),
		StartedAt:          time.Now().Format(time.RFC3339),
		Evidence:           evidenceLabel,
		DeviceProfile:      set.DeviceProfile,
		WorkerCPU:          set.WorkerCPU,
		MinimumMaxBitrate:  fetchMinimumMaxBitrate(ctx, api),
		HoldMs:             set.Hold.Milliseconds(),
		SeekAtMs:           set.SeekAt.Milliseconds(),
		DropAfterMs:        set.DropAfter.Milliseconds(),
		DropKbps:           set.DropKbps,
		DropHoldMs:         set.DropHold.Milliseconds(),
		DropRecoverAfterMs: set.DropRecover.Milliseconds(),
	}

	// 1. Viewer-chosen bitrate limit sweep per title.
	for _, title := range set.Titles {
		for _, capBps := range set.Caps {
			cp, err := newCapProxy(set.Target, page)
			if err != nil {
				return err
			}
			before := takeServerSnapshot(ctx, set)
			started := time.Now()
			outcomes, err := runCapsBrowserBatch(ctx, set, []capsBrowserJob{{
				Index:         0,
				Front:         cp.server.URL,
				TitleID:       titleIDs[title],
				Token:         token,
				MaxBitrateBps: capBps,
				DeviceProfile: set.DeviceProfile,
				HoldMs:        set.Hold.Milliseconds(),
				SeekAtMs:      set.SeekAt.Milliseconds(),
				TimeoutMs:     set.Timeout.Milliseconds(),
			}})
			elapsed := time.Since(started)
			cp.Close()
			if err != nil {
				return err
			}
			res := outcomes[0]
			res.Kind = "cap"
			res.Title = title
			res.MaxBitrateBps = capBps
			applyProxyStats(&res, cp, elapsed)
			res.Server = diffServerSnapshots(ctx, set, before)
			rep.Trials = append(rep.Trials, res)
			fmt.Printf("cap title=%q maxBitrate=%d status=%s delivery=%s/%s pic=%dx%d stalled=%d(%dms) bytes=%d cpu=%v\n",
				title, capBps, res.Status, res.Delivered.Delivery, res.Delivered.HowAs,
				res.Delivered.PictureWidth, res.Delivered.PictureHeight, res.StallCount, res.StallTotalMs, res.MediaBytes, formatCPUOpt(res.Server.WorkerCPUSec))
		}
	}

	// 2. Mid-playback bandwidth drop trial per title.
	if set.DropAfter > 0 {
		for _, title := range set.Titles {
			cp, err := newCapProxy(set.Target, page)
			if err != nil {
				return err
			}
			before := takeServerSnapshot(ctx, set)
			started := time.Now()
			outcomes, err := runCapsBrowserBatch(ctx, set, []capsBrowserJob{{
				Index:              0,
				Front:              cp.server.URL,
				TitleID:            titleIDs[title],
				Token:              token,
				MaxBitrateBps:      0,
				DeviceProfile:      set.DeviceProfile,
				DropAfterMs:        set.DropAfter.Milliseconds(),
				DropKbps:           set.DropKbps,
				DropHoldMs:         set.DropHold.Milliseconds(),
				DropRecoverAfterMs: set.DropRecover.Milliseconds(),
				TimeoutMs:          (set.DropAfter + set.DropHold + set.Timeout).Milliseconds(),
			}})
			elapsed := time.Since(started)
			cp.Close()
			if err != nil {
				return err
			}
			res := outcomes[0]
			res.Kind = "bandwidth-drop"
			res.Title = title
			res.DropKbps = set.DropKbps
			applyProxyStats(&res, cp, elapsed)
			res.Server = diffServerSnapshots(ctx, set, before)
			rep.Trials = append(rep.Trials, res)
			fmt.Printf("drop title=%q dropKbps=%d status=%s stalls=%d(before=%d,during=%d,after=%d) bytes=%d(init=%d,throt=%d,recov=%d)\n",
				title, set.DropKbps, res.Status, res.StallCount, res.StallsBeforeDrop, res.StallsDuringDrop, res.StallsAfterRecov,
				res.MediaBytes, res.BytesInitial, res.BytesThrottled, res.BytesRecovered)
		}
	}

	// 3. Concurrent multi-viewer caps on the first title.
	if len(set.MultiCaps) > 0 {
		title := set.Titles[0]
		proxies := make([]*capProxy, len(set.MultiCaps))
		jobs := make([]capsBrowserJob, len(set.MultiCaps))
		for i, capBps := range set.MultiCaps {
			cp, err := newCapProxy(set.Target, page)
			if err != nil {
				for j := 0; j < i; j++ {
					proxies[j].Close()
				}
				return err
			}
			proxies[i] = cp
			jobs[i] = capsBrowserJob{
				Index:         i,
				Front:         cp.server.URL,
				TitleID:       titleIDs[title],
				Token:         tokens[i],
				MaxBitrateBps: capBps,
				DeviceProfile: set.DeviceProfile,
				HoldMs:        set.Hold.Milliseconds(),
				TimeoutMs:     set.Timeout.Milliseconds(),
			}
		}
		before := takeServerSnapshot(ctx, set)
		started := time.Now()
		outcomes, err := runCapsBrowserBatch(ctx, set, jobs)
		elapsed := time.Since(started)
		for _, cp := range proxies {
			cp.Close()
		}
		if err != nil {
			return err
		}
		for i := range outcomes {
			outcomes[i].Kind = "multi-viewer"
			outcomes[i].Title = title
			outcomes[i].MaxBitrateBps = set.MultiCaps[i]
			applyProxyStats(&outcomes[i], proxies[i], elapsed)
		}
		mvServer := diffServerSnapshots(ctx, set, before)
		rep.MultiViewer = append(rep.MultiViewer, capMultiRun{
			Title:   title,
			CapsBps: set.MultiCaps,
			Viewers: outcomes,
			Server:  mvServer,
		})
		fmt.Printf("multi-viewer title=%q viewers=%d queued=%d joined=%d copy=%d reencode=%d specs=%d cpu=%v\n",
			title, len(set.MultiCaps), mvServer.JobsQueued, mvServer.JobsJoined, mvServer.JobsCopy, mvServer.JobsReencode, mvServer.UniqueSpecs, formatCPUOpt(mvServer.WorkerCPUSec))
	}

	if err := rep.write(set.Out); err != nil {
		return err
	}
	fmt.Printf("Wrote %s/caps-results.json and %s/caps-summary.md.\n", set.Out, set.Out)
	return nil
}

func formatCPUOpt(cpu *float64) string {
	if cpu == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.2fs", *cpu)
}
