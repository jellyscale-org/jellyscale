// Pure-Go HTTP v1 playback consumer for `tools/pilot benchmark`:
// parses HLS multivariant and media playlists, paces real-time segment or
// direct-file range fetches, tracks wait percentiles, stalls, HTTP status
// codes, retries, heartbeats, and subtitle polling (`503 subtitle-preparing`).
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
	VideoURI string
	Audio    []hlsAudioRendition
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

// computeWaitPercentiles calculates p50, p95, p99, and max over measured waits.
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

// stallTracker records real-time playback stalls when media delivery falls behind
// the real-time playback clock (bufferAhead <= 0).
type stallTracker struct {
	count   int
	totalMs int64
	maxMs   int64
}

func (st *stallTracker) record(bufferAhead time.Duration) {
	if bufferAhead >= 0 {
		return
	}
	deficitMs := (-bufferAhead).Milliseconds()
	if deficitMs <= 0 {
		return
	}
	st.count++
	st.totalMs += deficitMs
	if deficitMs > st.maxMs {
		st.maxMs = deficitMs
	}
}

func (st *stallTracker) metrics() stallMetrics {
	return stallMetrics{Count: st.count, TotalMs: st.totalMs, MaxMs: st.maxMs}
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

func (r *benchmarkRunner) fetchURL(ctx context.Context, targetURL string, headers map[string]string, sc *statusCounter) (body []byte, status int, retryAfter string, latency time.Duration, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, r.opt.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, 0, "", 0, plainRequestError(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	started := time.Now()
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, 0, "", time.Since(started), plainRequestError(err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	latency = time.Since(started)
	sc.add(resp.StatusCode)
	if readErr != nil {
		return nil, resp.StatusCode, resp.Header.Get("Retry-After"), latency, plainRequestError(readErr)
	}
	return data, resp.StatusCode, resp.Header.Get("Retry-After"), latency, nil
}

// consumeResult holds everything collected from sustaining one playback stream.
type consumeResult struct {
	Startup       startupMetrics
	Sustained     sustainedMetrics
	Waits         waitPercentiles
	Stalls        stallMetrics
	Statuses      map[string]int
	CapturedMedia []byte
	CaptureSuffix string
	DroppedSegs   int
	RetriedReqs   int
	FatalErr      error
	Multivariant  *hlsMultivariant
	PlaylistURL   string
	ActiveAudioID string
}

type consumeHooks struct {
	// OnAfterFirstSegment runs once immediately after the first media segment
	// succeeds (used by worker-loss to trigger the kill mid-stream).
	OnAfterFirstSegment func()
	// MaxDuration overrides opt.SustainDuration when > 0.
	MaxDuration time.Duration
	// MaxCaptureBytes caps captured fMP4/file bytes kept for ffprobe/quality.
	MaxCaptureBytes int
	// SkipReport disables background playback heartbeats.
	SkipReport bool
	// PaceRealtime waits to match real-time playback rate if ahead of clock.
	PaceRealtime bool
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
	var stalls stallTracker
	const chunkSize int64 = 1 << 20 // 1 MiB byte-range chunks
	var offset int64
	var totalBytes int64
	chunks := 0
	reportsSent, reportFails := 0, 0
	startConsume := time.Now()
	deadline := startConsume.Add(duration)
	nextReport := startConsume.Add(reportInterval(pb.ReportEveryMs))
	// Assume ~8 Mbps nominal rate for pacing direct byte-range reads.
	const assumedBytesPerSec float64 = 1 << 20

	for {
		if ctx.Err() != nil {
			break
		}
		rng := fmt.Sprintf("bytes=%d-%d", offset, offset+chunkSize-1)
		body, status, _, wait, fetchErr := r.fetchURL(ctx, mediaURL, map[string]string{"Range": rng}, sc)
		waits = append(waits, wait)
		if fetchErr != nil {
			res.DroppedSegs++
			res.FatalErr = fetchErr
			break
		}
		if status == http.StatusRequestedRangeNotSatisfiable {
			break
		}
		if status != http.StatusOK && status != http.StatusPartialContent {
			res.DroppedSegs++
			res.FatalErr = fmt.Errorf("direct file fetch returned HTTP %d", status)
			break
		}
		if chunks == 0 {
			res.Startup.FirstByteMs = time.Since(playTime).Milliseconds()
			res.Startup.FirstSegmentMs = res.Startup.FirstByteMs
			if hooks.OnAfterFirstSegment != nil {
				hooks.OnAfterFirstSegment()
			}
		}
		if len(res.CapturedMedia) < maxCap {
			need := maxCap - len(res.CapturedMedia)
			if need > len(body) {
				need = len(body)
			}
			res.CapturedMedia = append(res.CapturedMedia, body[:need]...)
		}
		totalBytes += int64(len(body))
		offset += int64(len(body))
		chunks++

		elapsed := time.Since(startConsume)
		estFilmSec := float64(totalBytes) / assumedBytesPerSec
		ahead := time.Duration((estFilmSec - elapsed.Seconds()) * float64(time.Second))
		stalls.record(ahead)

		if !hooks.SkipReport && time.Now().After(nextReport) {
			posMs := pb.StartMs + int64(estFilmSec*1000)
			if _, st, repErr := api.Report(ctx, token, pb.ID, posMs, false); repErr == nil && st == http.StatusNoContent {
				reportsSent++
			} else {
				reportFails++
			}
			nextReport = time.Now().Add(reportInterval(pb.ReportEveryMs))
		}
		if len(body) < int(chunkSize) || time.Now().After(deadline) {
			break
		}
		if hooks.PaceRealtime && ahead > 200*time.Millisecond {
			sleepCtx(ctx, min(ahead, 250*time.Millisecond))
		}
	}

	elapsed := time.Since(startConsume)
	filmMs := int64((float64(totalBytes) / assumedBytesPerSec) * 1000)
	ratio := 0.0
	kbps := 0.0
	if elapsed > 0 {
		ratio = (float64(filmMs) / 1000.0) / elapsed.Seconds()
		kbps = (float64(totalBytes) * 8.0 / 1000.0) / elapsed.Seconds()
	}
	res.Sustained = sustainedMetrics{
		ElapsedMs:      elapsed.Milliseconds(),
		FilmDurationMs: filmMs,
		DeliveryRatio:  ratio,
		EffectiveKbps:  kbps,
		BytesFetched:   totalBytes,
		SegmentCount:   chunks,
		ReportsSent:    reportsSent,
		ReportFailures: reportFails,
	}
	res.Waits = computeWaitPercentiles(waits)
	res.Stalls = stalls.metrics()
	res.Statuses = sc.snapshot()
	return res
}

func (r *benchmarkRunner) consumeHLS(ctx context.Context, api *client, token string, pb playResponse, playTime time.Time, playRespMs int64, hooks consumeHooks) consumeResult {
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
	var stalls stallTracker
	playlistFetches := 0
	retried := 0
	dropped := 0
	streamMoves := 0

	loadMain := func() (hlsMultivariant, string, error) {
		for attempt := 0; attempt < 5; attempt++ {
			body, status, retryHdr, wait, fetchErr := r.fetchURL(ctx, mainURL, nil, sc)
			waits = append(waits, wait)
			playlistFetches++
			if fetchErr != nil {
				if attempt == 4 {
					return hlsMultivariant{}, "", fetchErr
				}
				retried++
				sleepCtx(ctx, 300*time.Millisecond)
				continue
			}
			if status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests {
				retried++
				sleepCtx(ctx, parseRetryAfterSeconds(retryHdr))
				continue
			}
			if status != http.StatusOK {
				return hlsMultivariant{}, "", fmt.Errorf("main playlist returned HTTP %d", status)
			}
			mv := parseHLSMultivariant(string(body))
			if mv.VideoURI == "" {
				// Direct media playlist (no multivariant wrapper).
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
		res.Waits = computeWaitPercentiles(waits)
		res.Statuses = sc.snapshot()
		return res
	}
	res.Multivariant = &mv
	for _, a := range mv.Audio {
		if a.Default && a.StableRenditionID != "" {
			res.ActiveAudioID = a.StableRenditionID
			break
		}
	}
	res.Startup.PlaylistMs = time.Since(playTime).Milliseconds()

	var totalBytes, initBytes int64
	var filmSec float64
	segCount := 0
	seenInit := ""
	nextSeq := -1
	minAhead := 1e9
	lastAhead := 0.0
	reportsSent, reportFails := 0, 0
	startConsume := time.Now()
	deadline := startConsume.Add(duration)
	nextReport := startConsume.Add(reportInterval(pb.ReportEveryMs))
	firstSegHookFired := false

	for {
		if ctx.Err() != nil {
			break
		}
		body, status, retryHdr, wait, fetchErr := r.fetchURL(ctx, streamURL, nil, sc)
		waits = append(waits, wait)
		playlistFetches++
		if fetchErr != nil {
			dropped++
			if time.Now().After(deadline) {
				break
			}
			retried++
			sleepCtx(ctx, 300*time.Millisecond)
			continue
		}
		if status == http.StatusConflict {
			streamMoves++
			retried++
			newMV, newStream, mvErr := loadMain()
			if mvErr != nil {
				res.FatalErr = mvErr
				break
			}
			mv = newMV
			res.Multivariant = &mv
			streamURL = newStream
			seenInit = ""
			continue
		}
		if status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests {
			retried++
			sleepCtx(ctx, parseRetryAfterSeconds(retryHdr))
			continue
		}
		if status != http.StatusOK {
			res.FatalErr = fmt.Errorf("media playlist returned HTTP %d", status)
			break
		}
		pl := parseHLSMediaPlaylist(string(body))
		if pl.MapURI != "" && pl.MapURI != seenInit {
			initURL, initErr := resolveMediaURL(streamURL, pl.MapURI)
			if initErr != nil {
				res.FatalErr = initErr
				break
			}
			initBody, initStatus, initRetry, initWait, initFetchErr := r.fetchURL(ctx, initURL, nil, sc)
			waits = append(waits, initWait)
			if initFetchErr == nil && initStatus == http.StatusServiceUnavailable {
				retried++
				sleepCtx(ctx, parseRetryAfterSeconds(initRetry))
				continue
			}
			if initFetchErr == nil && initStatus == http.StatusConflict {
				streamMoves++
				retried++
				if newMV, newStream, mvErr := loadMain(); mvErr == nil {
					mv = newMV
					res.Multivariant = &mv
					streamURL = newStream
				}
				seenInit = ""
				continue
			}
			if initFetchErr != nil || initStatus != http.StatusOK {
				dropped++
				if initFetchErr != nil {
					res.FatalErr = initFetchErr
				} else {
					res.FatalErr = fmt.Errorf("init segment returned HTTP %d", initStatus)
				}
				break
			}
			seenInit = pl.MapURI
			initBytes += int64(len(initBody))
			totalBytes += int64(len(initBody))
			if len(res.CapturedMedia) < maxCap {
				need := maxCap - len(res.CapturedMedia)
				if need > len(initBody) {
					need = len(initBody)
				}
				res.CapturedMedia = append(res.CapturedMedia, initBody[:need]...)
			}
		}

		progressed := false
		for _, seg := range pl.Segments {
			if nextSeq >= 0 && seg.Sequence < nextSeq {
				continue
			}
			segURL, segErr := resolveMediaURL(streamURL, seg.URI)
			if segErr != nil {
				res.FatalErr = segErr
				break
			}
			segBody, segStatus, segRetry, segFetchErr := r.fetchSegmentWithRetry(ctx, segURL, sc, &waits, &retried, &dropped)
			if segStatus == http.StatusConflict {
				streamMoves++
				if newMV, newStream, mvErr := loadMain(); mvErr == nil {
					mv = newMV
					res.Multivariant = &mv
					streamURL = newStream
				}
				seenInit = ""
				progressed = true
				break
			}
			if segFetchErr != nil {
				if time.Now().After(deadline) {
					break
				}
				res.FatalErr = segFetchErr
				break
			}
			if segStatus == http.StatusServiceUnavailable || segStatus == http.StatusTooManyRequests {
				sleepCtx(ctx, parseRetryAfterSeconds(segRetry))
				continue
			}
			if segStatus != http.StatusOK {
				dropped++
				res.FatalErr = fmt.Errorf("segment %d returned HTTP %d", seg.Sequence, segStatus)
				break
			}
			if segCount == 0 {
				res.Startup.FirstSegmentMs = time.Since(playTime).Milliseconds()
				res.Startup.FirstByteMs = res.Startup.FirstSegmentMs
			}
			totalBytes += int64(len(segBody))
			if len(res.CapturedMedia) < maxCap {
				need := maxCap - len(res.CapturedMedia)
				if need > len(segBody) {
					need = len(segBody)
				}
				res.CapturedMedia = append(res.CapturedMedia, segBody[:need]...)
			}
			segDur := seg.Duration
			if segDur <= 0 {
				segDur = pl.TargetDuration
			}
			if segDur <= 0 {
				segDur = 2.0
			}
			filmSec += segDur
			segCount++
			nextSeq = seg.Sequence + 1
			progressed = true

			elapsed := time.Since(startConsume)
			ahead := filmSec - elapsed.Seconds()
			if ahead < minAhead {
				minAhead = ahead
			}
			lastAhead = ahead
			stalls.record(time.Duration(ahead * float64(time.Second)))

			if !firstSegHookFired && hooks.OnAfterFirstSegment != nil {
				firstSegHookFired = true
				hooks.OnAfterFirstSegment()
			}
			if !hooks.SkipReport && time.Now().After(nextReport) {
				posMs := pb.StreamStartMs + int64(filmSec*1000)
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
				break
			}
			if hooks.PaceRealtime && ahead > 2.0 {
				sleepCtx(ctx, min(time.Duration((ahead-2.0)*float64(time.Second)), 500*time.Millisecond))
			}
		}

		if res.FatalErr != nil || time.Now().After(deadline) {
			break
		}
		if pl.EndList && !progressed {
			break
		}
		if !progressed {
			sleepCtx(ctx, 250*time.Millisecond)
		}
	}

	elapsed := time.Since(startConsume)
	if minAhead == 1e9 {
		minAhead = 0
	}
	ratio := 0.0
	kbps := 0.0
	if elapsed > 0 {
		ratio = filmSec / elapsed.Seconds()
		kbps = (float64(totalBytes) * 8.0 / 1000.0) / elapsed.Seconds()
	}
	res.Sustained = sustainedMetrics{
		ElapsedMs:          elapsed.Milliseconds(),
		FilmDurationMs:     int64(filmSec * 1000),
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
		LastBufferAheadSec: lastAhead,
	}
	res.Waits = computeWaitPercentiles(waits)
	res.Stalls = stalls.metrics()
	res.Statuses = sc.snapshot()
	res.DroppedSegs = dropped
	res.RetriedReqs = retried
	return res
}

func (r *benchmarkRunner) fetchSegmentWithRetry(ctx context.Context, segURL string, sc *statusCounter, waits *[]time.Duration, retried, dropped *int) (body []byte, status int, retryHdr string, err error) {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		b, st, rh, w, fetchErr := r.fetchURL(ctx, segURL, nil, sc)
		*waits = append(*waits, w)
		if fetchErr != nil {
			*dropped++
			if attempt == maxAttempts-1 {
				return nil, 0, "", fetchErr
			}
			*retried++
			sleepCtx(ctx, 300*time.Millisecond)
			continue
		}
		if st == http.StatusServiceUnavailable || st == http.StatusTooManyRequests {
			*retried++
			if attempt == maxAttempts-1 {
				return nil, st, rh, nil
			}
			sleepCtx(ctx, parseRetryAfterSeconds(rh))
			continue
		}
		return b, st, rh, nil
	}
	return nil, 0, "", fmt.Errorf("segment fetch exhausted retries")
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
// handling 503 subtitle-preparing (with Retry-After) and 503 unavailable backoff.
func (r *benchmarkRunner) pollSubtitle(ctx context.Context, trackID, delivery, link string, budget time.Duration, sc *statusCounter) (subtitleMetrics, error) {
	sm := subtitleMetrics{
		TrackID:  trackID,
		Delivery: delivery,
	}
	subURL, err := resolveMediaURL(r.opt.Target, link)
	if err != nil {
		sm.CacheState = "failed"
		return sm, err
	}
	started := time.Now()
	deadline := started.Add(budget)
	firstRecorded := false

	for {
		body, status, retryHdr, _, fetchErr := r.fetchURL(ctx, subURL, nil, sc)
		if !firstRecorded {
			sm.FirstResponseMs = time.Since(started).Milliseconds()
			firstRecorded = true
		}
		if fetchErr != nil {
			sm.Retries++
			if time.Now().After(deadline) {
				sm.CacheState = "failed"
				return sm, fetchErr
			}
			sleepCtx(ctx, 500*time.Millisecond)
			continue
		}
		if status == http.StatusOK {
			sm.TimeToReadyMs = time.Since(started).Milliseconds()
			sm.Bytes = int64(len(body))
			if sm.SubtitlePreparing > 0 || sm.UnavailableRetries > 0 {
				sm.CacheState = "cold"
			} else {
				sm.CacheState = "warm-cache"
			}
			if delivery == "webvtt" {
				sm.CueCount = countVTTCues(string(body))
			} else if delivery == "bitmap-cues" {
				var manifest struct {
					WindowCount int `json:"windowCount"`
					Cues        []struct {
						StartMs int64 `json:"startMs"`
					} `json:"cues"`
				}
				if json.Unmarshal(body, &manifest) == nil {
					sm.WindowCount = manifest.WindowCount
					sm.CueCount = len(manifest.Cues)
				}
				if manifest.WindowCount > 0 {
					packURL, pErr := resolveMediaURL(subURL, "windows/0.pack")
					if pErr == nil {
						packBody, pStatus, pRetry, _, pFetchErr := r.fetchURL(ctx, packURL, nil, sc)
						for pFetchErr == nil && pStatus == http.StatusServiceUnavailable && time.Now().Before(deadline) {
							if isSubtitlePreparing(packBody) {
								sm.FirstPackPreparing++
							}
							sleepCtx(ctx, parseRetryAfterSeconds(pRetry))
							packBody, pStatus, pRetry, _, pFetchErr = r.fetchURL(ctx, packURL, nil, sc)
						}
						if pFetchErr == nil && pStatus == http.StatusOK {
							sm.FirstPackFetched = true
							sm.FirstPackBytes = int64(len(packBody))
						}
					}
				}
			}
			return sm, nil
		}
		if status == http.StatusServiceUnavailable {
			sm.Retries++
			if isSubtitlePreparing(body) {
				sm.SubtitlePreparing++
			} else {
				sm.UnavailableRetries++
			}
			if time.Now().After(deadline) {
				sm.CacheState = "failed"
				return sm, fmt.Errorf("subtitle polling timed out after %v (%d retries)", budget, sm.Retries)
			}
			sleepCtx(ctx, parseRetryAfterSeconds(retryHdr))
			continue
		}
		sm.CacheState = "failed"
		return sm, fmt.Errorf("subtitle request returned HTTP %d", status)
	}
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
