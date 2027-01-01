// Pure-Go HTTP v1 playback consumer for `tools/pilot benchmark`:
// parses HLS multivariant and media playlists, models a bounded forward
// playback buffer distinguishing downloaded media from consumed media,
// measures true TTFB separately from response completion, bounds every retry
// loop with explicit max attempts and deadline, tracks wait percentiles,
// stalls, HTTP status codes, heartbeats, and strict subtitle/pack polling.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/stress"
)

// playResponse captures the fields the benchmark inspects from POST /api/v1/playbacks.
type playResponse struct {
	ID            string `json:"id"`
	TitleID       string `json:"titleId"`
	VersionID     string `json:"versionId"`
	Delivery      string `json:"delivery"`
	Link          string `json:"link"`
	MimeType      string `json:"mimeType"`
	LengthMs      int64  `json:"lengthMs"`
	FileStartMs   int64  `json:"fileStartMs"`
	StreamStartMs int64  `json:"streamStartMs"`
	StartMs       int64  `json:"startMs"`
	ReportEveryMs int64  `json:"reportEveryMs"`
	RenditionID   string `json:"renditionId"`
	SelectedAudio string `json:"selectedAudioTrackId"`
	SelectedSub   string `json:"selectedSubtitleTrackId"`
	How           struct {
		As      string `json:"as"`
		Picture struct {
			Sent              string `json:"sent"`
			Codec             string `json:"codec"`
			Width             int    `json:"width"`
			Height            int    `json:"height"`
			HDR               string `json:"hdr"`
			Shown             string `json:"shown"`
			RangePreservation string `json:"rangePreservation"`
			FilmCodec         string `json:"filmCodec"`
			FilmWidth         int    `json:"filmWidth"`
			FilmHeight        int    `json:"filmHeight"`
		} `json:"picture"`
		Sound struct {
			Sent         string `json:"sent"`
			Codec        string `json:"codec"`
			Channels     int    `json:"channels"`
			FilmCodec    string `json:"filmCodec"`
			FilmChannels int    `json:"filmChannels"`
		} `json:"sound"`
		Why []string `json:"why"`
	} `json:"how"`
	Audio []struct {
		TrackID       string `json:"trackId"`
		Delivery      string `json:"delivery"`
		Reason        string `json:"reason"`
		HLSRenditions []struct {
			HLSRenditionID string `json:"hlsRenditionId"`
			GroupID        string `json:"groupId"`
			Name           string `json:"name"`
			Codec          string `json:"codec"`
			Channels       int    `json:"channels"`
		} `json:"hlsRenditions"`
	} `json:"audio"`
	Subtitles []struct {
		TrackID  string `json:"trackId"`
		Delivery string `json:"delivery"`
		Link     string `json:"link"`
		Reason   string `json:"reason"`
	} `json:"subtitles"`
}

func (p playResponse) summary() *playbackSummary {
	separate := false
	renditions := 0
	for _, a := range p.Audio {
		if a.Delivery == "separate-stream" {
			separate = true
		}
		renditions += len(a.HLSRenditions)
	}
	return &playbackSummary{
		Delivery:         p.Delivery,
		HowAs:            p.How.As,
		PictureSent:      p.How.Picture.Sent,
		PictureCodec:     p.How.Picture.Codec,
		PictureWidth:     p.How.Picture.Width,
		PictureHeight:    p.How.Picture.Height,
		FilmHDR:          p.How.Picture.HDR,
		ShownRange:       p.How.Picture.Shown,
		RangePreserved:   p.How.Picture.RangePreservation,
		SoundSent:        p.How.Sound.Sent,
		SoundCodec:       p.How.Sound.Codec,
		SoundChannels:    p.How.Sound.Channels,
		Why:              p.How.Why,
		RenditionID:      p.RenditionID,
		LengthMs:         p.LengthMs,
		SeparateAudio:    separate,
		AudioRenditions:  renditions,
		SubtitleTrackCnt: len(p.Subtitles),
	}
}

// retryPolicy bounds every retry loop by both attempt count and wall-clock deadline.
type retryPolicy struct {
	MaxAttempts int
	Budget      time.Duration
}

func (r *benchmarkRunner) retryPolicy() retryPolicy {
	maxA := r.opt.MaxRetries
	if maxA <= 0 {
		maxA = 5
	}
	budget := r.opt.RetryBudget
	if budget <= 0 {
		budget = 30 * time.Second
	}
	return retryPolicy{MaxAttempts: maxA, Budget: budget}
}

// startPlayFull calls POST /api/v1/playbacks directly and parses the full Playback JSON.
func (r *benchmarkRunner) startPlayFull(ctx context.Context, token string, payload map[string]any) (playResponse, time.Duration, int, string, error) {
	return r.startPlayWithClient(ctx, r.api, token, payload)
}

func (r *benchmarkRunner) startPlayWithClient(ctx context.Context, api *client, token string, payload map[string]any) (playResponse, time.Duration, int, string, error) {
	started := time.Now()
	got, err := api.Send(ctx, http.MethodPost, "/api/"+apiVersion(api)+"/playbacks", token, payload)
	elapsed := time.Since(started)
	if err != nil {
		return playResponse{}, elapsed, 0, "", err
	}
	if got.Status != http.StatusCreated {
		reason := got.Reason
		if reason == "" {
			reason = fmt.Sprintf("status-%d", got.Status)
		}
		return playResponse{}, elapsed, got.Status, reason, nil
	}
	var pb playResponse
	if err := json.Unmarshal(got.Body, &pb); err != nil {
		return playResponse{}, elapsed, got.Status, "", fmt.Errorf("decoding play response: %w", err)
	}
	return pb, elapsed, got.Status, "", nil
}

// resolveMediaURL resolves a server-relative link or playlist-relative URI against base.
func resolveMediaURL(base, ref string) (string, error) {
	parsedRef, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", err
	}
	if parsedRef.Scheme != "" && parsedRef.Host != "" {
		return parsedRef.String(), nil
	}
	parsedBase, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	return parsedBase.ResolveReference(parsedRef).String(), nil
}

// hlsMultivariant holds parsed entries from main.m3u8.
type hlsMultivariant struct {
	VideoURI       string
	AudioGroup     string // The sound group of the stream VideoURI names, if it names one.
	StartOffsetSec float64
	HasStartOffset bool
	Audio          []hlsAudioRendition
}

// chosenSound is the sound a player takes beside the picture: the default one of the picture's group. A combined
// stream lists none.
func (mv hlsMultivariant) chosenSound() (hlsAudioRendition, bool) {
	for _, a := range mv.Audio {
		if a.Default && a.URI != "" && (mv.AudioGroup == "" || a.GroupID == mv.AudioGroup) {
			return a, true
		}
	}
	return hlsAudioRendition{}, false
}

type hlsAudioRendition struct {
	GroupID           string
	Name              string
	Language          string
	StableRenditionID string
	URI               string
	Default           bool
	AutoSelect        bool
}

// hlsMediaPlaylist holds parsed entries from index.m3u8.
type hlsMediaPlaylist struct {
	TargetDuration float64
	MediaSequence  int
	StartOffsetSec float64
	HasStartOffset bool
	MapURI         string
	Segments       []hlsSegment
	EndList        bool
}

type hlsSegment struct {
	Sequence int
	Duration float64
	URI      string
}

var hlsAttrRe = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func parseHLSAttrs(line string) map[string]string {
	out := make(map[string]string)
	for _, m := range hlsAttrRe.FindAllStringSubmatch(line, -1) {
		val := m[2]
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		out[m[1]] = val
	}
	return out
}

func parseHLSMultivariant(text string) hlsMultivariant {
	var mv hlsMultivariant
	lines := strings.Split(text, "\n")
	expectStreamURI := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-START:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-START:"))
			if off, err := strconv.ParseFloat(attrs["TIME-OFFSET"], 64); err == nil {
				mv.StartOffsetSec = off
				mv.HasStartOffset = true
			}
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if attrs["TYPE"] == "AUDIO" {
				mv.Audio = append(mv.Audio, hlsAudioRendition{
					GroupID:           attrs["GROUP-ID"],
					Name:              attrs["NAME"],
					Language:          attrs["LANGUAGE"],
					StableRenditionID: attrs["STABLE-RENDITION-ID"],
					URI:               attrs["URI"],
					Default:           attrs["DEFAULT"] == "YES",
					AutoSelect:        attrs["AUTOSELECT"] == "YES",
				})
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			expectStreamURI = true
			if mv.VideoURI == "" {
				mv.AudioGroup = parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))["AUDIO"]
			}
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if expectStreamURI && mv.VideoURI == "" {
				mv.VideoURI = line
				expectStreamURI = false
			}
		}
	}
	return mv
}

func parseHLSMediaPlaylist(text string) hlsMediaPlaylist {
	var pl hlsMediaPlaylist
	nextSeq := 0
	var nextDur float64
	haveExtInf := false
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "#EXT-X-START:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-START:"))
			if off, err := strconv.ParseFloat(attrs["TIME-OFFSET"], 64); err == nil {
				pl.StartOffsetSec = off
				pl.HasStartOffset = true
			}
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			v, _ := strconv.ParseFloat(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 64)
			pl.TargetDuration = v
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			v, _ := strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			pl.MediaSequence = v
			nextSeq = v
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseHLSAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			pl.MapURI = attrs["URI"]
		case strings.HasPrefix(line, "#EXTINF:"):
			part := strings.TrimPrefix(line, "#EXTINF:")
			if comma := strings.IndexByte(part, ','); comma >= 0 {
				part = part[:comma]
			}
			v, _ := strconv.ParseFloat(strings.TrimSpace(part), 64)
			nextDur = v
			haveExtInf = true
		case line == "#EXT-X-ENDLIST":
			pl.EndList = true
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if haveExtInf {
				pl.Segments = append(pl.Segments, hlsSegment{
					Sequence: nextSeq,
					Duration: nextDur,
					URI:      line,
				})
				nextSeq++
				haveExtInf = false
				nextDur = 0
			}
		}
	}
	return pl
}

// statusCounter safely counts HTTP statuses across concurrent fetches.
type statusCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newStatusCounter() *statusCounter {
	return &statusCounter{counts: make(map[string]int)}
}

func (sc *statusCounter) add(status int) {
	sc.mu.Lock()
	sc.counts[strconv.Itoa(status)]++
	sc.mu.Unlock()
}

func (sc *statusCounter) snapshot() map[string]int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if len(sc.counts) == 0 {
		return nil
	}
	out := make(map[string]int, len(sc.counts))
	for k, v := range sc.counts {
		out[k] = v
	}
	return out
}

// computeWaitPercentiles calculates p50, p95, p99, and max over raw measured waits.
func computeWaitPercentiles(samples []time.Duration) waitPercentiles {
	if len(samples) == 0 {
		return waitPercentiles{}
	}
	return waitPercentiles{
		Count: len(samples),
		P50Ms: stress.Percentile(samples, 50).Milliseconds(),
		P95Ms: stress.Percentile(samples, 95).Milliseconds(),
		P99Ms: stress.Percentile(samples, 99).Milliseconds(),
		MaxMs: stress.Percentile(samples, 100).Milliseconds(),
	}
}

// playbackBuffer models a realistic bounded forward media buffer separating
// downloaded media from consumed playback time on a 1x real-time clock.
type playbackBuffer struct {
	capSec        float64
	downloadedSec float64
	consumedSec   float64
	playing       bool
	stalled       bool
	stallStart    time.Time
	lastTick      time.Time
	stallCount    int
	stallTotalMs  int64
	stallMaxMs    int64
	minAheadSec   float64
	hasMinAhead   bool
}

func newPlaybackBuffer(capSec float64) *playbackBuffer {
	if capSec <= 0 {
		capSec = 10.0
	}
	return &playbackBuffer{capSec: capSec}
}

// advance advances the playback clock from lastTick to now, consuming buffered
// media at 1x real time and recording stalls whenever the buffer empties.
func (pb *playbackBuffer) advance(now time.Time) {
	if !pb.playing {
		pb.lastTick = now
		return
	}
	dt := now.Sub(pb.lastTick).Seconds()
	pb.lastTick = now
	if dt < 0 {
		dt = 0
	}
	avail := pb.downloadedSec - pb.consumedSec
	if avail <= 0 {
		if !pb.stalled {
			pb.stalled = true
			pb.stallStart = now
			pb.stallCount++
		}
		pb.recordAhead(0)
		return
	}
	if avail >= dt {
		pb.consumedSec += dt
		if pb.stalled {
			pb.closeStall(now)
		}
	} else {
		// Partially drained then hit empty.
		pb.consumedSec = pb.downloadedSec
		if !pb.stalled {
			pb.stalled = true
			pb.stallStart = now.Add(-time.Duration((dt - avail) * float64(time.Second)))
			pb.stallCount++
		}
	}
	pb.recordAhead(pb.downloadedSec - pb.consumedSec)
}

func (pb *playbackBuffer) addMedia(durSec float64, now time.Time) {
	pb.advance(now)
	if durSec > 0 {
		pb.downloadedSec += durSec
	}
	if !pb.playing && pb.downloadedSec > 0 {
		pb.playing = true
		pb.lastTick = now
	}
	if pb.stalled && pb.downloadedSec > pb.consumedSec {
		pb.closeStall(now)
	}
	pb.recordAhead(pb.downloadedSec - pb.consumedSec)
}

func (pb *playbackBuffer) closeStall(now time.Time) {
	durMs := now.Sub(pb.stallStart).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	pb.stallTotalMs += durMs
	if durMs > pb.stallMaxMs {
		pb.stallMaxMs = durMs
	}
	pb.stalled = false
}

func (pb *playbackBuffer) finish(now time.Time) {
	pb.advance(now)
	if pb.stalled {
		pb.closeStall(now)
	}
}

func (pb *playbackBuffer) recordAhead(ahead float64) {
	if ahead < 0 {
		ahead = 0
	}
	if !pb.hasMinAhead || ahead < pb.minAheadSec {
		pb.minAheadSec = ahead
		pb.hasMinAhead = true
	}
}

func (pb *playbackBuffer) aheadSec() float64 {
	a := pb.downloadedSec - pb.consumedSec
	if a < 0 {
		return 0
	}
	return a
}

func (pb *playbackBuffer) shouldPauseFetch() bool {
	return pb.playing && pb.aheadSec() >= pb.capSec
}

func (pb *playbackBuffer) stallMetrics() stallMetrics {
	return stallMetrics{Count: pb.stallCount, TotalMs: pb.stallTotalMs, MaxMs: pb.stallMaxMs}
}

// parseRetryAfterSeconds parses an integer Retry-After header, clamped to [1, 10]s.
func parseRetryAfterSeconds(raw string) time.Duration {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		if v > 10 {
			v = 10
		}
		return time.Duration(v) * time.Second
	}
	return time.Second
}

// parseContentRange parses HTTP Content-Range ("bytes start-end/total").
func parseContentRange(header string) (start, end, total int64, ok bool) {
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(h, "bytes ") {
		return 0, 0, 0, false
	}
	parts := strings.SplitN(strings.TrimPrefix(h, "bytes "), "/", 2)
	if len(parts) != 2 {
		return 0, 0, 0, false
	}
	totalVal, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || totalVal <= 0 {
		return 0, 0, 0, false
	}
	span := strings.SplitN(strings.TrimSpace(parts[0]), "-", 2)
	if len(span) != 2 {
		return 0, 0, totalVal, false
	}
	sVal, err1 := strconv.ParseInt(strings.TrimSpace(span[0]), 10, 64)
	eVal, err2 := strconv.ParseInt(strings.TrimSpace(span[1]), 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, totalVal, false
	}
	return sVal, eVal, totalVal, true
}

// fetchResult carries response bytes alongside separate TTFB and full latency measurements.
type fetchResult struct {
	Body         []byte
	Status       int
	RetryAfter   string
	ContentRange string
	TTFB         time.Duration
	Latency      time.Duration
	Err          error
}

func (r *benchmarkRunner) fetchURLFull(ctx context.Context, targetURL string, headers map[string]string, sc *statusCounter) fetchResult {
	reqCtx, cancel := context.WithTimeout(ctx, r.opt.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fetchResult{Err: plainRequestError(err)}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	started := time.Now()
	resp, err := r.httpClient.Do(req)
	if err != nil {
		elapsed := time.Since(started)
		return fetchResult{TTFB: elapsed, Latency: elapsed, Err: plainRequestError(err)}
	}
	defer resp.Body.Close()

	// Measure true TTFB on the first body byte (or headers if body is empty).
	var first [1]byte
	n, firstErr := resp.Body.Read(first[:])
	ttfb := time.Since(started)
	var data []byte
	var readErr error
	if n > 0 {
		data = append(data, first[0])
	}
	if firstErr == nil {
		rest, rErr := io.ReadAll(io.LimitReader(resp.Body, (32<<20)-int64(len(data))))
		data = append(data, rest...)
		readErr = rErr
	} else if firstErr != io.EOF {
		readErr = firstErr
	}
	latency := time.Since(started)
	sc.add(resp.StatusCode)
	fr := fetchResult{
		Body:         data,
		Status:       resp.StatusCode,
		RetryAfter:   resp.Header.Get("Retry-After"),
		ContentRange: resp.Header.Get("Content-Range"),
		TTFB:         ttfb,
		Latency:      latency,
	}
	if readErr != nil {
		fr.Err = plainRequestError(readErr)
	}
	return fr
}

// fetchURL preserves the concise helper shape used by subtitle/audio-switch helpers.
func (r *benchmarkRunner) fetchURL(ctx context.Context, targetURL string, headers map[string]string, sc *statusCounter) (body []byte, status int, retryAfter string, latency time.Duration, err error) {
	fr := r.fetchURLFull(ctx, targetURL, headers, sc)
	return fr.Body, fr.Status, fr.RetryAfter, fr.Latency, fr.Err
}

// consumeResult holds everything collected from sustaining one playback stream.
type consumeResult struct {
	Startup               startupMetrics
	Sustained             sustainedMetrics
	Waits                 waitPercentiles
	TTFBWaits             waitPercentiles
	RawWaits              []time.Duration
	RawTTFBs              []time.Duration
	Stalls                stallMetrics
	Statuses              map[string]int
	CapturedMedia         []byte
	CaptureSuffix         string
	DroppedSegs           int
	RetriedReqs           int
	FatalErr              error
	Multivariant          *hlsMultivariant
	PlaylistURL           string
	StreamURL             string
	ActiveAudioID         string
	FirstSeq              int
	LastSeq               int
	LandedOffsetSec       float64
	TargetDurationSec     float64
	FileRangeStart        int64
	FileTotalBytes        int64
	DisruptionObserved    bool
	DisruptionSignal      string
	PreKillLastSeq        int
	PreKillBufferAheadSec float64
	PostKillRecoveryMs    int64
	BeyondPreKillBuffer   bool
}

type consumeHooks struct {
	// OnAfterFirstSegment runs once immediately after the first media segment succeeds.
	OnAfterFirstSegment func(lastSeq int, bufferAheadSec float64)
	// MaxDuration overrides opt.SustainDuration when > 0.
	MaxDuration time.Duration
	// MaxCaptureBytes caps captured fMP4/file bytes kept for ffprobe/quality.
	MaxCaptureBytes int
	// StartOffsetBytes sets initial byte offset for direct-file seek probes.
	StartOffsetBytes int64
	// SkipReport disables background playback heartbeats.
	SkipReport bool
	// PaceRealtime pauses fetching while the bounded forward buffer is full.
	PaceRealtime bool
	// StopAfterFirstSegment stops right after the first media chunk/segment (used by seek probes).
	StopAfterFirstSegment bool
	// WaitBeyondPreKill keeps fetching after OnAfterFirstSegment until sequence advances
	// strictly past preKillLastSeq + 1 and beyond pre-kill buffer ahead.
	WaitBeyondPreKill bool
	// DisruptionTime returns the wall-clock time the kill was issued (zero before kill).
	DisruptionTime func() time.Time
}

func (r *benchmarkRunner) consumePlayback(ctx context.Context, token string, pb playResponse, playTime time.Time, playRespMs int64, hooks consumeHooks) consumeResult {
	return r.consumePlaybackWithClient(ctx, r.api, token, pb, playTime, playRespMs, hooks)
}

func (r *benchmarkRunner) consumePlaybackWithClient(ctx context.Context, api *client, token string, pb playResponse, playTime time.Time, playRespMs int64, hooks consumeHooks) consumeResult {
	if pb.Delivery == "file" {
		return r.consumeDirectFile(ctx, api, token, pb, playTime, playRespMs, hooks)
	}
	return r.consumeHLS(ctx, api, token, pb, playTime, playRespMs, hooks)
}

func (r *benchmarkRunner) consumeDirectFile(ctx context.Context, api *client, token string, pb playResponse, playTime time.Time, playRespMs int64, hooks consumeHooks) consumeResult {
	sc := newStatusCounter()
	res := consumeResult{
		Startup:       startupMetrics{PlayResponseMs: playRespMs},
		CaptureSuffix: ".mp4",
	}
	duration := hooks.MaxDuration
	if duration <= 0 {
		duration = r.opt.SustainDuration
	}
	maxCap := hooks.MaxCaptureBytes
	if maxCap <= 0 {
		maxCap = 8 << 20
	}
	mediaURL, err := resolveMediaURL(r.opt.Target, pb.Link)
	if err != nil {
		res.FatalErr = err
		res.Statuses = sc.snapshot()
		return res
	}

	var waits []time.Duration
	var ttfbs []time.Duration
	buf := newPlaybackBuffer(r.opt.BufferSeconds)
	const chunkSize int64 = 1 << 20 // 1 MiB byte-range chunks
	offset := hooks.StartOffsetBytes
	var totalBytes int64
	var bytesPerSec float64
	bitrateKnown := false
	chunks := 0
	reportsSent, reportFails := 0, 0
	startConsume := time.Now()
	deadline := startConsume.Add(duration)
	nextReport := startConsume.Add(reportInterval(pb.ReportEveryMs))
	firstByteRecorded := false

	for {
		if ctx.Err() != nil {
			break
		}
		if hooks.PaceRealtime && bitrateKnown && buf.shouldPauseFetch() {
			wait := time.Duration((buf.aheadSec() - buf.capSec + 1.0) * float64(time.Second))
			if wait <= 0 {
				wait = 50 * time.Millisecond
			}
			if rem := time.Until(deadline); rem > 0 && wait > rem {
				wait = rem
			}
			sleepCtx(ctx, wait)
			buf.advance(time.Now())
			if time.Now().After(deadline) {
				break
			}
			continue
		}
		rng := fmt.Sprintf("bytes=%d-%d", offset, offset+chunkSize-1)
		fr := r.fetchURLFull(ctx, mediaURL, map[string]string{"Range": rng}, sc)
		waits = append(waits, fr.Latency)
		ttfbs = append(ttfbs, fr.TTFB)
		if fr.Err != nil {
			res.DroppedSegs++
			res.FatalErr = fr.Err
			break
		}
		if fr.Status == http.StatusRequestedRangeNotSatisfiable {
			break
		}
		if fr.Status != http.StatusOK && fr.Status != http.StatusPartialContent {
			res.DroppedSegs++
			res.FatalErr = fmt.Errorf("direct file fetch returned HTTP %d", fr.Status)
			break
		}
		if chunks == 0 {
			if s, _, total, ok := parseContentRange(fr.ContentRange); ok {
				res.FileRangeStart = s
				res.FileTotalBytes = total
				if pb.LengthMs > 0 {
					bytesPerSec = float64(total) / (float64(pb.LengthMs) / 1000.0)
					if bytesPerSec > 0 {
						bitrateKnown = true
					}
				}
			}
			if !firstByteRecorded {
				res.Startup.FirstByteMs = time.Since(playTime).Milliseconds() - (fr.Latency - fr.TTFB).Milliseconds()
				if res.Startup.FirstByteMs < playRespMs {
					res.Startup.FirstByteMs = playRespMs
				}
				firstByteRecorded = true
			}
			res.Startup.FirstSegmentMs = time.Since(playTime).Milliseconds()
			if hooks.OnAfterFirstSegment != nil {
				hooks.OnAfterFirstSegment(chunks, buf.aheadSec())
			}
		}
		if len(res.CapturedMedia) < maxCap {
			need := maxCap - len(res.CapturedMedia)
			if need > len(fr.Body) {
				need = len(fr.Body)
			}
			res.CapturedMedia = append(res.CapturedMedia, fr.Body[:need]...)
		}
		totalBytes += int64(len(fr.Body))
		offset += int64(len(fr.Body))
		chunks++

		if bitrateKnown {
			buf.addMedia(float64(len(fr.Body))/bytesPerSec, time.Now())
		}
		if hooks.StopAfterFirstSegment {
			break
		}
		if !hooks.SkipReport && time.Now().After(nextReport) {
			posMs := pb.StartMs
			if bitrateKnown {
				posMs = pb.StartMs + int64(buf.consumedSec*1000)
			}
			if _, st, repErr := api.Report(ctx, token, pb.ID, posMs, false); repErr == nil && st == http.StatusNoContent {
				reportsSent++
			} else {
				reportFails++
			}
			nextReport = time.Now().Add(reportInterval(pb.ReportEveryMs))
		}
		if len(fr.Body) < int(chunkSize) || time.Now().After(deadline) {
			break
		}
	}

	now := time.Now()
	if bitrateKnown {
		buf.finish(now)
	}
	elapsed := now.Sub(startConsume)
	filmMs := int64(buf.downloadedSec * 1000)
	consumedMs := int64(buf.consumedSec * 1000)
	ratio := 0.0
	kbps := 0.0
	if elapsed > 0 {
		kbps = (float64(totalBytes) * 8.0 / 1000.0) / elapsed.Seconds()
		if bitrateKnown {
			ratio = buf.downloadedSec / elapsed.Seconds()
		}
	}
	minAhead := 0.0
	if buf.hasMinAhead {
		minAhead = buf.minAheadSec
	}
	res.Sustained = sustainedMetrics{
		ElapsedMs:          elapsed.Milliseconds(),
		FilmDurationMs:     filmMs,
		DownloadedMs:       filmMs,
		ConsumedMs:         consumedMs,
		BufferCapSec:       buf.capSec,
		BitrateEstimated:   bitrateKnown,
		DeliveryRatio:      ratio,
		EffectiveKbps:      kbps,
		BytesFetched:       totalBytes,
		SegmentCount:       chunks,
		ReportsSent:        reportsSent,
		ReportFailures:     reportFails,
		MinBufferAheadSec:  minAhead,
		LastBufferAheadSec: buf.aheadSec(),
	}
	res.RawWaits = waits
	res.RawTTFBs = ttfbs
	res.Waits = computeWaitPercentiles(waits)
	res.TTFBWaits = computeWaitPercentiles(ttfbs)
	res.Stalls = buf.stallMetrics()
	res.Statuses = sc.snapshot()
	return res
}

func (r *benchmarkRunner) consumeHLS(ctx context.Context, api *client, token string, pb playResponse, playTime time.Time, playRespMs int64, hooks consumeHooks) consumeResult {
	sc := newStatusCounter()
	policy := r.retryPolicy()
	res := consumeResult{
		Startup:       startupMetrics{PlayResponseMs: playRespMs},
		CaptureSuffix: ".mp4",
		FirstSeq:      -1,
		LastSeq:       -1,
	}
	duration := hooks.MaxDuration
	if duration <= 0 {
		duration = r.opt.SustainDuration
	}
	maxCap := hooks.MaxCaptureBytes
	if maxCap <= 0 {
		maxCap = 12 << 20
	}

	mainURL, err := resolveMediaURL(r.opt.Target, pb.Link)
	if err != nil {
		res.FatalErr = err
		res.Statuses = sc.snapshot()
		return res
	}
	res.PlaylistURL = mainURL

	var waits []time.Duration
	var ttfbs []time.Duration
	buf := newPlaybackBuffer(r.opt.BufferSeconds)
	playlistFetches := 0
	retried := 0
	dropped := 0
	streamMoves := 0

	noteDisruption := func(signal string) {
		if hooks.DisruptionTime != nil && !hooks.DisruptionTime().IsZero() && !res.DisruptionObserved {
			res.DisruptionObserved = true
			res.DisruptionSignal = signal
		}
	}

	loadMain := func() (hlsMultivariant, string, error) {
		retryDeadline := time.Now().Add(policy.Budget)
		for attempt := 0; attempt < policy.MaxAttempts; attempt++ {
			if ctx.Err() != nil {
				return hlsMultivariant{}, "", ctx.Err()
			}
			fr := r.fetchURLFull(ctx, mainURL, nil, sc)
			waits = append(waits, fr.Latency)
			ttfbs = append(ttfbs, fr.TTFB)
			playlistFetches++
			if fr.Err != nil {
				noteDisruption("main-playlist-error")
				if attempt == policy.MaxAttempts-1 || time.Now().After(retryDeadline) {
					return hlsMultivariant{}, "", fr.Err
				}
				retried++
				sleepCtx(ctx, 300*time.Millisecond)
				continue
			}
			if fr.Status == http.StatusServiceUnavailable || fr.Status == http.StatusTooManyRequests {
				noteDisruption(fmt.Sprintf("main-playlist-http-%d", fr.Status))
				if attempt == policy.MaxAttempts-1 || time.Now().After(retryDeadline) {
					return hlsMultivariant{}, "", fmt.Errorf("main playlist returned HTTP %d after %d attempts", fr.Status, attempt+1)
				}
				retried++
				sleepCtx(ctx, parseRetryAfterSeconds(fr.RetryAfter))
				continue
			}
			if fr.Status != http.StatusOK {
				return hlsMultivariant{}, "", fmt.Errorf("main playlist returned HTTP %d", fr.Status)
			}
			mv := parseHLSMultivariant(string(fr.Body))
			if mv.VideoURI == "" {
				return mv, mainURL, nil
			}
			streamURL, resErr := resolveMediaURL(mainURL, mv.VideoURI)
			if resErr != nil {
				return hlsMultivariant{}, "", resErr
			}
			return mv, streamURL, nil
		}
		return hlsMultivariant{}, "", fmt.Errorf("main playlist exhausted retries")
	}

	mv, streamURL, err := loadMain()
	if err != nil {
		res.FatalErr = err
		res.RetriedReqs = retried
		res.RawWaits = waits
		res.RawTTFBs = ttfbs
		res.Waits = computeWaitPercentiles(waits)
		res.TTFBWaits = computeWaitPercentiles(ttfbs)
		res.Statuses = sc.snapshot()
		return res
	}
	res.Multivariant = &mv
	res.StreamURL = streamURL
	if sound, ok := mv.chosenSound(); ok {
		res.ActiveAudioID = sound.StableRenditionID
	}
	res.Startup.PlaylistMs = time.Since(playTime).Milliseconds()

	var totalBytes, initBytes int64
	segCount := 0
	seenInit := ""
	nextSeq := -1
	reportsSent, reportFails := 0, 0
	startConsume := time.Now()
	deadline := startConsume.Add(duration)
	nextReport := startConsume.Add(reportInterval(pb.ReportEveryMs))
	firstSegHookFired := false
	firstByteRecorded := false
	postKillRecovered := false
	preKillDownloadedSec := 0.0
	idleRetries := 0
	idleDeadline := time.Now().Add(policy.Budget)
	playlistRetries := 0
	playlistRetryDeadline := time.Now().Add(policy.Budget)
	moveCount := 0

	// The chosen sound's segments by number, read once from its playlist.
	soundList := ""
	soundSegments := map[int]string{}
	// fetchSound takes the sound that goes with picture segment seq. Media is buffered only once it has both, so a
	// late or failed sound segment stalls or ends the playback as a picture segment would.
	// shortcut: the sound is fetched after the picture, not beside it as a player does, which overstates the stalls of
	// a link slow enough for that to matter; fetch them together if it does.
	fetchSound := func(seq int) (fetchResult, bool) {
		sound, ok := mv.chosenSound()
		if !ok {
			return fetchResult{}, true
		}
		listURL, err := resolveMediaURL(mainURL, sound.URI)
		if err != nil {
			return fetchResult{Err: err}, false
		}
		fetch := func(ref string) (fetchResult, bool) {
			target, err := resolveMediaURL(listURL, ref)
			if err != nil {
				return fetchResult{Err: err}, false
			}
			return r.fetchWithRetryBounded(ctx, target, sc, &waits, &ttfbs, &retried, &dropped, policy, noteDisruption)
		}
		if listURL != soundList {
			got, ok := fetch(listURL)
			if !ok {
				return got, false
			}
			playlistFetches++
			pl := parseHLSMediaPlaylist(string(got.Body))
			if len(pl.Segments) == 0 {
				return fetchResult{Err: fmt.Errorf("the sound playlist lists no segments")}, false
			}
			if pl.MapURI != "" {
				init, ok := fetch(pl.MapURI)
				if !ok {
					return init, false
				}
				initBytes += int64(len(init.Body))
				totalBytes += int64(len(init.Body))
			}
			clear(soundSegments)
			for _, seg := range pl.Segments {
				soundSegments[seg.Sequence] = seg.URI
			}
			soundList = listURL
		}
		uri, ok := soundSegments[seq]
		if !ok {
			return fetchResult{}, true // The sound ends before the picture.
		}
		return fetch(uri)
	}

	for {
		if ctx.Err() != nil {
			break
		}
		if hooks.PaceRealtime && buf.shouldPauseFetch() {
			wait := time.Duration((buf.aheadSec() - buf.capSec + 1.0) * float64(time.Second))
			if wait <= 0 {
				wait = 50 * time.Millisecond
			}
			if rem := time.Until(deadline); rem > 0 && wait > rem {
				wait = rem
			}
			sleepCtx(ctx, wait)
			buf.advance(time.Now())
			if time.Now().After(deadline) {
				break
			}
			continue
		}
		fr := r.fetchURLFull(ctx, streamURL, nil, sc)
		waits = append(waits, fr.Latency)
		ttfbs = append(ttfbs, fr.TTFB)
		playlistFetches++
		if fr.Err != nil {
			dropped++
			noteDisruption("playlist-error")
			playlistRetries++
			if playlistRetries >= policy.MaxAttempts || time.Now().After(playlistRetryDeadline) || time.Now().After(deadline) {
				res.FatalErr = fr.Err
				break
			}
			retried++
			sleepCtx(ctx, 300*time.Millisecond)
			continue
		}
		if fr.Status == http.StatusConflict {
			streamMoves++
			moveCount++
			noteDisruption("playlist-stream-moved")
			if moveCount >= policy.MaxAttempts || time.Now().After(playlistRetryDeadline) {
				res.FatalErr = fmt.Errorf("exceeded stream-moved retry bound (%d)", moveCount)
				break
			}
			retried++
			newMV, newStream, mvErr := loadMain()
			if mvErr != nil {
				res.FatalErr = mvErr
				break
			}
			mv = newMV
			res.Multivariant = &mv
			streamURL = newStream
			res.StreamURL = streamURL
			seenInit = ""
			continue
		}
		if fr.Status == http.StatusServiceUnavailable || fr.Status == http.StatusTooManyRequests {
			noteDisruption(fmt.Sprintf("playlist-http-%d", fr.Status))
			playlistRetries++
			if playlistRetries >= policy.MaxAttempts || time.Now().After(playlistRetryDeadline) {
				res.FatalErr = fmt.Errorf("media playlist returned HTTP %d after %d retries", fr.Status, playlistRetries)
				break
			}
			retried++
			sleepCtx(ctx, parseRetryAfterSeconds(fr.RetryAfter))
			continue
		}
		if fr.Status != http.StatusOK {
			res.FatalErr = fmt.Errorf("media playlist returned HTTP %d", fr.Status)
			break
		}
		playlistRetries = 0
		playlistRetryDeadline = time.Now().Add(policy.Budget)

		pl := parseHLSMediaPlaylist(string(fr.Body))
		if pl.TargetDuration > res.TargetDurationSec {
			res.TargetDurationSec = pl.TargetDuration
		}
		if pl.MapURI != "" && pl.MapURI != seenInit {
			initURL, initErr := resolveMediaURL(streamURL, pl.MapURI)
			if initErr != nil {
				res.FatalErr = initErr
				break
			}
			initFR, initOK := r.fetchWithRetryBounded(ctx, initURL, sc, &waits, &ttfbs, &retried, &dropped, policy, noteDisruption)
			if initFR.Status == http.StatusConflict {
				streamMoves++
				moveCount++
				noteDisruption("init-stream-moved")
				if moveCount >= policy.MaxAttempts {
					res.FatalErr = fmt.Errorf("exceeded stream-moved retry bound on init segment")
					break
				}
				if newMV, newStream, mvErr := loadMain(); mvErr == nil {
					mv = newMV
					res.Multivariant = &mv
					streamURL = newStream
					res.StreamURL = streamURL
				}
				seenInit = ""
				continue
			}
			if !initOK {
				if initFR.Err != nil {
					res.FatalErr = initFR.Err
				} else {
					res.FatalErr = fmt.Errorf("init segment returned HTTP %d", initFR.Status)
				}
				break
			}
			seenInit = pl.MapURI
			initBytes += int64(len(initFR.Body))
			totalBytes += int64(len(initFR.Body))
			// Append whole fMP4 init segment only; never slice mid-box.
			if len(res.CapturedMedia)+len(initFR.Body) <= maxCap {
				res.CapturedMedia = append(res.CapturedMedia, initFR.Body...)
			}
		}

		// Determine initial segment offset from #EXT-X-START or (startMs - streamStartMs).
		if nextSeq < 0 {
			seekOffsetSec := 0.0
			switch {
			case pl.HasStartOffset && pl.StartOffsetSec > 0:
				seekOffsetSec = pl.StartOffsetSec
			case mv.HasStartOffset && mv.StartOffsetSec > 0:
				seekOffsetSec = mv.StartOffsetSec
			case pb.StartMs > pb.StreamStartMs:
				seekOffsetSec = float64(pb.StartMs-pb.StreamStartMs) / 1000.0
			}
			if seekOffsetSec > 0 && len(pl.Segments) > 0 {
				var accum float64
				for _, s := range pl.Segments {
					dur := s.Duration
					if dur <= 0 {
						dur = pl.TargetDuration
					}
					if dur <= 0 {
						dur = 2.0
					}
					if accum+dur > seekOffsetSec {
						nextSeq = s.Sequence
						res.LandedOffsetSec = accum
						break
					}
					accum += dur
				}
				if nextSeq < 0 {
					last := pl.Segments[len(pl.Segments)-1]
					nextSeq = last.Sequence
					res.LandedOffsetSec = accum
				}
			}
		}

		progressed := false
		deadlineHit := false
		for _, seg := range pl.Segments {
			if nextSeq >= 0 && seg.Sequence < nextSeq {
				continue
			}
			// Enforce bounded forward buffer before every segment fetch, including VOD playlists.
			for hooks.PaceRealtime && buf.shouldPauseFetch() {
				if ctx.Err() != nil {
					deadlineHit = true
					break
				}
				if time.Now().After(deadline) && (!hooks.WaitBeyondPreKill || res.BeyondPreKillBuffer) {
					deadlineHit = true
					break
				}
				wait := time.Duration((buf.aheadSec() - buf.capSec + 1.0) * float64(time.Second))
				if wait <= 0 {
					wait = 50 * time.Millisecond
				}
				if rem := time.Until(deadline); rem > 0 && wait > rem {
					wait = rem
				}
				sleepCtx(ctx, wait)
				buf.advance(time.Now())
			}
			if deadlineHit {
				break
			}
			segURL, segErr := resolveMediaURL(streamURL, seg.URI)
			if segErr != nil {
				res.FatalErr = segErr
				break
			}
			segFR, segOK := r.fetchWithRetryBounded(ctx, segURL, sc, &waits, &ttfbs, &retried, &dropped, policy, noteDisruption)
			pictureAt := time.Now()
			soundBytes := 0
			if segOK {
				if sound, ok := fetchSound(seg.Sequence); ok {
					soundBytes = len(sound.Body)
				} else {
					segFR, segOK = sound, false // The checks below treat it as they do the picture's.
				}
			}
			if segFR.Status == http.StatusConflict {
				streamMoves++
				moveCount++
				noteDisruption("segment-stream-moved")
				if moveCount >= policy.MaxAttempts {
					res.FatalErr = fmt.Errorf("exceeded stream-moved retry bound on segment %d", seg.Sequence)
					break
				}
				if newMV, newStream, mvErr := loadMain(); mvErr == nil {
					mv = newMV
					res.Multivariant = &mv
					streamURL = newStream
					res.StreamURL = streamURL
				}
				seenInit = ""
				progressed = true
				break
			}
			if !segOK {
				if segFR.Err != nil {
					res.FatalErr = segFR.Err
				} else {
					res.FatalErr = fmt.Errorf("segment %d returned HTTP %d", seg.Sequence, segFR.Status)
				}
				break
			}
			if segCount == 0 {
				res.FirstSeq = seg.Sequence
				if !firstByteRecorded {
					res.Startup.FirstByteMs = pictureAt.Sub(playTime).Milliseconds() - (segFR.Latency - segFR.TTFB).Milliseconds()
					if res.Startup.FirstByteMs < res.Startup.PlaylistMs {
						res.Startup.FirstByteMs = res.Startup.PlaylistMs
					}
					firstByteRecorded = true
				}
				res.Startup.FirstSegmentMs = time.Since(playTime).Milliseconds()
			}
			res.LastSeq = seg.Sequence
			totalBytes += int64(len(segFR.Body) + soundBytes)
			// Append whole fMP4 media segment only; never slice mid-box.
			if len(res.CapturedMedia)+len(segFR.Body) <= maxCap {
				res.CapturedMedia = append(res.CapturedMedia, segFR.Body...)
			}
			segDur := seg.Duration
			if segDur <= 0 {
				segDur = pl.TargetDuration
			}
			if segDur <= 0 {
				segDur = 2.0
			}
			buf.addMedia(segDur, time.Now())
			segCount++
			nextSeq = seg.Sequence + 1
			progressed = true

			if firstSegHookFired && hooks.DisruptionTime != nil {
				kt := hooks.DisruptionTime()
				if !kt.IsZero() && res.DisruptionObserved && !postKillRecovered {
					res.PostKillRecoveryMs = time.Since(kt).Milliseconds()
					postKillRecovered = true
				}
				if seg.Sequence > res.PreKillLastSeq+1 && buf.downloadedSec > preKillDownloadedSec+res.PreKillBufferAheadSec {
					res.BeyondPreKillBuffer = true
				}
			}

			if !firstSegHookFired && hooks.OnAfterFirstSegment != nil {
				firstSegHookFired = true
				res.PreKillLastSeq = seg.Sequence
				res.PreKillBufferAheadSec = buf.aheadSec()
				preKillDownloadedSec = buf.downloadedSec
				hooks.OnAfterFirstSegment(seg.Sequence, buf.aheadSec())
				// Start post-kill observation window from when the kill was issued.
				deadline = time.Now().Add(duration)
			}
			if hooks.StopAfterFirstSegment {
				break
			}
			if !hooks.SkipReport && time.Now().After(nextReport) {
				posMs := pb.StreamStartMs + int64(buf.consumedSec*1000)
				payload := map[string]any{"positionMs": posMs, "paused": false}
				if res.ActiveAudioID != "" {
					payload["hlsRenditionId"] = res.ActiveAudioID
				}
				if repGot, repErr := api.Send(ctx, http.MethodPost, "/api/"+apiVersion(api)+"/playbacks/"+pb.ID+"/reports", token, payload); repErr == nil && repGot.Status == http.StatusNoContent {
					reportsSent++
				} else {
					reportFails++
				}
				nextReport = time.Now().Add(reportInterval(pb.ReportEveryMs))
			}
			if time.Now().After(deadline) {
				if !hooks.WaitBeyondPreKill || res.BeyondPreKillBuffer {
					break
				}
			}
		}

		if res.FatalErr != nil || hooks.StopAfterFirstSegment || deadlineHit {
			break
		}
		if time.Now().After(deadline) && (!hooks.WaitBeyondPreKill || res.BeyondPreKillBuffer) {
			break
		}
		if pl.EndList && !progressed {
			break
		}
		if !progressed {
			idleRetries++
			if idleRetries >= policy.MaxAttempts || time.Now().After(idleDeadline) {
				res.FatalErr = fmt.Errorf("playlist produced no new segments after %d polls", idleRetries)
				break
			}
			sleepCtx(ctx, 250*time.Millisecond)
		} else {
			idleRetries = 0
			idleDeadline = time.Now().Add(policy.Budget)
		}
	}

	now := time.Now()
	buf.finish(now)
	elapsed := now.Sub(startConsume)
	minAhead := 0.0
	if buf.hasMinAhead {
		minAhead = buf.minAheadSec
	}
	ratio := 0.0
	kbps := 0.0
	if elapsed > 0 {
		ratio = buf.downloadedSec / elapsed.Seconds()
		kbps = (float64(totalBytes) * 8.0 / 1000.0) / elapsed.Seconds()
	}
	res.Sustained = sustainedMetrics{
		ElapsedMs:          elapsed.Milliseconds(),
		FilmDurationMs:     int64(buf.downloadedSec * 1000),
		DownloadedMs:       int64(buf.downloadedSec * 1000),
		ConsumedMs:         int64(buf.consumedSec * 1000),
		BufferCapSec:       buf.capSec,
		BitrateEstimated:   true,
		DeliveryRatio:      ratio,
		EffectiveKbps:      kbps,
		BytesFetched:       totalBytes,
		SegmentCount:       segCount,
		PlaylistFetches:    playlistFetches,
		InitBytes:          initBytes,
		StreamMoves:        streamMoves,
		ReportsSent:        reportsSent,
		ReportFailures:     reportFails,
		MinBufferAheadSec:  minAhead,
		LastBufferAheadSec: buf.aheadSec(),
	}
	res.RawWaits = waits
	res.RawTTFBs = ttfbs
	res.Waits = computeWaitPercentiles(waits)
	res.TTFBWaits = computeWaitPercentiles(ttfbs)
	res.Stalls = buf.stallMetrics()
	res.Statuses = sc.snapshot()
	res.DroppedSegs = dropped
	res.RetriedReqs = retried
	return res
}

func (r *benchmarkRunner) fetchWithRetryBounded(ctx context.Context, targetURL string, sc *statusCounter, waits, ttfbs *[]time.Duration, retried, dropped *int, policy retryPolicy, onDisrupt func(string)) (fetchResult, bool) {
	deadline := time.Now().Add(policy.Budget)
	for attempt := 0; attempt < policy.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return fetchResult{Err: ctx.Err()}, false
		}
		fr := r.fetchURLFull(ctx, targetURL, nil, sc)
		*waits = append(*waits, fr.Latency)
		*ttfbs = append(*ttfbs, fr.TTFB)
		if fr.Status == http.StatusConflict {
			return fr, false
		}
		if fr.Err != nil {
			*dropped++
			if onDisrupt != nil {
				onDisrupt("segment-fetch-error")
			}
			if attempt == policy.MaxAttempts-1 || time.Now().After(deadline) {
				return fr, false
			}
			*retried++
			sleepCtx(ctx, 300*time.Millisecond)
			continue
		}
		if fr.Status == http.StatusServiceUnavailable || fr.Status == http.StatusTooManyRequests {
			if onDisrupt != nil {
				onDisrupt(fmt.Sprintf("segment-http-%d", fr.Status))
			}
			if attempt == policy.MaxAttempts-1 || time.Now().After(deadline) {
				return fr, false
			}
			*retried++
			sleepCtx(ctx, parseRetryAfterSeconds(fr.RetryAfter))
			continue
		}
		if fr.Status != http.StatusOK {
			*dropped++
			if onDisrupt != nil {
				onDisrupt(fmt.Sprintf("segment-http-%d", fr.Status))
			}
			return fr, false
		}
		return fr, true
	}
	return fetchResult{Err: fmt.Errorf("fetch exhausted retries")}, false
}

func reportInterval(reportEveryMs int64) time.Duration {
	if reportEveryMs <= 0 {
		return 5 * time.Second
	}
	d := time.Duration(reportEveryMs) * time.Millisecond
	if d > 10*time.Second {
		return 10 * time.Second
	}
	if d < 500*time.Millisecond {
		return 500 * time.Millisecond
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// pollSubtitle fetches a WebVTT or bitmap-cues subtitle link until ready (200),
// bounded by both maxRetries and budget, validating payload bytes and bitmap packs.
func (r *benchmarkRunner) pollSubtitle(ctx context.Context, trackID, delivery, link string, budget time.Duration, sc *statusCounter) (subtitleMetrics, error) {
	sm := subtitleMetrics{
		TrackID:  trackID,
		Delivery: delivery,
	}
	policy := r.retryPolicy()
	if budget > 0 {
		policy.Budget = budget
	}
	subURL, err := resolveMediaURL(r.opt.Target, link)
	if err != nil {
		sm.CacheState = "failed"
		return sm, err
	}
	started := time.Now()
	deadline := started.Add(policy.Budget)
	firstRecorded := false

	for attempt := 0; attempt < policy.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			sm.CacheState = "failed"
			return sm, ctx.Err()
		}
		fr := r.fetchURLFull(ctx, subURL, nil, sc)
		if !firstRecorded {
			sm.FirstResponseMs = fr.TTFB.Milliseconds()
			firstRecorded = true
		}
		if fr.Err != nil {
			sm.Retries++
			if attempt == policy.MaxAttempts-1 || time.Now().After(deadline) {
				sm.CacheState = "failed"
				return sm, fr.Err
			}
			sleepCtx(ctx, 500*time.Millisecond)
			continue
		}
		if fr.Status == http.StatusOK {
			if len(fr.Body) == 0 {
				sm.CacheState = "failed"
				return sm, fmt.Errorf("subtitle response body was empty")
			}
			sm.Bytes = int64(len(fr.Body))
			if delivery == "webvtt" {
				text := string(fr.Body)
				if !strings.HasPrefix(strings.TrimSpace(text), "WEBVTT") {
					sm.CacheState = "failed"
					return sm, fmt.Errorf("webvtt response missing WEBVTT header")
				}
				sm.CueCount = countVTTCues(text)
			} else if delivery == "bitmap-cues" {
				var manifest struct {
					WindowCount int   `json:"windowCount"`
					WindowMs    int64 `json:"windowMs"`
					Cues        []struct {
						StartMs int64 `json:"startMs"`
						Objects []any `json:"objects"`
					} `json:"cues"`
				}
				if err := json.Unmarshal(fr.Body, &manifest); err != nil {
					sm.CacheState = "failed"
					return sm, fmt.Errorf("invalid bitmap-cues manifest JSON: %w", err)
				}
				sm.WindowCount = manifest.WindowCount
				sm.CueCount = len(manifest.Cues)
				fetchPack := func(winIdx int, allowEmpty bool) (int64, bool, error) {
					packURL, pErr := resolveMediaURL(subURL, fmt.Sprintf("windows/%d.pack", winIdx))
					if pErr != nil {
						return 0, false, pErr
					}
					for pAttempt := 0; pAttempt < policy.MaxAttempts; pAttempt++ {
						if time.Now().After(deadline) {
							break
						}
						pFR := r.fetchURLFull(ctx, packURL, nil, sc)
						if pFR.Err == nil && pFR.Status == http.StatusOK {
							if len(pFR.Body) == 0 && !allowEmpty {
								return 0, false, fmt.Errorf("bitmap pack windows/%d.pack returned empty body for a populated window", winIdx)
							}
							return int64(len(pFR.Body)), len(pFR.Body) == 0, nil
						}
						if pFR.Err == nil && pFR.Status == http.StatusServiceUnavailable {
							if isSubtitlePreparing(pFR.Body) {
								sm.FirstPackPreparing++
							} else {
								sm.UnavailableRetries++
							}
							if pAttempt == policy.MaxAttempts-1 || time.Now().After(deadline) {
								break
							}
							sleepCtx(ctx, parseRetryAfterSeconds(pFR.RetryAfter))
							continue
						}
						if pFR.Err != nil {
							return 0, false, pFR.Err
						}
						return 0, false, fmt.Errorf("bitmap pack windows/%d.pack returned HTTP %d", winIdx, pFR.Status)
					}
					return 0, false, fmt.Errorf("bitmap pack windows/%d.pack was not delivered successfully", winIdx)
				}
				if manifest.WindowCount > 0 {
					// Find first window containing a cue with objects (if windowMs is present).
					firstPopulated := -1
					win0HasObjects := false
					for _, cue := range manifest.Cues {
						if len(cue.Objects) == 0 {
							continue
						}
						winIdx := 0
						if manifest.WindowMs > 0 && cue.StartMs > 0 {
							winIdx = int(cue.StartMs / manifest.WindowMs)
						}
						if winIdx == 0 {
							win0HasObjects = true
						}
						if firstPopulated < 0 && winIdx < manifest.WindowCount {
							firstPopulated = winIdx
						}
					}
					// An empty pack is valid per contract when a window has no cue objects.
					pBytes, pEmpty, pErr := fetchPack(0, !win0HasObjects)
					if pErr != nil {
						sm.CacheState = "failed"
						return sm, pErr
					}
					sm.FirstPackFetched = true
					sm.FirstPackBytes = pBytes
					sm.FirstPackEmptyOK = pEmpty
					if firstPopulated > 0 {
						popBytes, _, popErr := fetchPack(firstPopulated, false)
						if popErr != nil {
							sm.CacheState = "failed"
							return sm, popErr
						}
						sm.PopulatedWindow = firstPopulated
						sm.PopulatedPackBytes = popBytes
					} else if win0HasObjects {
						sm.PopulatedWindow = 0
						sm.PopulatedPackBytes = pBytes
					}
				}
			}
			sm.TimeToReadyMs = time.Since(started).Milliseconds()
			if sm.SubtitlePreparing > 0 || sm.FirstPackPreparing > 0 || sm.UnavailableRetries > 0 {
				sm.CacheState = "cold"
			} else {
				sm.CacheState = "served-immediately"
			}
			return sm, nil
		}
		if fr.Status == http.StatusServiceUnavailable {
			sm.Retries++
			if isSubtitlePreparing(fr.Body) {
				sm.SubtitlePreparing++
			} else {
				sm.UnavailableRetries++
			}
			if attempt == policy.MaxAttempts-1 || time.Now().After(deadline) {
				sm.CacheState = "failed"
				return sm, fmt.Errorf("subtitle polling exhausted after %d attempts (%d retries)", attempt+1, sm.Retries)
			}
			sleepCtx(ctx, parseRetryAfterSeconds(fr.RetryAfter))
			continue
		}
		sm.CacheState = "failed"
		return sm, fmt.Errorf("subtitle request returned HTTP %d", fr.Status)
	}
	sm.CacheState = "failed"
	return sm, fmt.Errorf("subtitle polling exhausted %d max attempts", policy.MaxAttempts)
}

func isSubtitlePreparing(body []byte) bool {
	var ref struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(body, &ref) == nil && ref.Reason == "subtitle-preparing"
}

func countVTTCues(text string) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "-->") {
			count++
		}
	}
	return count
}
