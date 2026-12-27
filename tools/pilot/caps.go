// The caps command: measures viewer-chosen bitrate limits (maxBitrate),
// mid-playback bandwidth drops, and the server work a limit causes (jobs,
// unique specs, copy vs re-encode, CPU, stored bytes, object-store traffic).
// All traffic passes through a local reverse proxy that counts exact 2xx
// media segment bytes per phase and enforces deterministic downstream
// bandwidth throttling without kernel privileges (resetting active media
// TCP connections on throttle so buffered socket bytes on direct-file
// responses cannot bypass the cap).
package main

import (
	"context"
	"encoding/json"
	"errors"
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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jellyscale/tools/internal/probeclient"
)

type capTitle struct {
	Label string
	Name  string
}

type capsOptions struct {
	Target          string
	TokenFile       string
	ApproverFile    string
	ExtraTokenFiles []string
	Out             string
	Titles          []capTitle
	Caps            []int64
	MultiCaps       []int64
	MultiFirst      bool
	SkipSweep       bool
	DeviceProfile   string
	StartMs         int64
	Hold            time.Duration
	SeekAt          time.Duration
	DropAfter       time.Duration
	DropKbps        int64
	DropHold        time.Duration
	DropRecover     time.Duration
	Logs            []string
	MadeDir         string
	StorageProxyURL string
	FilmsDir        string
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

func parseCapTitles(text string) ([]capTitle, error) {
	parts := splitComma(text)
	titles := make([]capTitle, 0, len(parts))
	seenLabels := map[string]bool{}
	for i, part := range parts {
		var label, name string
		if eq := strings.Index(part, "="); eq > 0 {
			label = strings.TrimSpace(part[:eq])
			name = strings.TrimSpace(part[eq+1:])
		} else {
			label = fmt.Sprintf("title-%d", i+1)
			name = part
		}
		if name == "" || label == "" {
			return nil, fmt.Errorf("invalid title entry %q: use NAME or LABEL=NAME", part)
		}
		if seenLabels[label] {
			return nil, fmt.Errorf("duplicate title label %q", label)
		}
		seenLabels[label] = true
		titles = append(titles, capTitle{Label: label, Name: name})
	}
	return titles, nil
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
	seenTokens := map[string]bool{}
	checkDup := func(path string) error {
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = filepath.Clean(path)
		}
		if seenTokens[abs] {
			return fmt.Errorf("duplicate token file %s: each concurrent viewer needs its own credential file", path)
		}
		seenTokens[abs] = true
		return nil
	}
	if err := checkDup(set.TokenFile); err != nil {
		return err
	}
	for _, extra := range set.ExtraTokenFiles {
		if repoPath(extra) {
			return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", extra)
		}
		if err := checkDup(extra); err != nil {
			return err
		}
	}
	if set.Out == "" {
		return fmt.Errorf("give --out DIR for caps-results.json and caps-summary.md")
	}
	if len(set.Titles) == 0 {
		return fmt.Errorf("give --titles NAME[,NAME...] or LABEL=NAME[,...] to measure")
	}
	if set.DeviceProfile != "phone" && set.DeviceProfile != "4k-hdr" {
		return fmt.Errorf("--device-profile is %q, want phone or 4k-hdr", set.DeviceProfile)
	}
	if set.StartMs < 0 {
		return fmt.Errorf("--start-ms cannot be negative: %d", set.StartMs)
	}
	if set.Hold <= 0 || set.Timeout <= 0 || set.DropHold <= 0 {
		return fmt.Errorf("--hold, --drop-hold, and --timeout must be positive")
	}
	if set.Hold >= set.Timeout {
		return fmt.Errorf("--hold (%v) must be shorter than --timeout (%v)", set.Hold, set.Timeout)
	}
	if set.DropAfter < 0 || set.DropRecover < 0 || set.SeekAt < 0 {
		return fmt.Errorf("--drop-after, --drop-recover-after, and --seek-at cannot be negative")
	}
	if set.DropAfter > 0 {
		if set.DropKbps <= 0 {
			return fmt.Errorf("--drop-after requires a positive --drop-kbps")
		}
		if set.DropRecover >= set.DropHold {
			return fmt.Errorf("--drop-recover-after (%v) must be shorter than --drop-hold (%v)", set.DropRecover, set.DropHold)
		}
		if set.DropHold >= set.Timeout {
			return fmt.Errorf("--drop-hold (%v) must be shorter than --timeout (%v)", set.DropHold, set.Timeout)
		}
	}
	for _, capBps := range set.Caps {
		if capBps < 0 {
			return fmt.Errorf("--caps values cannot be negative: %d", capBps)
		}
		if capBps > 0 && capBps < 1000 {
			return fmt.Errorf("--caps value %d bps is under 1000 bps (pass bits per second, e.g. 4000000)", capBps)
		}
	}
	for _, capBps := range set.MultiCaps {
		if capBps < 0 {
			return fmt.Errorf("--multi-caps values cannot be negative: %d", capBps)
		}
		if capBps > 0 && capBps < 1000 {
			return fmt.Errorf("--multi-caps value %d bps is under 1000 bps (pass bits per second, e.g. 4000000)", capBps)
		}
	}
	if len(set.MultiCaps) > 0 && len(set.MultiCaps) > 1+len(set.ExtraTokenFiles) {
		return fmt.Errorf("--multi-caps has %d viewers but only %d token file(s); pass --extra-token-files for the remaining viewers", len(set.MultiCaps), 1+len(set.ExtraTokenFiles))
	}
	if set.SkipSweep && len(set.MultiCaps) == 0 && set.DropAfter == 0 {
		return fmt.Errorf("--skip-sweep requires --multi-caps or --drop-after")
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
		if val > 0 && val < 1000 {
			return nil, fmt.Errorf("bitrate %d bps is under 1000 bps (pass bits per second)", val)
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
	flags.StringVar(&titlesText, "titles", "", "films to measure, comma-separated as NAME or LABEL=NAME (required; only labels are published)")
	flags.StringVar(&capsText, "caps", "", "maxBitrate values in bps, comma-separated; 0 is uncapped (default: 0,8000000,4000000,2000000,1000000)")
	flags.StringVar(&multiText, "multi-caps", "", "optional concurrent multi-viewer caps in bps on the first title, comma-separated")
	flags.BoolVar(&set.MultiFirst, "multi-first", false, "run --multi-caps before the sequential sweep and drop trials")
	flags.BoolVar(&set.SkipSweep, "skip-sweep", false, "skip the sequential cap sweep (for dedicated drop or cold multi-viewer runs)")
	flags.StringVar(&set.DeviceProfile, "device-profile", "phone", "client device statement: phone or 4k-hdr")
	flags.Int64Var(&set.StartMs, "start-ms", 0, "explicit startMs sent on every Play to prevent resume drift")
	flags.DurationVar(&set.Hold, "hold", 25*time.Second, "how long each cap trial plays before stopping")
	flags.DurationVar(&set.SeekAt, "seek-at", 0, "optional forward seek offset during playback to measure seek recovery")
	flags.DurationVar(&set.DropAfter, "drop-after", 0, "throttle media downloads after this duration of playback (0 disables drop trial)")
	flags.Int64Var(&set.DropKbps, "drop-kbps", 1500, "throttled downstream media bandwidth in kbps during bandwidth drop")
	flags.DurationVar(&set.DropHold, "drop-hold", 25*time.Second, "how long to continue playing after the bandwidth drop")
	flags.DurationVar(&set.DropRecover, "drop-recover-after", 0, "optional duration after drop before lifting throttle to measure recovery")
	flags.Var(&logs, "log", "a server log file; may be given more than once")
	flags.StringVar(&set.MadeDir, "made-dir", "", "optional disk made-output folder for stored byte delta per trial")
	flags.StringVar(&set.StorageProxyURL, "storage-proxy-url", "", "optional counting proxy /__counts__ URL for object-store deltas")
	flags.StringVar(&set.FilmsDir, "films-dir", "", "optional originals folder for publishing the media content digest")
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
	titles, err := parseCapTitles(titlesText)
	if err != nil {
		return fmt.Errorf("--titles: %w", err)
	}
	set.Titles = titles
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

var (
	actionVocabulary map[string]bool
	capsErrorVocab   = map[string]bool{
		"timeout": true, "player-error": true, "driver-error": true,
		"media-error": true, "hls-unavailable": true, "hls-fatal": true, "aborted": true,
	}
	safeErrorToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func sanitizeAction(action string) string {
	if action == "" {
		return ""
	}
	if actionVocabulary[action] {
		return action
	}
	return "unknown"
}

func sanitizeCapError(msg string) string {
	if msg == "" {
		return ""
	}
	if capsErrorVocab[msg] {
		return msg
	}
	return "unknown"
}

func sanitizeHLSTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if safeErrorToken.MatchString(tok) {
			out = append(out, tok)
		} else {
			out = append(out, "unknown")
		}
	}
	return out
}

// storageTally matches the counting proxy's per-method counters.
type storageTally struct {
	Requests int64 `json:"requests"`
	Up       int64 `json:"uploadedBodyBytes"`
	Down     int64 `json:"downloadedBodyBytes"`
}

// capServerMetrics captures server-side deltas across one trial. Every field
// is nil/omitted when its backing source was not configured or not available,
// never fabricated as zero.
type capServerMetrics struct {
	WorkerCPUSec     *float64                `json:"workerCpuSeconds,omitempty"`
	JobsQueued       *int                    `json:"jobsQueued,omitempty"`
	JobsJoined       *int                    `json:"jobsJoined,omitempty"`
	JobsStarted      *int                    `json:"jobsStarted,omitempty"`
	JobsCopy         *int                    `json:"jobsCopy,omitempty"`
	JobsReencode     *int                    `json:"jobsReencode,omitempty"`
	UniqueSpecs      *int                    `json:"uniqueSpecs,omitempty"`
	OutputVersions   []string                `json:"outputVersions,omitempty"`
	BehindWarnings   *int                    `json:"behindWarnings,omitempty"`
	RefusalsLogged   *int                    `json:"refusalsLogged,omitempty"`
	RefusalCauses    []string                `json:"refusalCauses,omitempty"`
	MadeBytesDelta   *int64                  `json:"madeBytesDelta,omitempty"`
	StorageDelta     map[string]storageTally `json:"storageDelta,omitempty"`
	WorkerCapacities []workerCapacity        `json:"workerCapacities,omitempty"`
}

func intPtr(v int) *int { return &v }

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
}

// capTrialResult is the complete measurement of one cap, drop, or viewer run.
type capTrialResult struct {
	Kind                      string             `json:"kind"` // cap, bandwidth-drop, multi-viewer
	Title                     string             `json:"title"`
	MaxBitrateBps             int64              `json:"maxBitrateBps"`
	RefusalProbe              bool               `json:"refusalProbe,omitempty"`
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
	PlayDurationMs            *int64             `json:"playDurationMs,omitempty"`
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
	EffectiveKbps             *float64           `json:"effectiveKbps,omitempty"`
	BytesInitial              int64              `json:"bytesInitial,omitempty"`
	BytesThrottled            int64              `json:"bytesThrottled,omitempty"`
	BytesRecovered            int64              `json:"bytesRecovered,omitempty"`
	HLSStallEvents            int                `json:"hlsStallEvents"`
	HLSFatalErrors            []string           `json:"hlsFatalErrors,omitempty"`
	HLSNonFatalErrors         []string           `json:"hlsNonFatalErrors,omitempty"`
	Error                     string             `json:"error,omitempty"`
	Server                    *capServerMetrics  `json:"server,omitempty"`
}

type capMultiRun struct {
	Title   string           `json:"title"`
	State   string           `json:"state"` // cold, warm, unknown
	CapsBps []int64          `json:"capsBps"`
	Viewers []capTrialResult `json:"viewers"`
	Server  capServerMetrics `json:"server"`
}

type capsReport struct {
	TargetNetwork      string           `json:"targetNetwork"`
	Host               string           `json:"host"`
	MediaDigest        string           `json:"mediaDigest,omitempty"`
	StartedAt          string           `json:"startedAt"`
	Evidence           string           `json:"evidence"`
	DeviceProfile      string           `json:"deviceProfile"`
	WorkerCPU          string           `json:"workerCpu"`
	MinimumMaxBitrate  *int64           `json:"minimumMaxBitrate,omitempty"`
	StartMs            int64            `json:"startMs"`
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

func fmtIntOpt(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

func fmtFloatOpt(v *float64, prec int) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatFloat(*v, 'f', prec, 64)
}

func fmtStorageCol(s *capServerMetrics) string {
	if s == nil {
		return "-"
	}
	if s.StorageDelta != nil {
		put := s.StorageDelta["PUT"]
		get := s.StorageDelta["GET"]
		head := s.StorageDelta["HEAD"]
		list := s.StorageDelta["LIST"]
		return fmt.Sprintf("P:%.1fM(%d) G:%.1fM(%d) H:%d L:%d",
			float64(put.Up)/1e6, put.Requests,
			float64(get.Down)/1e6, get.Requests,
			head.Requests, list.Requests)
	}
	if s.MadeBytesDelta != nil {
		return fmt.Sprintf("%.1f MB", float64(*s.MadeBytesDelta)/1e6)
	}
	return "-"
}

func fmtJobsCol(s *capServerMetrics) string {
	if s == nil || s.JobsQueued == nil {
		return "-"
	}
	return fmt.Sprintf("%s/%s/%s/%s",
		fmtIntOpt(s.JobsQueued), fmtIntOpt(s.JobsJoined),
		fmtIntOpt(s.JobsCopy), fmtIntOpt(s.JobsReencode))
}

func (rep capsReport) markdown() string {
	var out strings.Builder
	out.WriteString("# Bandwidth drop and viewer cap baseline\n\n")
	fmt.Fprintf(&out, "Target network: %s. Host: %s. Started: %s. Device profile: %s. Worker CPU: %s. Start: %d ms.\n",
		rep.TargetNetwork, rep.Host, rep.StartedAt, rep.DeviceProfile, rep.WorkerCPU, rep.StartMs)
	if rep.MediaDigest != "" {
		fmt.Fprintf(&out, "Media digest: %s.\n", rep.MediaDigest)
	}
	if rep.MinimumMaxBitrate != nil {
		fmt.Fprintf(&out, "Server minimum `maxBitrate`: %d bps.\n", *rep.MinimumMaxBitrate)
	}
	fmt.Fprintf(&out, "\nEvery browser timing here is %s. Unconfigured sources are shown as `-`.\n\n", rep.Evidence)

	out.WriteString("## Viewer-chosen bitrate limits\n\n")
	out.WriteString("| Kind | Title | Cap (bps) | Status | Delivery / How | Picture | Sound | First frame | First seg | Seek | Played | Stalls (ms) | Media MB | Eff kbps | Jobs (Q/J/C/R) | Specs | CPU-s | Storage |\n")
	out.WriteString("|---|---|---:|---|---|---|---|---:|---:|---:|---:|---|---:|---:|---|---:|---:|---|\n")
	var drops []capTrialResult
	for _, t := range rep.Trials {
		if t.Kind == "bandwidth-drop" {
			drops = append(drops, t)
			continue
		}
		capStr := "uncapped"
		if t.MaxBitrateBps > 0 {
			capStr = fmt.Sprint(t.MaxBitrateBps)
			if t.RefusalProbe {
				capStr += " (refusal-probe)"
			}
		}
		status := t.Status
		if t.RefusalReason != "" {
			status = "refused:" + t.RefusalReason
		} else if t.Error != "" {
			status = "error:" + t.Error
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
		specs := "-"
		if t.Server != nil {
			specs = fmtIntOpt(t.Server.UniqueSpecs)
		}
		var cpuPtr *float64
		if t.Server != nil {
			cpuPtr = t.Server.WorkerCPUSec
		}
		fmt.Fprintf(&out, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %.1fs | %d (%d) | %.1f | %s | %s | %s | %s | %s |\n",
			t.Kind, t.Title, capStr, status, how, pic, snd,
			millisecondsOf(t.FirstFrameMs), millisecondsOf(t.FirstSegmentMs), millisecondsOf(t.SeekMs),
			t.PlayedFilmS, t.StallCount, t.StallTotalMs,
			float64(t.MediaBytes)/1e6, fmtFloatOpt(t.EffectiveKbps, 0),
			fmtJobsCol(t.Server), specs, fmtFloatOpt(cpuPtr, 1), fmtStorageCol(t.Server))
	}

	if len(drops) > 0 {
		out.WriteString("\n## Bandwidth drops\n\n")
		out.WriteString("| Title | Drop (kbps) | Status | Delivery / How | Buf@Drop (s) | Min Buf (s) | Stalls (b/d/a) | Drop Stall (ms) | Recovery (ms) | Bytes init/throt/recov (MB) | Errors | Storage |\n")
		out.WriteString("|---|---:|---|---|---:|---:|---|---:|---:|---|---|---|\n")
		for _, t := range drops {
			status := t.Status
			if t.Error != "" {
				status = "error:" + t.Error
			}
			how := "-"
			if t.Delivered.Delivery != "" {
				how = t.Delivered.Delivery + "/" + t.Delivered.HowAs
			}
			errs := fmt.Sprintf("fatal:%d non:%d", len(t.HLSFatalErrors), len(t.HLSNonFatalErrors))
			if len(t.HLSFatalErrors) > 0 {
				errs += " (" + strings.Join(t.HLSFatalErrors, ",") + ")"
			}
			fmt.Fprintf(&out, "| %s | %d | %s | %s | %s | %s | %d/%d/%d | %d | %s | %.2f/%.2f/%.2f | %s | %s |\n",
				t.Title, t.DropKbps, status, how,
				fmtFloatOpt(t.BufferAheadAtDropS, 2), fmtFloatOpt(t.MinBufferAheadS, 2),
				t.StallsBeforeDrop, t.StallsDuringDrop, t.StallsAfterRecov, t.StallDuringDropMs,
				millisecondsOf(t.RecoveryAfterUnthrottleMs),
				float64(t.BytesInitial)/1e6, float64(t.BytesThrottled)/1e6, float64(t.BytesRecovered)/1e6,
				errs, fmtStorageCol(t.Server))
		}
	}

	for _, mv := range rep.MultiViewer {
		fmt.Fprintf(&out, "\n## Concurrent multi-viewer caps (%s, state: %s)\n\n", mv.Title, mv.State)
		fmt.Fprintf(&out, "Aggregate server work: jobs=%s, uniqueSpecs=%s, CPU=%ss, storage=%s\n\n",
			fmtJobsCol(&mv.Server), fmtIntOpt(mv.Server.UniqueSpecs),
			fmtFloatOpt(mv.Server.WorkerCPUSec, 1), fmtStorageCol(&mv.Server))
		out.WriteString("| Cap (bps) | Status | Delivery / How | Picture | First frame | Stalls (ms) | Eff kbps |\n")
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
			status := v.Status
			if v.RefusalReason != "" {
				status = "refused:" + v.RefusalReason
			} else if v.Error != "" {
				status = "error:" + v.Error
			}
			fmt.Fprintf(&out, "| %s | %s | %s | %s | %s | %d (%d) | %s |\n",
				capStr, status, how, pic, millisecondsOf(v.FirstFrameMs), v.StallCount, v.StallTotalMs, fmtFloatOpt(v.EffectiveKbps, 0))
		}
	}
	return out.String()
}

// throttledWriter paces downstream HTTP response bytes through limiter,
// captures the HTTP status code, and counts 2xx requests and bytes as soon
// as the 2xx status is written (so aborted or reset streams are still counted).
type throttledWriter struct {
	http.ResponseWriter
	ctx     context.Context
	limiter *bytePacer
	onBytes func(n int64)
	on2xx   func()
	status  int
	wrote   bool
	counted bool
}

func (w *throttledWriter) record2xx() {
	if !w.counted && w.is2xx() {
		w.counted = true
		if w.on2xx != nil {
			w.on2xx()
		}
	}
}

func (w *throttledWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.record2xx()
	w.ResponseWriter.WriteHeader(code)
}

func (w *throttledWriter) statusCode() int {
	if !w.wrote {
		return http.StatusOK
	}
	return w.status
}

func (w *throttledWriter) is2xx() bool {
	code := w.statusCode()
	return code >= 200 && code < 300
}

func (w *throttledWriter) Write(p []byte) (int, error) {
	const chunk = 16 * 1024
	if !w.wrote {
		w.status = http.StatusOK
		w.wrote = true
	}
	w.record2xx()
	total := 0
	for len(p) > 0 {
		if err := w.ctx.Err(); err != nil {
			return total, err
		}
		part := p
		if len(part) > chunk {
			part = part[:chunk]
		}
		if w.limiter != nil && w.is2xx() {
			if err := w.limiter.wait(w.ctx, len(part)); err != nil {
				return total, err
			}
		}
		n, err := w.ResponseWriter.Write(part)
		if n > 0 {
			total += n
			if w.onBytes != nil && w.is2xx() {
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
// rate cap across concurrent HTTP segment/range requests and wakes sleeping
// waiters immediately when the rate changes or is lifted.
type bytePacer struct {
	mu        sync.Mutex
	rateBps   float64 // bytes/sec; 0 = unlimited
	nextReady time.Time
	changed   chan struct{}
	// waitFn overrides the blocking wait when non-nil so tests can verify
	// pacing, cancellation, and rate-change wakeups deterministically.
	waitFn func(ctx context.Context, d time.Duration, changed <-chan struct{}) error
}

func (p *bytePacer) ensureChanged() {
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
}

func (p *bytePacer) setKbps(kbps int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ensureChanged()
	close(p.changed)
	p.changed = make(chan struct{})
	if kbps <= 0 {
		p.rateBps = 0
		p.nextReady = time.Time{}
		return
	}
	p.rateBps = float64(kbps) * 1000.0 / 8.0
	p.nextReady = time.Now()
}

func (p *bytePacer) wait(ctx context.Context, n int) error {
	for {
		p.mu.Lock()
		p.ensureChanged()
		rate := p.rateBps
		if rate <= 0 || n <= 0 {
			p.mu.Unlock()
			return ctx.Err()
		}
		now := time.Now()
		if p.nextReady.Before(now) {
			p.nextReady = now
		}
		delay := time.Duration(float64(time.Second) * float64(n) / rate)
		sendAt := p.nextReady
		p.nextReady = sendAt.Add(delay)
		changed := p.changed
		p.mu.Unlock()

		waitFor := sendAt.Sub(now)
		if waitFor <= 0 {
			return ctx.Err()
		}
		if p.waitFn != nil {
			if err := p.waitFn(ctx, waitFor, changed); err != nil {
				return err
			}
			return ctx.Err()
		}
		timer := time.NewTimer(waitFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-changed:
			timer.Stop()
			// Rate changed (e.g. unthrottled); re-evaluate immediately.
			continue
		case <-timer.C:
			return nil
		}
	}
}

type connContextKey struct{}

type capProxy struct {
	server *httptest.Server
	pacer  *bytePacer
	phase  atomic.Value // "initial", "throttled", "recovered"

	connMu      sync.Mutex
	activeConns map[net.Conn]int

	playStartedAt  atomic.Int64
	playResponseMs atomic.Int64
	firstSegmentMs atomic.Int64
	mediaRequests  atomic.Int64
	mediaBytes     atomic.Int64
	bytesInitial   atomic.Int64
	bytesThrottled atomic.Int64
	bytesRecovered atomic.Int64
}

func (cp *capProxy) trackConn(c net.Conn) func() {
	if c == nil {
		return func() {}
	}
	cp.connMu.Lock()
	cp.activeConns[c]++
	cp.connMu.Unlock()
	return func() {
		cp.connMu.Lock()
		cp.activeConns[c]--
		if cp.activeConns[c] <= 0 {
			delete(cp.activeConns, c)
		}
		cp.connMu.Unlock()
	}
}

// resetActiveMediaConns sends TCP RST (SetLinger(0) + Close) on every active
// in-flight media connection so already-buffered bytes on a long direct-file
// response cannot bypass a newly applied bandwidth cap.
func (cp *capProxy) resetActiveMediaConns() {
	cp.connMu.Lock()
	conns := make([]net.Conn, 0, len(cp.activeConns))
	for c := range cp.activeConns {
		conns = append(conns, c)
	}
	cp.activeConns = map[net.Conn]int{}
	cp.connMu.Unlock()

	for _, c := range conns {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = c.Close()
	}
}

func isMediaSegmentPath(p string) bool {
	if !strings.Contains(p, "/api/stream/") {
		return false
	}
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".m3u8") || strings.HasSuffix(lower, ".vtt") || strings.HasSuffix(lower, "/init.mp4") {
		return false
	}
	return true
}

func newCapProxy(targetURL, page string) (*capProxy, error) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return nil, err
	}
	cp := &capProxy{
		pacer:       &bytePacer{},
		activeConns: map[net.Conn]int{},
	}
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
			cp.resetActiveMediaConns()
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
		if isMediaSegmentPath(r.URL.Path) {
			var untrack func()
			if conn, ok := r.Context().Value(connContextKey{}).(net.Conn); ok {
				untrack = cp.trackConn(conn)
			} else {
				untrack = func() {}
			}
			defer untrack()
			tw := &throttledWriter{
				ResponseWriter: w,
				ctx:            r.Context(),
				limiter:        cp.pacer,
				on2xx: func() {
					cp.mediaRequests.Add(1)
				},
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
		Config: &http.Server{
			Handler: handler,
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				return context.WithValue(ctx, connContextKey{}, c)
			},
		},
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

// parseLogFileRecords reads one --log spec (optional label=path) and tags its
// records with that label so per-file cursors stay accurate across multiple workers.
func parseLogFileRecords(spec string) ([]logRecord, string, error) {
	label, path := logFileOf(spec)
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("reading log %s: %w", path, err)
	}
	var b strings.Builder
	if label == "" {
		b.Write(body)
	} else {
		for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !labelPrefix.MatchString(trimmed) && !pidLine.MatchString(trimmed) {
				b.WriteString(label + " | " + line)
			} else {
				b.WriteString(line)
			}
			b.WriteByte('\n')
		}
	}
	text := b.String()
	return parseLogText(text), text, nil
}

// summarizeCapLogs scopes server-work counts strictly to the trial's playback
// IDs (using playbackJobs and behindWarnings) and title IDs (for refusals that
// occur before a playback ID is created).
func summarizeCapLogs(allRecords, newRecords []logRecord, playbackIDs []string, titleIDs map[string]bool) capServerMetrics {
	pbSet := map[string]bool{}
	jobs := map[string]bool{}
	for _, pb := range playbackIDs {
		if pb == "" {
			continue
		}
		pbSet[pb] = true
		for job := range playbackJobs(allRecords, pb) {
			jobs[job] = true
		}
	}
	queued, joined, started, copyCount, reencodeCount, refusals := 0, 0, 0, 0, 0, 0
	specs := map[string]bool{}
	versions := map[string]bool{}
	causes := map[string]bool{}
	for _, r := range newRecords {
		switch r.Msg {
		case msgJobQueued:
			if !pbSet[r.Fields["playback"]] && !jobs[r.Fields["job"]] {
				continue
			}
			queued++
			if spec := r.Fields["spec"]; spec != "" {
				specs[spec] = true
			}
			if ov := r.Fields["output_version"]; ov != "" {
				versions[ov] = true
			}
		case msgJobJoined:
			if !pbSet[r.Fields["playback"]] {
				continue
			}
			joined++
		case msgJobStarted:
			if r.Fields["helper"] == "true" || !jobs[r.Fields["job"]] {
				continue
			}
			started++
			if r.Fields["copy"] == "true" {
				copyCount++
			} else {
				reencodeCount++
			}
			if spec := r.Fields["spec"]; spec != "" {
				specs[spec] = true
			}
			if ov := r.Fields["output_version"]; ov != "" {
				versions[ov] = true
			}
		case msgRefused:
			if len(titleIDs) > 0 && !titleIDs[r.Fields["title"]] {
				continue
			}
			refusals++
			if c := r.Fields["cause"]; c != "" {
				causes[c] = true
			}
		}
	}
	behind := behindWarnings(newRecords, 0, pbSet)
	out := capServerMetrics{
		JobsQueued:       intPtr(queued),
		JobsJoined:       intPtr(joined),
		JobsStarted:      intPtr(started),
		JobsCopy:         intPtr(copyCount),
		JobsReencode:     intPtr(reencodeCount),
		UniqueSpecs:      intPtr(len(specs)),
		BehindWarnings:   intPtr(behind),
		RefusalsLogged:   intPtr(refusals),
		WorkerCapacities: workerCapacities(allRecords),
	}
	for v := range versions {
		out.OutputVersions = append(out.OutputVersions, v)
	}
	sort.Strings(out.OutputVersions)
	for c := range causes {
		out.RefusalCauses = append(out.RefusalCauses, c)
	}
	sort.Strings(out.RefusalCauses)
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
	info, err := os.Stat(dir)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", dir)
	}
	var total int64
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		total += fi.Size()
		return nil
	})
	return total, err
}

func readStorageCounts(ctx context.Context, proxyURL string) (map[string]storageTally, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL, nil)
	if err != nil {
		return nil, fmt.Errorf("storage proxy request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reading storage proxy %s: %w", proxyURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage proxy %s returned status %d", proxyURL, resp.StatusCode)
	}
	var counts map[string]storageTally
	if err := json.NewDecoder(resp.Body).Decode(&counts); err != nil {
		return nil, fmt.Errorf("decoding storage proxy response: %w", err)
	}
	return counts, nil
}

type serverSnapshot struct {
	logOffsets map[string]int
	cpuTicks   int64
	cpuOK      bool
	madeSize   int64
	madeOK     bool
	storage    map[string]storageTally
}

func takeServerSnapshot(ctx context.Context, set capsOptions) (serverSnapshot, error) {
	var snap serverSnapshot
	if len(set.Logs) > 0 {
		snap.logOffsets = make(map[string]int, len(set.Logs))
		var allText strings.Builder
		for _, spec := range set.Logs {
			recs, text, err := parseLogFileRecords(spec)
			if err != nil {
				return serverSnapshot{}, err
			}
			snap.logOffsets[spec] = len(recs)
			allText.WriteString(text)
			allText.WriteByte('\n')
		}
		pids := workerPIDs(allText.String())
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
	if set.MadeDir != "" {
		size, err := dirSizeBytes(set.MadeDir)
		if err != nil {
			return serverSnapshot{}, fmt.Errorf("reading --made-dir %s: %w", set.MadeDir, err)
		}
		snap.madeSize = size
		snap.madeOK = true
	}
	if set.StorageProxyURL != "" {
		counts, err := readStorageCounts(ctx, set.StorageProxyURL)
		if err != nil {
			return serverSnapshot{}, err
		}
		snap.storage = counts
	}
	return snap, nil
}

// waitJobsIdle polls the configured logs until every started job belonging to
// playbackIDs has logged an end record (or the bound expires), preventing
// trailing ffmpeg work from spilling into the next trial's snapshot.
func waitJobsIdle(ctx context.Context, set capsOptions, playbackIDs []string, maxWait time.Duration) {
	if len(set.Logs) == 0 || len(playbackIDs) == 0 || maxWait <= 0 {
		return
	}
	deadline := time.Now().Add(maxWait)
	for {
		var all []logRecord
		for _, spec := range set.Logs {
			recs, _, err := parseLogFileRecords(spec)
			if err != nil {
				return
			}
			all = append(all, recs...)
		}
		if !hasActivePlaybackJobs(all, playbackIDs) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func hasActivePlaybackJobs(records []logRecord, playbackIDs []string) bool {
	jobs := map[string]bool{}
	for _, pb := range playbackIDs {
		for job := range playbackJobs(records, pb) {
			jobs[job] = true
		}
	}
	if len(jobs) == 0 {
		return false
	}
	active := map[string]bool{}
	for _, r := range records {
		job := r.Fields["job"]
		if !jobs[job] {
			continue
		}
		if r.Msg == msgJobStarted && r.Fields["helper"] != "true" {
			active[job] = true
		} else if jobEnds[r.Msg] {
			delete(active, job)
		}
	}
	return len(active) > 0
}

// multiViewerState determines whether a concurrent multi-viewer run was cold
// or warm purely from what its own playbacks logged: reuse lines or joining an
// in-progress job mean warm; new conversion lines with no reuse mean cold;
// otherwise unknown (for example direct play only or no logs).
func multiViewerState(newRecords []logRecord, playbackIDs []string) string {
	pbSet := map[string]bool{}
	for _, pb := range playbackIDs {
		if pb != "" {
			pbSet[pb] = true
		}
	}
	if len(pbSet) == 0 {
		return "unknown"
	}
	sawNew := false
	for _, r := range newRecords {
		if !pbSet[r.Fields["playback"]] {
			continue
		}
		switch r.Msg {
		case "a playback reuses a delivery already made",
			"a playback reuses a conversion in progress",
			msgJobJoined:
			return "warm"
		case "a playback needs a new conversion":
			sawNew = true
		}
	}
	if sawNew {
		return "cold"
	}
	return "unknown"
}

func diffServerSnapshots(ctx context.Context, set capsOptions, before serverSnapshot, playbackIDs []string, titleIDs map[string]bool) (capServerMetrics, string, error) {
	after, err := takeServerSnapshot(ctx, set)
	if err != nil {
		return capServerMetrics{}, "unknown", err
	}
	var metrics capServerMetrics
	state := "unknown"
	if len(set.Logs) > 0 {
		var allRecords, newRecords []logRecord
		for _, spec := range set.Logs {
			recs, _, err := parseLogFileRecords(spec)
			if err != nil {
				return capServerMetrics{}, "unknown", err
			}
			allRecords = append(allRecords, recs...)
			from := before.logOffsets[spec]
			if from > len(recs) {
				from = len(recs)
			}
			newRecords = append(newRecords, recs[from:]...)
		}
		metrics = summarizeCapLogs(allRecords, newRecords, playbackIDs, titleIDs)
		state = multiViewerState(newRecords, playbackIDs)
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
	return metrics, state, nil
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
  const videoEl = document.getElementById("film");
  const canPlay = (mime) => videoEl.canPlayType(mime) !== "";
  const canMSE = (mime) => window.MediaSource && MediaSource.isTypeSupported && MediaSource.isTypeSupported(mime);
  const supports = (mime) => canPlay(mime) || canMSE(mime);
  const containers = [["mp4", "video/mp4"], ["webm", "video/webm"], ["mov", "video/quicktime"]]
    .filter(([, mime]) => canPlay(mime)).map(([name]) => name);

  const video = [];
  if (supports('video/mp4; codecs="avc1.640028"')) {
    video.push({
      codec: "h264", profiles: ["constrained-baseline", "baseline", "main", "high"], maxLevel: 52,
      maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [],
    });
  }
  if (profile === "4k-hdr" && supports('video/mp4; codecs="hvc1.2.4.L153.B0"')) {
    video.push({
      codec: "hevc", profiles: ["main", "main10"], maxLevel: 153,
      maxWidth: 3840, maxHeight: 2160, maxFrameRate: 60, interlaced: false, ranges: ["sdr", "hdr10"], dolbyVisionProfiles: [],
    });
  }
  const audio = [];
  if (supports('audio/mp4; codecs="mp4a.40.2"')) audio.push({ codec: "aac", maxChannels: 2 });
  if (profile === "4k-hdr" && supports('audio/mp4; codecs="ac-3"')) audio.push({ codec: "ac3", maxChannels: 6 });

  return {
    delivery: ["file", "hls"],
    file: { containers, choosesAudio: true, subtitlesByContainer: {} },
    video,
    audio,
  };
}

window.pilotCapPlay = async function pilotCapPlay(job) {
  const video = document.getElementById("film");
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
  let isSeeking = false;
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
  let firstFrameMs = null;
  let delivered = {};
  let aborted = false;
  let rejectAbort = null;
  const abortPromise = new Promise((_, reject) => { rejectAbort = reject; });
  abortPromise.catch(() => {});
  const pressed = performance.now();
  let startFilmPos = 0;
  let playedAccum = 0;
  let segStartPos = 0;

  const deadlineMs = Math.max(1000, job.timeoutMs - 1000);
  const triggerAbort = (reason) => {
    if (aborted) return;
    aborted = true;
    if (rejectAbort) rejectAbort(new Error(reason));
  };
  const deadlineTimer = setTimeout(() => triggerAbort("timeout"), deadlineMs);
  const awaitOrAbort = (p) => Promise.race([p, abortPromise]);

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
    if (video.buffered.length === 0) return;
    const ahead = video.buffered.end(video.buffered.length - 1) - video.currentTime;
    if (ahead >= 0 && (minBuf === null || ahead < minBuf)) minBuf = ahead;
  };

  const buildPartial = (status, errCode) => ({
    status,
    httpStatus: started ? 201 : 0,
    playbackId: started ? started.id : "",
    delivered,
    firstFrameMs,
    seekMs,
    playDurationMs: Math.round(performance.now() - pressed),
    playedFilmS: Math.max(0, playedAccum + Math.max(0, video.currentTime - segStartPos)),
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
    error: errCode || "",
  });

  const onWaiting = () => {
    if (isSeeking) return;
    if (stallStart === null) { stallStart = performance.now(); stallPhase = phase; }
  };
  const onPlaying = () => {
    const now = performance.now();
    if (unthrottleAt !== null && recoveryAfterUnthrottleMs === null && stallStart !== null) {
      recoveryAfterUnthrottleMs = Math.round(now - unthrottleAt);
    }
    endStall(now);
  };

  try {
    const reqBody = { titleId: job.titleId, startMs: job.startMs || 0, device: capsDevice(job.deviceProfile) };
    if (job.maxBitrateBps > 0) reqBody.maxBitrate = job.maxBitrateBps;
    const answer = await api("/api/v1/playbacks", "POST", reqBody);
    const body = await answer.json();
    if (answer.status !== 201) {
      return {
        status: "refused",
        httpStatus: answer.status,
        refusalReason: body.reason || "",
        refusalAction: body.action || "",
        playDurationMs: Math.round(performance.now() - pressed),
      };
    }
    started = body;
    const pic = (body.how && body.how.picture) || {};
    const snd = (body.how && body.how.sound) || {};
    delivered = {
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
      renditionId: body.renditionId || "",
    };

    const isHls = body.delivery === "hls" || (body.mimeType || "").includes("mpegurl");
    const mediaUrl = localLink(body.link);
    if (isHls) {
      if (!window.Hls) return buildPartial("error", "hls-unavailable");
      hls = new Hls({ enableWorker: true });
      hls.on(Hls.Events.ERROR, (_, data) => {
        const label = (data && data.details) || "unknown";
        if (label === "bufferStalledError") hlsStallEvents++;
        if (data && data.fatal) {
          hlsFatal.push(label);
          triggerAbort("hls-fatal");
        } else {
          hlsNonFatal.push(label);
        }
      });
      hls.loadSource(mediaUrl);
      hls.attachMedia(video);
    } else {
      video.src = mediaUrl;
    }

    await awaitOrAbort(new Promise((resolve, reject) => {
      video.addEventListener("loadedmetadata", () => resolve(), { once: true });
      video.addEventListener("error", () => reject(new Error("media-error")), { once: true });
    }));

    const seekSeconds = isHls
      ? Math.max(0, ((body.startMs || 0) - (body.streamStartMs || 0)) / 1000)
      : Math.max(0, ((body.startMs || 0) - (body.fileStartMs || 0)) / 1000);
    if (seekSeconds > 0) {
      isSeeking = true;
      video.currentTime = seekSeconds;
      await awaitOrAbort(new Promise((resolve) => {
        const t = setTimeout(resolve, 10000);
        video.addEventListener("seeked", () => { clearTimeout(t); resolve(); }, { once: true });
      }));
      isSeeking = false;
    }

    const firstShown = video.requestVideoFrameCallback
      ? new Promise((resolve) => video.requestVideoFrameCallback(() => resolve()))
      : new Promise((resolve) => video.addEventListener("loadeddata", resolve, { once: true }));
    await awaitOrAbort(video.play());
    await awaitOrAbort(firstShown);
    firstFrameMs = Math.round(performance.now() - pressed);

    video.addEventListener("waiting", onWaiting);
    video.addEventListener("playing", onPlaying);

    startFilmPos = video.currentTime;
    segStartPos = startFilmPos;
    let lastReportAt = performance.now();
    const reportEvery = Math.max(1000, Math.min(5000, Math.round((body.reportEveryMs || 10000) / 2)));
    const maybeReport = async (now) => {
      if (now - lastReportAt < reportEvery) return;
      lastReportAt = now;
      const posMs = Math.round((isHls ? (body.streamStartMs || 0) : (body.fileStartMs || 0)) + video.currentTime * 1000);
      await api("/api/v1/playbacks/" + body.id + "/reports", "POST", { positionMs: posMs, paused: false }).catch(() => {});
    };

    const waitLoop = async (ms) => {
      const until = performance.now() + ms;
      while (!aborted && performance.now() < until) {
        const now = performance.now();
        sampleBuf();
        await maybeReport(now);
        await sleep(250);
      }
    };

    if (job.dropAfterMs > 0) {
      await waitLoop(job.dropAfterMs);
      if (!aborted) {
        if (video.buffered.length > 0) {
          bufferAheadAtDropS = Math.max(0, video.buffered.end(video.buffered.length - 1) - video.currentTime);
        }
        phase = "throttled";
        await fetch("/__pilot/throttle?kbps=" + job.dropKbps, { method: "POST" });
        if (job.dropRecoverAfterMs > 0 && job.dropRecoverAfterMs < job.dropHoldMs) {
          await waitLoop(job.dropRecoverAfterMs);
          if (!aborted) {
            phase = "recovered";
            unthrottleAt = performance.now();
            await fetch("/__pilot/unthrottle", { method: "POST" });
            await waitLoop(job.dropHoldMs - job.dropRecoverAfterMs);
          }
        } else {
          await waitLoop(job.dropHoldMs);
        }
      }
    } else if (job.seekAtMs > 0) {
      await waitLoop(Math.round(job.holdMs / 2));
      if (!aborted) {
        playedAccum += Math.max(0, video.currentTime - segStartPos);
        isSeeking = true;
        const seekStarted = performance.now();
        video.currentTime = Math.min(Math.max(0, (body.lengthMs / 1000) - 5), startFilmPos + job.seekAtMs / 1000);
        await awaitOrAbort(new Promise((resolve) => {
          const t = setTimeout(resolve, 30000);
          video.addEventListener("seeked", () => { clearTimeout(t); resolve(); }, { once: true });
        }));
        await awaitOrAbort(new Promise((resolve) => {
          if (video.requestVideoFrameCallback) video.requestVideoFrameCallback(() => resolve());
          else setTimeout(resolve, 200);
        }));
        seekMs = Math.round(performance.now() - seekStarted);
        segStartPos = video.currentTime;
        isSeeking = false;
        await waitLoop(Math.round(job.holdMs / 2));
      }
    } else {
      await waitLoop(job.holdMs);
    }

    endStall(performance.now());
    const status = aborted ? "error" : "ok";
    const errCode = aborted ? (hlsFatal.length > 0 ? "hls-fatal" : "timeout") : "";
    return buildPartial(status, errCode);
  } catch (err) {
    endStall(performance.now());
    return buildPartial("error", (err && err.message) || "player-error");
  } finally {
    clearTimeout(deadlineTimer);
    video.removeEventListener("waiting", onWaiting);
    video.removeEventListener("playing", onPlaying);
    video.pause();
    if (hls) hls.destroy();
    if (started) await api("/api/v1/playbacks/" + started.id, "DELETE").catch(() => {});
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
    let timer = null;
    try {
      const page = await context.newPage();
      await page.goto(job.front + "/", { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => typeof window.pilotCapPlay === "function", null, { timeout: 15000 });
      const timeoutPromise = new Promise((resolve) => {
        timer = setTimeout(() => resolve({ status: "error", error: "timeout" }), job.timeoutMs + 5000);
      });
      const res = await Promise.race([
        page.evaluate((asked) => window.pilotCapPlay(asked), job),
        timeoutPromise,
      ]);
      return { index: job.index, ...res };
    } catch (err) {
      return { index: job.index, status: "error", error: (err && err.message) || "driver-error" };
    } finally {
      if (timer) clearTimeout(timer);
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
	StartMs            int64  `json:"startMs"`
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
		results[i].RefusalAction = sanitizeAction(results[i].RefusalAction)
		results[i].Error = sanitizeCapError(results[i].Error)
		results[i].HLSFatalErrors = sanitizeHLSTokens(results[i].HLSFatalErrors)
		results[i].HLSNonFatalErrors = sanitizeHLSTokens(results[i].HLSNonFatalErrors)
	}
	return results, nil
}

func applyProxyStats(res *capTrialResult, cp *capProxy) {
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
	if res.PlayDurationMs != nil && *res.PlayDurationMs > 0 {
		kbps := float64(res.MediaBytes) * 8.0 / float64(*res.PlayDurationMs)
		res.EffectiveKbps = &kbps
	}
}

func capsMediaDigest(filmsDir string, titles []capTitle) (string, error) {
	states, err := snapshotOriginals(filmsDir)
	if err != nil {
		return "", fmt.Errorf("reading --films-dir %s: %w", filmsDir, err)
	}
	names := make([]string, len(titles))
	for i, t := range titles {
		names[i] = t.Name
	}
	digest, err := mediaDigest(states, names)
	if err != nil {
		return "", fmt.Errorf("digesting --films-dir %s: %w", filmsDir, err)
	}
	return digest, nil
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
	// Fail early if any configured telemetry source is unreadable.
	if _, err := takeServerSnapshot(ctx, set); err != nil {
		return err
	}

	var digest string
	if set.FilmsDir != "" {
		digest, err = capsMediaDigest(set.FilmsDir, set.Titles)
		if err != nil {
			return err
		}
	}

	api := newClient(set.Target)
	reasons, actions, err := readContractVocabulary(ctx, set.Target)
	if err != nil {
		return err
	}
	refusalVocabulary = reasons
	actionVocabulary = actions

	ref := &player{Target: set.Target, BrowserDir: set.BrowserDir, HLSPath: set.HLSPath, Timeout: set.Timeout}
	if err := ref.CheckBrowserTools(ctx); err != nil {
		return err
	}
	page, err := ref.PageHTML(capsPageScript)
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
	rawNames := make([]string, len(set.Titles))
	for i, t := range set.Titles {
		rawNames[i] = t.Name
	}
	if err := requireTitles(titleIDs, rawNames, available); err != nil {
		return err
	}

	minBitrate := fetchMinimumMaxBitrate(ctx, api)
	netClass := networkClass(set.Target)
	rep := capsReport{
		TargetNetwork:      netClass,
		Host:               hostClass(netClass),
		MediaDigest:        digest,
		StartedAt:          time.Now().Format(time.RFC3339),
		Evidence:           evidenceLabel,
		DeviceProfile:      set.DeviceProfile,
		WorkerCPU:          set.WorkerCPU,
		MinimumMaxBitrate:  minBitrate,
		StartMs:            set.StartMs,
		HoldMs:             set.Hold.Milliseconds(),
		SeekAtMs:           set.SeekAt.Milliseconds(),
		DropAfterMs:        set.DropAfter.Milliseconds(),
		DropKbps:           set.DropKbps,
		DropHoldMs:         set.DropHold.Milliseconds(),
		DropRecoverAfterMs: set.DropRecover.Milliseconds(),
	}

	runMulti := func() error {
		if len(set.MultiCaps) == 0 {
			return nil
		}
		title := set.Titles[0]
		tID := titleIDs[title.Name]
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
				TitleID:       tID,
				Token:         tokens[i],
				StartMs:       set.StartMs,
				MaxBitrateBps: capBps,
				DeviceProfile: set.DeviceProfile,
				HoldMs:        set.Hold.Milliseconds(),
				TimeoutMs:     set.Timeout.Milliseconds(),
			}
		}
		before, err := takeServerSnapshot(ctx, set)
		if err != nil {
			for _, cp := range proxies {
				cp.Close()
			}
			return err
		}
		outcomes, runErr := runCapsBrowserBatch(ctx, set, jobs)
		for _, cp := range proxies {
			cp.Close()
		}
		if runErr != nil {
			return runErr
		}
		var pbIDs []string
		for i := range outcomes {
			outcomes[i].Kind = "multi-viewer"
			outcomes[i].Title = title.Label
			outcomes[i].MaxBitrateBps = set.MultiCaps[i]
			outcomes[i].Server = nil
			applyProxyStats(&outcomes[i], proxies[i])
			if outcomes[i].PlaybackID != "" {
				pbIDs = append(pbIDs, outcomes[i].PlaybackID)
			}
		}
		waitJobsIdle(ctx, set, pbIDs, 20*time.Second)
		mvServer, state, err := diffServerSnapshots(ctx, set, before, pbIDs, map[string]bool{tID: true})
		if err != nil {
			return err
		}
		rep.MultiViewer = append(rep.MultiViewer, capMultiRun{
			Title:   title.Label,
			State:   state,
			CapsBps: set.MultiCaps,
			Viewers: outcomes,
			Server:  mvServer,
		})
		if err := rep.write(set.Out); err != nil {
			return err
		}
		fmt.Printf("multi-viewer title=%q state=%s viewers=%d jobs=%s specs=%s cpu=%s\n",
			title.Label, state, len(set.MultiCaps), fmtJobsCol(&mvServer), fmtIntOpt(mvServer.UniqueSpecs), fmtFloatOpt(mvServer.WorkerCPUSec, 2))
		return nil
	}

	if set.MultiFirst {
		if err := runMulti(); err != nil {
			return err
		}
	}

	if !set.SkipSweep {
		for _, title := range set.Titles {
			tID := titleIDs[title.Name]
			for _, capBps := range set.Caps {
				cp, err := newCapProxy(set.Target, page)
				if err != nil {
					return err
				}
				before, err := takeServerSnapshot(ctx, set)
				if err != nil {
					cp.Close()
					return err
				}
				outcomes, runErr := runCapsBrowserBatch(ctx, set, []capsBrowserJob{{
					Index:         0,
					Front:         cp.server.URL,
					TitleID:       tID,
					Token:         token,
					StartMs:       set.StartMs,
					MaxBitrateBps: capBps,
					DeviceProfile: set.DeviceProfile,
					HoldMs:        set.Hold.Milliseconds(),
					SeekAtMs:      set.SeekAt.Milliseconds(),
					TimeoutMs:     set.Timeout.Milliseconds(),
				}})
				cp.Close()
				if runErr != nil {
					return runErr
				}
				res := outcomes[0]
				res.Kind = "cap"
				res.Title = title.Label
				res.MaxBitrateBps = capBps
				if capBps > 0 && minBitrate != nil && capBps < *minBitrate {
					res.RefusalProbe = true
				}
				applyProxyStats(&res, cp)
				var pbIDs []string
				if res.PlaybackID != "" {
					pbIDs = []string{res.PlaybackID}
					waitJobsIdle(ctx, set, pbIDs, 20*time.Second)
				}
				if res.PlaybackID == "" && res.Status != "refused" {
					res.Server = nil
				} else {
					srv, _, err := diffServerSnapshots(ctx, set, before, pbIDs, map[string]bool{tID: true})
					if err != nil {
						return err
					}
					res.Server = &srv
				}
				rep.Trials = append(rep.Trials, res)
				if err := rep.write(set.Out); err != nil {
					return err
				}
				fmt.Printf("cap title=%q maxBitrate=%d status=%s delivery=%s/%s pic=%dx%d stalled=%d(%dms) bytes=%d jobs=%s cpu=%s\n",
					title.Label, capBps, res.Status, res.Delivered.Delivery, res.Delivered.HowAs,
					res.Delivered.PictureWidth, res.Delivered.PictureHeight, res.StallCount, res.StallTotalMs,
					res.MediaBytes, fmtJobsCol(res.Server), fmtFloatOpt(cpuOpt(res.Server), 2))
			}
		}
	}

	if set.DropAfter > 0 {
		for _, title := range set.Titles {
			tID := titleIDs[title.Name]
			cp, err := newCapProxy(set.Target, page)
			if err != nil {
				return err
			}
			before, err := takeServerSnapshot(ctx, set)
			if err != nil {
				cp.Close()
				return err
			}
			outcomes, runErr := runCapsBrowserBatch(ctx, set, []capsBrowserJob{{
				Index:              0,
				Front:              cp.server.URL,
				TitleID:            tID,
				Token:              token,
				StartMs:            set.StartMs,
				MaxBitrateBps:      0,
				DeviceProfile:      set.DeviceProfile,
				DropAfterMs:        set.DropAfter.Milliseconds(),
				DropKbps:           set.DropKbps,
				DropHoldMs:         set.DropHold.Milliseconds(),
				DropRecoverAfterMs: set.DropRecover.Milliseconds(),
				TimeoutMs:          (set.DropAfter + set.DropHold + set.Timeout).Milliseconds(),
			}})
			cp.Close()
			if runErr != nil {
				return runErr
			}
			res := outcomes[0]
			res.Kind = "bandwidth-drop"
			res.Title = title.Label
			res.DropKbps = set.DropKbps
			applyProxyStats(&res, cp)
			var pbIDs []string
			if res.PlaybackID != "" {
				pbIDs = []string{res.PlaybackID}
				waitJobsIdle(ctx, set, pbIDs, 20*time.Second)
			}
			if res.PlaybackID == "" && res.Status != "refused" {
				res.Server = nil
			} else {
				srv, _, err := diffServerSnapshots(ctx, set, before, pbIDs, map[string]bool{tID: true})
				if err != nil {
					return err
				}
				res.Server = &srv
			}
			rep.Trials = append(rep.Trials, res)
			if err := rep.write(set.Out); err != nil {
				return err
			}
			fmt.Printf("drop title=%q dropKbps=%d status=%s stalls=%d(b=%d,d=%d,a=%d) bytes=%d(i=%d,t=%d,r=%d)\n",
				title.Label, set.DropKbps, res.Status, res.StallCount, res.StallsBeforeDrop, res.StallsDuringDrop, res.StallsAfterRecov,
				res.MediaBytes, res.BytesInitial, res.BytesThrottled, res.BytesRecovered)
		}
	}

	if !set.MultiFirst {
		if err := runMulti(); err != nil {
			return err
		}
	}

	if err := rep.write(set.Out); err != nil {
		return err
	}
	fmt.Printf("Wrote %s/caps-results.json and %s/caps-summary.md.\n", set.Out, set.Out)
	return nil
}

func cpuOpt(s *capServerMetrics) *float64 {
	if s == nil {
		return nil
	}
	return s.WorkerCPUSec
}
