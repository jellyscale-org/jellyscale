// All ten benchmark scenarios for `tools/pilot benchmark`:
// direct-play, remux, audio-convert, cpu-transcode, gpu-transcode, concurrent,
// seek, worker-loss, cold-subtitle, and prepared.
// Core invariant: no scenario may report pass unless it has verified that the
// intended server behavior actually occurred without cross-contamination.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type benchmarkRunner struct {
	opt        benchmarkOptions
	api        *client
	tokens     []string
	library    []discoveredTitle
	hasVMAF    bool
	httpClient *http.Client
	cpuRef     *benchmarkScenarioResult
}

func (r *benchmarkRunner) tokenFor(index int) string {
	return r.tokens[index%len(r.tokens)]
}

func (r *benchmarkRunner) runScenario(ctx context.Context, name string) benchmarkScenarioResult {
	switch name {
	case "direct-play":
		return r.runDirectPlay(ctx)
	case "remux":
		return r.runRemux(ctx)
	case "audio-convert":
		return r.runAudioConvert(ctx)
	case "cpu-transcode":
		res := r.runCPUTranscode(ctx)
		if res.Status == benchPass || res.Status == benchFail {
			copied := res
			r.cpuRef = &copied
		}
		return res
	case "gpu-transcode":
		return r.runGPUTranscode(ctx)
	case "concurrent":
		return r.runConcurrent(ctx)
	case "seek":
		return r.runSeek(ctx)
	case "worker-loss":
		return r.runWorkerLoss(ctx)
	case "cold-subtitle":
		return r.runColdSubtitle(ctx)
	case "prepared":
		return r.runPrepared(ctx)
	default:
		return newScenarioResult(name, benchSkipped, fmt.Sprintf("unknown scenario %q", name))
	}
}

func newScenarioResult(name, status, reason string) benchmarkScenarioResult {
	return benchmarkScenarioResult{
		Name:      name,
		Status:    status,
		Reason:    reason,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func (r *benchmarkRunner) selectTitle(explicit string, match func(discoveredTitle, richVersion) bool) (discoveredTitle, richVersion, bool, string) {
	if sel := parseTitleSelector(explicit); sel.Title != "" {
		for _, dt := range r.library {
			if dt.Name != sel.Title && dt.ID != sel.Title {
				continue
			}
			for _, v := range dt.Versions {
				if sel.VersionID == "" || v.ID == sel.VersionID {
					return dt, v, true, ""
				}
			}
			return discoveredTitle{}, richVersion{}, false, "configured title found, but requested version is not ready"
		}
		return discoveredTitle{}, richVersion{}, false, "configured title selector did not match any ready title in deployment library"
	}
	for _, dt := range r.library {
		for _, v := range dt.Versions {
			if match == nil || match(dt, v) {
				return dt, v, true, ""
			}
		}
	}
	return discoveredTitle{}, richVersion{}, false, "no matching ready title discovered in deployment library"
}

func (r *benchmarkRunner) captureResources(ctx context.Context) *resourceSnapshot {
	return captureResourceSnapshot(ctx, r.httpClient, r.opt.MetricsURLs, r.opt.ResourceCommand)
}

func (r *benchmarkRunner) finishAssertions(res *benchmarkScenarioResult) {
	failed := 0
	for _, a := range res.Assertions {
		if !a.Passed {
			failed++
		}
	}
	if failed > 0 {
		res.Status = benchFail
		if res.Reason == "" {
			res.Reason = fmt.Sprintf("%d assertion(s) failed", failed)
		}
	} else {
		res.Status = benchPass
	}
}

func (r *benchmarkRunner) endPlayback(ctx context.Context, token, playbackID string) {
	if playbackID == "" {
		return
	}
	_, _ = r.api.End(ctx, token, playbackID)
}

func (r *benchmarkRunner) checkSustainedThresholds(res *benchmarkScenarioResult, consumed consumeResult) {
	minSegs := r.opt.MinSegments
	if minSegs < 2 {
		minSegs = 2
	}
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "sustained-min-segments",
		Passed: consumed.Sustained.SegmentCount >= minSegs,
		Detail: fmt.Sprintf("segments=%d (want >= %d)", consumed.Sustained.SegmentCount, minSegs),
	})
	if r.opt.MinSustainDuration > 0 {
		minMs := r.opt.MinSustainDuration.Milliseconds()
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "sustained-min-duration",
			Passed: consumed.Sustained.ElapsedMs >= minMs,
			Detail: fmt.Sprintf("elapsedMs=%d (want >= %d)", consumed.Sustained.ElapsedMs, minMs),
		})
	}
	if r.opt.MinDeliveryRatio > 0 && consumed.Sustained.BitrateEstimated {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "sustained-delivery-ratio",
			Passed: consumed.Sustained.DeliveryRatio >= r.opt.MinDeliveryRatio,
			Detail: fmt.Sprintf("deliveryRatio=%.2fx (want >= %.2fx)", consumed.Sustained.DeliveryRatio, r.opt.MinDeliveryRatio),
		})
	}
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "stall-count-budget",
		Passed: consumed.Stalls.Count <= r.opt.MaxStalls,
		Detail: fmt.Sprintf("stalls=%d totalMs=%d maxMs=%d (want <= %d)", consumed.Stalls.Count, consumed.Stalls.TotalMs, consumed.Stalls.MaxMs, r.opt.MaxStalls),
	})
	if r.opt.MaxStallMs > 0 {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "stall-duration-budget",
			Passed: consumed.Stalls.TotalMs <= r.opt.MaxStallMs,
			Detail: fmt.Sprintf("totalStallMs=%d (want <= %d)", consumed.Stalls.TotalMs, r.opt.MaxStallMs),
		})
	}
	if r.opt.MaxStartupMs > 0 {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "startup-latency-budget",
			Passed: consumed.Startup.FirstSegmentMs <= r.opt.MaxStartupMs,
			Detail: fmt.Sprintf("firstSegmentMs=%d firstByteMs=%d (want <= %d)", consumed.Startup.FirstSegmentMs, consumed.Startup.FirstByteMs, r.opt.MaxStartupMs),
		})
	}
}

func (r *benchmarkRunner) checkMetricsClean(res *benchmarkScenarioResult, requireIdle bool) {
	if res.Resources == nil {
		return
	}
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "metrics-scrape-clean",
		Passed: len(res.Resources.ScrapeErrors) == 0,
		Detail: fmt.Sprintf("scrapeErrors=%d", len(res.Resources.ScrapeErrors)),
	})
	if requireIdle {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "no-unrelated-jobs-before",
			Passed: res.Resources.ActiveReencodeBefore == 0,
			Detail: fmt.Sprintf("activeReencodeJobsBefore=%d (want 0)", res.Resources.ActiveReencodeBefore),
		})
	}
}

// videoCapForSource creates a video capability entry that accepts the version's own picture.
func videoCapForSource(v richVersion) map[string]any {
	codec := "h264"
	width, height := 3840, 2160
	maxLevel := 153
	ranges := []string{"sdr"}
	profiles := []string{"constrained-baseline", "baseline", "main", "high", "high-10"}
	if v.Picture != nil {
		if v.Picture.Codec != "" {
			codec = strings.ToLower(v.Picture.Codec)
		}
		if v.Picture.Width > width {
			width = v.Picture.Width
		}
		if v.Picture.Height > height {
			height = v.Picture.Height
		}
		switch codec {
		case "hevc":
			profiles = []string{"main", "main-10"}
			maxLevel = 186
		case "av1":
			profiles = []string{"main"}
			maxLevel = 15
		case "vp9":
			profiles = []string{"profile-0", "profile-2"}
			maxLevel = 51
		default:
			maxLevel = 52
		}
		switch strings.ToLower(v.Picture.HDR) {
		case "hdr10", "hdr10-plus":
			ranges = []string{"sdr", "hdr10", "hdr10-plus"}
		case "hlg":
			ranges = []string{"sdr", "hlg"}
		case "dolby-vision":
			ranges = []string{"sdr", "hdr10", "hdr10-plus", "dolby-vision"}
		}
	}
	entry := map[string]any{
		"codec":        codec,
		"profiles":     profiles,
		"maxLevel":     maxLevel,
		"maxWidth":     width,
		"maxHeight":    height,
		"maxFrameRate": 60,
		"interlaced":   true,
		"ranges":       ranges,
	}
	if codec == "hevc" || (v.Picture != nil && strings.ToLower(v.Picture.HDR) == "dolby-vision") {
		entry["dolbyVisionProfiles"] = []int{5, 7, 8, 10}
	} else {
		entry["dolbyVisionProfiles"] = []int{}
	}
	return entry
}

func audioCapsForSource(v richVersion) []map[string]any {
	caps := []map[string]any{
		{"codec": "aac", "maxChannels": 8},
		{"codec": "ac3", "maxChannels": 8},
		{"codec": "eac3", "maxChannels": 8},
		{"codec": "dts", "maxChannels": 8},
		{"codec": "truehd", "maxChannels": 8},
		{"codec": "flac", "maxChannels": 8},
		{"codec": "opus", "maxChannels": 8},
	}
	if a, ok := v.defaultAudio(); ok && a.Codec != "" {
		ch := 8
		if a.Channels != nil && *a.Channels > ch {
			ch = *a.Channels
		}
		found := false
		for _, c := range caps {
			if c["codec"] == strings.ToLower(a.Codec) {
				c["maxChannels"] = ch
				found = true
				break
			}
		}
		if !found {
			caps = append(caps, map[string]any{"codec": strings.ToLower(a.Codec), "maxChannels": ch})
		}
	}
	return caps
}

func h264SDRCap(maxW, maxH int) map[string]any {
	return map[string]any{
		"codec":               "h264",
		"profiles":            []string{"constrained-baseline", "baseline", "main", "high"},
		"maxLevel":            52,
		"maxWidth":            maxW,
		"maxHeight":           maxH,
		"maxFrameRate":        60,
		"interlaced":          false,
		"ranges":              []string{"sdr"},
		"dolbyVisionProfiles": []int{},
	}
}

// forceReencodeDevice produces an HLS-only H.264 SDR statement guaranteed to
// trigger a video re-encode on v (dropping resolution when v is already H.264 SDR).
func forceReencodeDevice(v richVersion) map[string]any {
	maxW, maxH := 1920, 1080
	if v.Picture != nil && strings.EqualFold(v.Picture.Codec, "h264") &&
		(v.Picture.HDR == "" || strings.EqualFold(v.Picture.HDR, "sdr")) &&
		v.Picture.Height > 0 && v.Picture.Height <= 1080 {
		maxW, maxH = 1280, 720
		if v.Picture.Height <= 720 {
			maxW, maxH = 640, 360
		}
	}
	return map[string]any{
		"delivery": []string{"hls"},
		"video":    []map[string]any{h264SDRCap(maxW, maxH)},
		"audio":    []map[string]any{{"codec": "aac", "maxChannels": 2}},
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
	}
}

func directPlayDevice(v richVersion) map[string]any {
	video := []map[string]any{videoCapForSource(v)}
	if v.Picture == nil || !strings.EqualFold(v.Picture.Codec, "h264") {
		video = append(video, h264SDRCap(1920, 1080))
	}
	return map[string]any{
		"delivery": []string{"file", "hls"},
		"file": map[string]any{
			"containers":   []string{"mp4", "mkv", "mov", "webm", "ts"},
			"choosesAudio": true,
			"subtitlesByContainer": map[string][]string{
				"mp4": {"subrip", "ass", "mov_text", "hdmv_pgs_subtitle"},
				"mkv": {"subrip", "ass", "hdmv_pgs_subtitle", "dvd_subtitle"},
				"mov": {"subrip", "ass", "mov_text"},
			},
		},
		"subtitles": map[string]any{
			"externalText":   []string{"webvtt"},
			"externalBitmap": []string{"bitmap-cues-png"},
		},
		"video": video,
		"audio": audioCapsForSource(v),
	}
}

func remuxDevice(v richVersion) map[string]any {
	return map[string]any{
		"delivery": []string{"hls"},
		"video":    []map[string]any{videoCapForSource(v)},
		"audio":    audioCapsForSource(v),
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
	}
}

func findConvertibleAudioTrack(v richVersion) (richTrack, bool) {
	for _, tr := range v.Tracks {
		if tr.Kind != "audio" {
			continue
		}
		isStereoAAC := strings.EqualFold(tr.Codec, "aac") && (tr.Channels == nil || *tr.Channels <= 2)
		if !isStereoAAC {
			return tr, true
		}
	}
	return richTrack{}, false
}

func (r *benchmarkRunner) executeSingleScenario(ctx context.Context, name string, dt discoveredTitle, v richVersion, device map[string]any, audioTrackID string, startMs int64, qualityCheck bool, assertFn func(*benchmarkScenarioResult, playResponse, consumeResult)) benchmarkScenarioResult {
	res := newScenarioResult(name, benchFail, "")
	res.TitleLabel = dt.Label
	res.VersionID = v.ID
	started := time.Now()
	token := r.tokenFor(0)

	before := r.captureResources(ctx)
	payload := map[string]any{
		"titleId":   dt.ID,
		"versionId": v.ID,
		"startMs":   startMs,
		"device":    device,
	}
	if audioTrackID != "" {
		payload["audioTrackId"] = audioTrackID
	}
	playTime := time.Now()
	pb, playDur, status, reason, err := r.startPlayFull(ctx, token, payload)
	if err != nil {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("start playback failed: %v", err)
		return res
	}
	if status != http.StatusCreated {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("Play refused HTTP %d (%s)", status, reason)
		res.HTTPStatuses = map[string]int{fmt.Sprintf("%d", status): 1}
		return res
	}
	defer r.endPlayback(ctx, token, pb.ID)
	res.Playback = pb.summary()

	// Capture a mid-stream resource snapshot with a cancelable context.
	var during *resourceSnapshot
	var duringWG sync.WaitGroup
	duringCtx, cancelDuring := context.WithCancel(ctx)
	if len(r.opt.MetricsURLs) > 0 || strings.TrimSpace(r.opt.ResourceCommand) != "" {
		duringWG.Add(1)
		go func() {
			defer duringWG.Done()
			wait := r.opt.SustainDuration / 2
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			sleepCtx(duringCtx, wait)
			if duringCtx.Err() == nil {
				during = r.captureResources(duringCtx)
			}
		}()
	}

	consumed := r.consumePlayback(ctx, token, pb, playTime, playDur.Milliseconds(), consumeHooks{
		PaceRealtime: true,
	})
	cancelDuring()
	duringWG.Wait()
	after := r.captureResources(ctx)

	res.Startup = &consumed.Startup
	res.Sustained = &consumed.Sustained
	res.Waits = &consumed.Waits
	if consumed.TTFBWaits.Count > 0 {
		tw := consumed.TTFBWaits
		res.TTFBWaits = &tw
	}
	res.Stalls = &consumed.Stalls
	res.HTTPStatuses = consumed.Statuses
	if res.HTTPStatuses == nil {
		res.HTTPStatuses = map[string]int{}
	}
	res.HTTPStatuses[fmt.Sprintf("%d", status)]++
	res.Resources = computeResourceDelta(before, during, after)

	if consumed.FatalErr != nil {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "stream-completed",
			Passed: false,
			Detail: consumed.FatalErr.Error(),
		})
	} else {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "stream-completed",
			Passed: true,
			Detail: fmt.Sprintf("fetched %d segment(s) / %d bytes", consumed.Sustained.SegmentCount, consumed.Sustained.BytesFetched),
		})
	}

	if qualityCheck {
		startSec := float64(pb.StreamStartMs) / 1000.0
		if pb.Delivery == "file" {
			startSec = float64(startMs) / 1000.0
		}
		res.Quality = evaluateQuality(ctx, r.opt, r.hasVMAF, dt.Name, pb.How.Picture.Shown, consumed.CapturedMedia, consumed.CaptureSuffix, startSec)
		if res.Quality != nil && res.Quality.HDRCheck != nil && !res.Quality.HDRCheck.Passed {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "hdr-preservation",
				Passed: false,
				Detail: strings.Join(res.Quality.HDRCheck.Mismatches, "; "),
			})
		}
	} else if len(consumed.CapturedMedia) > 0 {
		if probe, pErr := probeMediaBytes(ctx, consumed.CapturedMedia, consumed.CaptureSuffix); pErr == nil {
			res.Quality = &qualityMetrics{
				Probe:    probe,
				HDRCheck: evaluateHDRPreservation(probe, pb.How.Picture.Shown),
				Note:     "probe only",
			}
		}
	}

	if assertFn != nil {
		assertFn(&res, pb, consumed)
	}
	res.DurationMs = time.Since(started).Milliseconds()
	r.finishAssertions(&res)
	return res
}

// 1. direct-play
func (r *benchmarkRunner) runDirectPlay(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.DirectTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && strings.EqualFold(v.Picture.Codec, "h264")
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.DirectTitle, nil)
		if !ok {
			return newScenarioResult("direct-play", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "direct-play", dt, v, directPlayDevice(v), "", 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			isDirect := pb.Delivery == "file" && pb.How.As == "as-it-is"
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "direct-delivery",
				Passed: isDirect,
				Detail: fmt.Sprintf("delivery=%q how.as=%q (want file / as-it-is)", pb.Delivery, pb.How.As),
			})
			r.checkSustainedThresholds(res, consumed)
		})
}

// 2. remux (video copy + audio copy over HLS)
func (r *benchmarkRunner) runRemux(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.RemuxTitle, func(_ discoveredTitle, v richVersion) bool {
		def, hasA := v.defaultAudio()
		return hasA && (strings.EqualFold(def.Codec, "aac") || strings.EqualFold(def.Codec, "ac3") || strings.EqualFold(def.Codec, "eac3"))
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.RemuxTitle, nil)
		if !ok {
			return newScenarioResult("remux", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "remux", dt, v, remuxDevice(v), "", 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "hls-delivery",
				Passed: pb.Delivery == "hls",
				Detail: fmt.Sprintf("delivery=%q (want hls)", pb.Delivery),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "video-copied",
				Passed: pb.How.Picture.Sent == "as-it-is",
				Detail: fmt.Sprintf("how.picture.sent=%q (want as-it-is)", pb.How.Picture.Sent),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "audio-copied",
				Passed: pb.How.Sound.Sent == "as-it-is",
				Detail: fmt.Sprintf("how.sound.sent=%q (want as-it-is)", pb.How.Sound.Sent),
			})
			r.checkSustainedThresholds(res, consumed)
		})
}

// 3. audio-convert (video copy + audio re-encode over HLS)
func (r *benchmarkRunner) runAudioConvert(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.AudioConvertTitle, func(_ discoveredTitle, v richVersion) bool {
		_, hasConv := findConvertibleAudioTrack(v)
		return hasConv
	})
	if !ok {
		return newScenarioResult("audio-convert", benchNotAvailable, why)
	}
	convTrack, hasConv := findConvertibleAudioTrack(v)
	if !hasConv {
		return newScenarioResult("audio-convert", benchNotAvailable, "selected title has no non-AAC or >2ch audio track to convert")
	}
	device := map[string]any{
		"delivery": []string{"hls"},
		"video":    []map[string]any{videoCapForSource(v)},
		"audio":    []map[string]any{{"codec": "aac", "maxChannels": 2}},
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
	}
	return r.executeSingleScenario(ctx, "audio-convert", dt, v, device, convTrack.ID, 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "video-copied",
				Passed: pb.How.Picture.Sent == "as-it-is",
				Detail: fmt.Sprintf("how.picture.sent=%q (want as-it-is)", pb.How.Picture.Sent),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "audio-converted",
				Passed: pb.How.Sound.Sent == "converted",
				Detail: fmt.Sprintf("how.sound.sent=%q track=%s (want converted)", pb.How.Sound.Sent, convTrack.ID),
			})
			r.checkSustainedThresholds(res, consumed)
		})
}

// 4. cpu-transcode (independently verified CPU encode with zero GPU/cache contamination)
func (r *benchmarkRunner) runCPUTranscode(ctx context.Context) benchmarkScenarioResult {
	if len(r.opt.MetricsURLs) == 0 {
		return newScenarioResult("cpu-transcode", benchNotAvailable, "no --metrics-urls supplied to verify CPU encode execution without GPU or cache contamination")
	}
	dt, v, ok, why := r.selectTitle(r.opt.CPUTranscodeTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && (strings.EqualFold(v.Picture.Codec, "hevc") || v.Picture.Height >= 1080)
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.CPUTranscodeTitle, nil)
		if !ok {
			return newScenarioResult("cpu-transcode", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "cpu-transcode", dt, v, forceReencodeDevice(v), "", 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "picture-reencoded",
				Passed: pb.Delivery == "hls" && pb.How.Picture.Sent == "re-encoded",
				Detail: fmt.Sprintf("delivery=%q how.picture.sent=%q (want hls / re-encoded)", pb.Delivery, pb.How.Picture.Sent),
			})
			r.checkMetricsClean(res, true)
			cpuDelta, vaapiDelta := int64(0), int64(0)
			if res.Resources != nil {
				cpuDelta = res.Resources.CPUEncodeDelta
				vaapiDelta = res.Resources.VAAPIEncodeDelta
			}
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "cpu-encode-observed",
				Passed: cpuDelta > 0,
				Detail: fmt.Sprintf("jellyscale_transcode_jobs_hardware_total{kind=reencode,encode=cpu} delta=%d (want > 0; 0 indicates cached rendition or unexecuted encode)", cpuDelta),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "no-gpu-encode-contamination",
				Passed: vaapiDelta == 0,
				Detail: fmt.Sprintf("jellyscale_transcode_jobs_hardware_total{encode=vaapi} delta=%d (want 0 during CPU baseline)", vaapiDelta),
			})
			r.checkSustainedThresholds(res, consumed)
		})
}

// 5. gpu-transcode (requires verified VAAPI encode activity or explicit --gpu-encode-capable)
func (r *benchmarkRunner) runGPUTranscode(ctx context.Context) benchmarkScenarioResult {
	if len(r.opt.MetricsURLs) == 0 {
		return newScenarioResult("gpu-transcode", benchNotAvailable, "no --metrics-urls supplied to verify a qualified GPU encode worker")
	}
	probeSnap := r.captureResources(ctx)
	gpuOK, profiles := hasQualifiedGPU(probeSnap, r.opt.GPUEncodeCapable)
	if !gpuOK {
		reason := "no qualified GPU encode worker detected (decode-only profiles do not qualify for VAAPI encode; pass --gpu-encode-capable on a known GPU encode cluster)"
		if len(profiles) > 0 {
			reason = fmt.Sprintf("only GPU decode profiles (%s) observed; no VAAPI encode qualification detected (pass --gpu-encode-capable to test)", strings.Join(profiles, ","))
		}
		return newScenarioResult("gpu-transcode", benchNotAvailable, reason)
	}
	explicit := r.opt.GPUTranscodeTitle
	if explicit == "" {
		explicit = r.opt.CPUTranscodeTitle
	}
	dt, v, ok, why := r.selectTitle(explicit, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && (strings.EqualFold(v.Picture.Codec, "hevc") || v.Picture.Height >= 1080)
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(explicit, nil)
		if !ok {
			return newScenarioResult("gpu-transcode", benchNotAvailable, why)
		}
	}
	res := r.executeSingleScenario(ctx, "gpu-transcode", dt, v, forceReencodeDevice(v), "", 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "picture-reencoded",
				Passed: pb.Delivery == "hls" && pb.How.Picture.Sent == "re-encoded",
				Detail: fmt.Sprintf("delivery=%q how.picture.sent=%q", pb.Delivery, pb.How.Picture.Sent),
			})
			r.checkMetricsClean(res, true)
			vaapiDelta, cpuDelta := int64(0), int64(0)
			if res.Resources != nil {
				vaapiDelta = res.Resources.VAAPIEncodeDelta
				cpuDelta = res.Resources.CPUEncodeDelta
			}
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "vaapi-encode-observed",
				Passed: vaapiDelta > 0,
				Detail: fmt.Sprintf("jellyscale_transcode_jobs_hardware_total{encode=vaapi} delta=%d (want > 0; 0 indicates cache reuse or no GPU encode)", vaapiDelta),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "no-cpu-encode-fallback",
				Passed: cpuDelta == 0,
				Detail: fmt.Sprintf("jellyscale_transcode_jobs_hardware_total{encode=cpu} delta=%d (want 0 during GPU transcode)", cpuDelta),
			})
			r.checkSustainedThresholds(res, consumed)
		})
	if r.cpuRef != nil && r.cpuRef.Status == benchPass && res.Status == benchPass &&
		r.cpuRef.TitleLabel == res.TitleLabel && r.cpuRef.VersionID == res.VersionID &&
		r.cpuRef.Playback != nil && res.Playback != nil &&
		r.cpuRef.Playback.PictureCodec == res.Playback.PictureCodec &&
		r.cpuRef.Playback.PictureWidth == res.Playback.PictureWidth &&
		r.cpuRef.Playback.PictureHeight == res.Playback.PictureHeight &&
		r.cpuRef.Playback.ShownRange == res.Playback.ShownRange &&
		res.Startup != nil && res.Sustained != nil && r.cpuRef.Startup != nil && r.cpuRef.Sustained != nil {
		cmp := &gpuCPUComparison{
			TitleLabel:        res.TitleLabel,
			VersionID:         res.VersionID,
			CPUFirstSegmentMs: r.cpuRef.Startup.FirstSegmentMs,
			GPUFirstSegmentMs: res.Startup.FirstSegmentMs,
			CPUDeliveryRatio:  r.cpuRef.Sustained.DeliveryRatio,
			GPUDeliveryRatio:  res.Sustained.DeliveryRatio,
			CPUKbps:           r.cpuRef.Sustained.EffectiveKbps,
			GPUKbps:           res.Sustained.EffectiveKbps,
			GPUWorkerProfiles: profiles,
		}
		if r.cpuRef.Resources != nil {
			cmp.CPUEncodeDelta = r.cpuRef.Resources.CPUEncodeDelta
		}
		if res.Resources != nil {
			cmp.GPUHardwareDelta = res.Resources.VAAPIEncodeDelta
		}
		if r.cpuRef.Quality != nil && r.cpuRef.Quality.Measured {
			cmp.CPUSSIM = r.cpuRef.Quality.SSIM
			cmp.CPUPSNR = r.cpuRef.Quality.PSNR
			if r.cpuRef.Quality.VMAF != nil {
				cmp.CPUVMAF = *r.cpuRef.Quality.VMAF
			}
		}
		if res.Quality != nil && res.Quality.Measured {
			cmp.GPUSSIM = res.Quality.SSIM
			cmp.GPUPSNR = res.Quality.PSNR
			if res.Quality.VMAF != nil {
				cmp.GPUVMAF = *res.Quality.VMAF
			}
		}
		res.Comparison = cmp
	} else if r.cpuRef != nil {
		res.Notes = append(res.Notes, "CPU/GPU comparison skipped: both runs must pass on identical source and equivalent output codec/resolution/range")
	}
	return res
}

// 6. concurrent (aggregates raw wait and TTFB samples across all streams)
func (r *benchmarkRunner) runConcurrent(ctx context.Context) benchmarkScenarioResult {
	if len(r.library) == 0 {
		return newScenarioResult("concurrent", benchNotAvailable, "no ready titles available in deployment library")
	}
	type pick struct {
		dt discoveredTitle
		v  richVersion
	}
	var picks []pick
	if len(r.opt.ConcurrentTitles) > 0 {
		for _, raw := range r.opt.ConcurrentTitles {
			dt, v, ok, why := r.selectTitle(raw, nil)
			if !ok {
				return newScenarioResult("concurrent", benchNotAvailable, why)
			}
			picks = append(picks, pick{dt, v})
		}
	} else {
		for _, dt := range r.library {
			picks = append(picks, pick{dt, dt.Versions[0]})
		}
	}

	res := newScenarioResult("concurrent", benchFail, "")
	started := time.Now()
	before := r.captureResources(ctx)
	n := r.opt.Concurrency
	streamResults := make([]streamResult, n)
	var rawWaits []time.Duration
	var rawTTFBs []time.Duration
	var waitsMu sync.Mutex
	aggStatuses := newStatusCounter()

	var during *resourceSnapshot
	var duringWG sync.WaitGroup
	duringCtx, cancelDuring := context.WithCancel(ctx)
	if len(r.opt.MetricsURLs) > 0 || strings.TrimSpace(r.opt.ResourceCommand) != "" {
		duringWG.Add(1)
		go func() {
			defer duringWG.Done()
			wait := r.opt.SustainDuration / 2
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			sleepCtx(duringCtx, wait)
			if duringCtx.Err() == nil {
				during = r.captureResources(duringCtx)
			}
		}()
	}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			chosen := picks[idx%len(picks)]
			token := r.tokenFor(idx)
			mode := "transcode"
			device := forceReencodeDevice(chosen.v)
			if r.opt.ConcurrentMode == "mixed" {
				switch idx % 3 {
				case 0:
					mode = "direct-play"
					device = directPlayDevice(chosen.v)
				case 1:
					mode = "remux"
					device = remuxDevice(chosen.v)
				default:
					mode = "transcode"
					device = forceReencodeDevice(chosen.v)
				}
			}
			sr := streamResult{
				Index:      idx,
				TitleLabel: chosen.dt.Label,
				Mode:       mode,
			}
			payload := map[string]any{
				"titleId":   chosen.dt.ID,
				"versionId": chosen.v.ID,
				"startMs":   0,
				"device":    device,
			}
			streamAPI := newClient(r.opt.Target)
			streamAPI.Version = apiVersion(r.api)
			streamAPI.RequestTimeout = r.opt.RequestTimeout
			streamAPI.HTTP = r.httpClient
			playTime := time.Now()
			pb, playDur, status, reason, err := r.startPlayWithClient(ctx, streamAPI, token, payload)
			if err != nil {
				sr.Error = err.Error()
				streamResults[idx] = sr
				return
			}
			aggStatuses.add(status)
			if status != http.StatusCreated {
				sr.Error = fmt.Sprintf("Play refused HTTP %d (%s)", status, reason)
				streamResults[idx] = sr
				return
			}
			defer func() { _, _ = streamAPI.End(ctx, token, pb.ID) }()
			sr.Delivery = pb.Delivery
			sr.PictureSent = pb.How.Picture.Sent
			sr.SoundSent = pb.How.Sound.Sent
			consumed := r.consumePlaybackWithClient(ctx, streamAPI, token, pb, playTime, playDur.Milliseconds(), consumeHooks{
				MaxCaptureBytes: 512 << 10,
				PaceRealtime:    true,
			})
			sr.FirstByteMs = consumed.Startup.FirstByteMs
			sr.ElapsedMs = consumed.Sustained.ElapsedMs
			sr.BytesFetched = consumed.Sustained.BytesFetched
			sr.SegmentCount = consumed.Sustained.SegmentCount
			sr.BitrateEstimated = consumed.Sustained.BitrateEstimated
			sr.DeliveryRatio = consumed.Sustained.DeliveryRatio
			sr.Stalls = consumed.Stalls
			sr.Waits = consumed.Waits
			sr.HTTPStatuses = consumed.Statuses
			if consumed.FatalErr != nil {
				sr.Error = consumed.FatalErr.Error()
			}
			waitsMu.Lock()
			rawWaits = append(rawWaits, consumed.RawWaits...)
			rawTTFBs = append(rawTTFBs, consumed.RawTTFBs...)
			for code, count := range consumed.Statuses {
				var c int
				if _, err := fmt.Sscanf(code, "%d", &c); err == nil {
					for j := 0; j < count; j++ {
						aggStatuses.add(c)
					}
				}
			}
			waitsMu.Unlock()
			streamResults[idx] = sr
		}(i)
	}
	wg.Wait()
	cancelDuring()
	duringWG.Wait()
	after := r.captureResources(ctx)

	elapsed := time.Since(started)
	var aggBytes int64
	var aggSegs int
	var sumRatio float64
	ratioStreams := 0
	var totalStalls int
	var totalStallMs, maxStallMs int64
	failedStreams := 0
	for _, sr := range streamResults {
		aggBytes += sr.BytesFetched
		aggSegs += sr.SegmentCount
		if sr.DeliveryRatio > 0 {
			sumRatio += sr.DeliveryRatio
			ratioStreams++
		}
		totalStalls += sr.Stalls.Count
		totalStallMs += sr.Stalls.TotalMs
		maxStallMs = max(maxStallMs, sr.Stalls.MaxMs)
		if sr.Error != "" {
			failedStreams++
		}
	}
	aggKbps := 0.0
	if elapsed > 0 {
		aggKbps = (float64(aggBytes) * 8.0 / 1000.0) / elapsed.Seconds()
	}
	avgRatio := 0.0
	if ratioStreams > 0 {
		avgRatio = sumRatio / float64(ratioStreams)
	}
	res.Streams = streamResults
	res.Sustained = &sustainedMetrics{
		ElapsedMs:      elapsed.Milliseconds(),
		BytesFetched:   aggBytes,
		SegmentCount:   aggSegs,
		DeliveryRatio:  avgRatio,
		AggregateBytes: aggBytes,
		AggregateKbps:  aggKbps,
		Concurrency:    n,
	}
	if len(rawWaits) > 0 {
		w := computeWaitPercentiles(rawWaits)
		res.Waits = &w
	}
	if len(rawTTFBs) > 0 {
		tw := computeWaitPercentiles(rawTTFBs)
		res.TTFBWaits = &tw
	}
	res.Stalls = &stallMetrics{Count: totalStalls, TotalMs: totalStallMs, MaxMs: maxStallMs}
	res.HTTPStatuses = aggStatuses.snapshot()
	res.Resources = computeResourceDelta(before, during, after)
	res.DurationMs = elapsed.Milliseconds()
	r.checkMetricsClean(&res, false)
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "all-streams-succeeded",
		Passed: failedStreams == 0,
		Detail: fmt.Sprintf("%d/%d concurrent streams succeeded (mode=%s, agg=%.1f kbps)", n-failedStreams, n, r.opt.ConcurrentMode, aggKbps),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "concurrent-stall-budget",
		Passed: totalStalls <= r.opt.MaxStalls*n,
		Detail: fmt.Sprintf("totalStalls=%d (want <= %d)", totalStalls, r.opt.MaxStalls*n),
	})
	minSegs := max(2, r.opt.MinSegments)
	minDurMs := r.opt.MinSustainDuration.Milliseconds()
	perStreamFails := 0
	var perStreamDetail []string
	for _, sr := range streamResults {
		if sr.Error != "" {
			continue
		}
		if sr.SegmentCount < minSegs {
			perStreamFails++
			perStreamDetail = append(perStreamDetail, fmt.Sprintf("stream-%d segments=%d<%d", sr.Index, sr.SegmentCount, minSegs))
		}
		if minDurMs > 0 && sr.ElapsedMs < minDurMs {
			perStreamFails++
			perStreamDetail = append(perStreamDetail, fmt.Sprintf("stream-%d elapsed=%dms<%dms", sr.Index, sr.ElapsedMs, minDurMs))
		}
		if r.opt.MinDeliveryRatio > 0 && sr.BitrateEstimated && sr.DeliveryRatio < r.opt.MinDeliveryRatio {
			perStreamFails++
			perStreamDetail = append(perStreamDetail, fmt.Sprintf("stream-%d ratio=%.2fx<%.2fx", sr.Index, sr.DeliveryRatio, r.opt.MinDeliveryRatio))
		}
		if sr.Stalls.Count > r.opt.MaxStalls {
			perStreamFails++
			perStreamDetail = append(perStreamDetail, fmt.Sprintf("stream-%d stalls=%d>%d", sr.Index, sr.Stalls.Count, r.opt.MaxStalls))
		}
		if r.opt.MaxStallMs > 0 && sr.Stalls.TotalMs > r.opt.MaxStallMs {
			perStreamFails++
			perStreamDetail = append(perStreamDetail, fmt.Sprintf("stream-%d stallMs=%d>%d", sr.Index, sr.Stalls.TotalMs, r.opt.MaxStallMs))
		}
	}
	detail := fmt.Sprintf("all %d concurrent streams met per-stream sustained criteria", n)
	if len(perStreamDetail) > 0 {
		detail = strings.Join(perStreamDetail, "; ")
	}
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "per-stream-sustained-criteria",
		Passed: perStreamFails == 0 && failedStreams == 0,
		Detail: detail,
	})
	r.finishAssertions(&res)
	return res
}

// 7. seek (exercises requested delivery modes and validates seek landing accuracy)
func (r *benchmarkRunner) runSeek(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.SeekTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.LengthMs >= 60_000
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.SeekTitle, nil)
		if !ok {
			return newScenarioResult("seek", benchNotAvailable, why)
		}
	}
	res := newScenarioResult("seek", benchFail, "")
	res.TitleLabel = dt.Label
	res.VersionID = v.ID
	started := time.Now()
	token := r.tokenFor(0)
	before := r.captureResources(ctx)
	lengthMs := v.LengthMs
	if lengthMs <= 0 {
		lengthMs = 600_000
	}
	fractions := []float64{0.10, 0.50, 0.25, 0.75, 0.35, 0.60, 0.15, 0.85}
	var hops []seekHop
	var seekLatencies []time.Duration
	aggStatuses := newStatusCounter()
	failedHops := 0
	totalStalls := 0
	var totalStallMs, maxStallMs int64

	gpuChecked := false
	gpuReady := false

	for _, mode := range r.opt.SeekModes {
		var device map[string]any
		wantDelivery := "hls"
		switch mode {
		case "direct-play":
			device = directPlayDevice(v)
			wantDelivery = "file"
		case "remux":
			device = remuxDevice(v)
		case "cpu-transcode":
			device = forceReencodeDevice(v)
		case "gpu-transcode":
			if !gpuChecked {
				gpuChecked = true
				gpuReady, _ = hasQualifiedGPU(before, r.opt.GPUEncodeCapable)
			}
			if !gpuReady {
				res.Notes = append(res.Notes, "seek mode gpu-transcode skipped: no qualified GPU encode worker")
				continue
			}
			device = forceReencodeDevice(v)
		case "prepared":
			device = map[string]any{
				"delivery": []string{"hls"},
				"hls":      map[string]any{"separateAudio": true},
				"video":    []map[string]any{h264SDRCap(1920, 1080)},
				"audio":    []map[string]any{{"codec": "aac", "maxChannels": 2}, {"codec": "ac3", "maxChannels": 6}, {"codec": "eac3", "maxChannels": 6}},
			}
		default:
			continue
		}

		for i := 0; i < r.opt.SeekCount; i++ {
			targetMs := int64(float64(lengthMs) * fractions[i%len(fractions)])
			hop := seekHop{Mode: mode, TargetMs: targetMs}
			hopStart := time.Now()
			pb, playDur, status, reason, err := r.startPlayFull(ctx, token, map[string]any{
				"titleId":   dt.ID,
				"versionId": v.ID,
				"startMs":   targetMs,
				"device":    device,
			})
			hop.PlayMs = playDur.Milliseconds()
			if err != nil {
				hop.Error = err.Error()
				hop.TotalMs = time.Since(hopStart).Milliseconds()
				failedHops++
				hops = append(hops, hop)
				continue
			}
			aggStatuses.add(status)
			if status != http.StatusCreated {
				hop.Error = fmt.Sprintf("HTTP %d (%s)", status, reason)
				hop.TotalMs = time.Since(hopStart).Milliseconds()
				failedHops++
				hops = append(hops, hop)
				continue
			}
			hop.Delivery = pb.Delivery
			var startOffsetBytes int64
			if pb.Delivery == "file" && lengthMs > 0 {
				// Probe total size via HEAD to map targetMs to expected byte range.
				mediaURL, mErr := resolveMediaURL(r.opt.Target, pb.Link)
				if mErr == nil {
					if headReq, hErr := http.NewRequestWithContext(ctx, http.MethodHead, mediaURL, nil); hErr == nil {
						if headResp, doErr := r.httpClient.Do(headReq); doErr == nil {
							headResp.Body.Close()
							if headResp.ContentLength > 0 {
								startOffsetBytes = int64(float64(targetMs) / float64(lengthMs) * float64(headResp.ContentLength))
							}
						}
					}
				}
			}
			consumed := r.consumePlayback(ctx, token, pb, hopStart, playDur.Milliseconds(), consumeHooks{
				MaxDuration:           4 * time.Second,
				MaxCaptureBytes:       512 << 10,
				StartOffsetBytes:      startOffsetBytes,
				SkipReport:            true,
				StopAfterFirstSegment: true,
			})
			r.endPlayback(ctx, token, pb.ID)
			hop.FirstByteMs = consumed.Startup.FirstByteMs
			hop.FirstSegMs = consumed.Startup.FirstSegmentMs
			hop.TotalMs = time.Since(hopStart).Milliseconds()
			hop.PostSeekSegs = consumed.Sustained.SegmentCount
			hop.PostSeekBytes = consumed.Sustained.BytesFetched
			hop.Stalled = consumed.Stalls.Count > 0
			totalStalls += consumed.Stalls.Count
			totalStallMs += consumed.Stalls.TotalMs
			maxStallMs = max(maxStallMs, consumed.Stalls.MaxMs)

			if pb.Delivery == "hls" {
				hop.LandedMs = pb.StreamStartMs + int64(math.Round(consumed.LandedOffsetSec*1000))
				hop.LandingVerified = true
				diff := hop.LandedMs - hop.TargetMs
				if diff < 0 {
					diff = -diff
				}
				hop.LandingErrorMs = diff
			} else if ptsMs, ptsOK := probePacketTimestampMs(ctx, consumed.CapturedMedia, consumed.CaptureSuffix); ptsOK {
				hop.LandedMs = ptsMs
				hop.LandingVerified = true
				diff := hop.LandedMs - hop.TargetMs
				if diff < 0 {
					diff = -diff
				}
				hop.LandingErrorMs = diff
			} else {
				// Never treat circular byte-ratio math as verified direct-file landing accuracy.
				hop.LandingVerified = false
				hop.LandingNote = "direct-file seek landing accuracy unverified (no decodable packet timestamp)"
				res.Notes = append(res.Notes, fmt.Sprintf("%s hop target=%dms: %s", mode, hop.TargetMs, hop.LandingNote))
			}

			switch {
			case consumed.FatalErr != nil:
				hop.Error = consumed.FatalErr.Error()
				failedHops++
			case pb.Delivery != wantDelivery:
				hop.Error = fmt.Sprintf("delivery=%q want %q", pb.Delivery, wantDelivery)
				failedHops++
			case hop.LandingVerified && hop.LandingErrorMs > r.opt.MaxSeekErrorMs:
				hop.Error = fmt.Sprintf("landing error %dms > max %dms (target=%dms landed=%dms)", hop.LandingErrorMs, r.opt.MaxSeekErrorMs, hop.TargetMs, hop.LandedMs)
				failedHops++
			default:
				seekLatencies = append(seekLatencies, time.Duration(hop.FirstSegMs)*time.Millisecond)
			}
			for code, count := range consumed.Statuses {
				var c int
				if _, err := fmt.Sscanf(code, "%d", &c); err == nil {
					for j := 0; j < count; j++ {
						aggStatuses.add(c)
					}
				}
			}
			hops = append(hops, hop)
		}
	}

	after := r.captureResources(ctx)
	rec := &recoveryMetrics{
		Kind:     "seek",
		Survived: failedHops == 0 && len(hops) > 0,
		SeekHops: hops,
	}
	if len(seekLatencies) > 0 {
		wp := computeWaitPercentiles(seekLatencies)
		rec.SeekLatencyP50Ms = wp.P50Ms
		rec.SeekLatencyP95Ms = wp.P95Ms
		rec.SeekLatencyMaxMs = wp.MaxMs
		res.Waits = &wp
	}
	res.Recovery = rec
	res.Stalls = &stallMetrics{Count: totalStalls, TotalMs: totalStallMs, MaxMs: maxStallMs}
	res.HTTPStatuses = aggStatuses.snapshot()
	res.Resources = computeResourceDelta(before, nil, after)
	res.DurationMs = time.Since(started).Milliseconds()
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "seeks-accurate-and-succeeded",
		Passed: failedHops == 0 && len(hops) > 0,
		Detail: fmt.Sprintf("%d/%d seek hops succeeded within %dms across modes %v", len(hops)-failedHops, len(hops), r.opt.MaxSeekErrorMs, r.opt.SeekModes),
	})
	r.finishAssertions(&res)
	return res
}

// 8. worker-loss (requires verified disruption and continuation past pre-kill buffer)
func (r *benchmarkRunner) runWorkerLoss(ctx context.Context) benchmarkScenarioResult {
	if strings.TrimSpace(r.opt.KillCommand) == "" {
		return newScenarioResult("worker-loss", benchSkipped, "no --kill-command supplied")
	}
	dt, v, ok, why := r.selectTitle(r.opt.WorkerLossTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && v.LengthMs >= 60_000
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.WorkerLossTitle, nil)
		if !ok {
			return newScenarioResult("worker-loss", benchNotAvailable, why)
		}
	}
	res := newScenarioResult("worker-loss", benchFail, "")
	res.TitleLabel = dt.Label
	res.VersionID = v.ID
	started := time.Now()
	token := r.tokenFor(0)
	before := r.captureResources(ctx)

	playTime := time.Now()
	pb, playDur, status, reason, err := r.startPlayFull(ctx, token, map[string]any{
		"titleId":   dt.ID,
		"versionId": v.ID,
		"startMs":   0,
		"device":    forceReencodeDevice(v),
	})
	if err != nil {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("Play failed: %v", err)
		return res
	}
	if status != http.StatusCreated {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("Play refused HTTP %d (%s)", status, reason)
		return res
	}
	defer r.endPlayback(ctx, token, pb.ID)
	res.Playback = pb.summary()

	var killMu sync.Mutex
	var killStartedAt time.Time
	var killErr error
	var killRan bool
	var holder jobHolder
	killDone := make(chan struct{})

	triggerKill := func(_ int, _ float64) {
		killMu.Lock()
		if killRan {
			killMu.Unlock()
			return
		}
		killRan = true
		killStartedAt = time.Now()
		killMu.Unlock()
		go func() {
			defer close(killDone)
			// Poll --log briefly so the worker's claim line is visible before killing.
			var found jobHolder
			if len(r.opt.Logs) > 0 {
				for attempt := 0; attempt < 5; attempt++ {
					if text, logErr := readLogs(r.opt.Logs); logErr == nil {
						if h := currentHolder(parseLogText(text), pb.ID); h.Found {
							found = h
							break
						}
					}
					sleepCtx(ctx, 200*time.Millisecond)
				}
			}
			err := runKillCommand(ctx, r.opt.KillCommand, found, pb.ID)
			killMu.Lock()
			holder = found
			killErr = err
			killMu.Unlock()
		}()
	}

	disruptionTime := func() time.Time {
		killMu.Lock()
		defer killMu.Unlock()
		return killStartedAt
	}

	consumed := r.consumePlayback(ctx, token, pb, playTime, playDur.Milliseconds(), consumeHooks{
		OnAfterFirstSegment: triggerKill,
		MaxDuration:         r.opt.WorkerLossWait,
		MaxCaptureBytes:     512 << 10,
		PaceRealtime:        true,
		WaitBeyondPreKill:   true,
		DisruptionTime:      disruptionTime,
	})
	killTimedOut := false
	if killRan {
		select {
		case <-killDone:
		case <-time.After(15 * time.Second):
			killTimedOut = true
			killMu.Lock()
			killErr = fmt.Errorf("kill command timed out after 15s")
			killMu.Unlock()
		}
	}
	after := r.captureResources(ctx)
	res.Resources = computeResourceDelta(before, nil, after)

	// Require disruption evidence tied to the actual job holder, replacement worker,
	// or worker-identity metrics — never an unrelated transient HTTP 503/429 alone.
	disrupted := false
	signal := ""
	var replacementWorker, replacementJob string
	if killRan && killErr == nil && len(r.opt.Logs) > 0 && holder.Found {
		for attempt := 0; attempt < 5; attempt++ {
			if text, logErr := readLogs(r.opt.Logs); logErr == nil {
				if h := currentHolder(parseLogText(text), pb.ID); h.Found {
					if h.Worker != "" && holder.Worker != "" && h.Worker != holder.Worker {
						disrupted = true
						signal = "log-worker-replaced"
						replacementWorker = h.Worker
						replacementJob = h.JobID
						break
					}
					if h.JobID != "" && holder.JobID != "" && h.JobID != holder.JobID {
						disrupted = true
						signal = "log-job-replaced"
						replacementWorker = h.Worker
						replacementJob = h.JobID
						break
					}
				}
			}
			sleepCtx(ctx, 200*time.Millisecond)
		}
	}
	if !disrupted && res.Resources != nil {
		switch {
		case res.Resources.DrainingObserved:
			disrupted, signal = true, "metrics-draining"
		case res.Resources.RestartObserved:
			disrupted, signal = true, "metrics-process-restart"
		case res.Resources.ReapedDelta > 0:
			disrupted, signal = true, "metrics-job-reaped"
		}
	}
	recoveryMs := consumed.PostKillRecoveryMs
	rec := &recoveryMetrics{
		Kind:                  "worker-loss",
		RecoveryMs:            recoveryMs,
		DroppedSegments:       consumed.DroppedSegs,
		RetriedRequests:       consumed.RetriedReqs,
		Survived:              consumed.FatalErr == nil && killRan && !killTimedOut && killErr == nil && disrupted && consumed.BeyondPreKillBuffer,
		DisruptionObserved:    disrupted,
		DisruptionSignal:      signal,
		PreKillLastSeq:        consumed.PreKillLastSeq,
		PostKillLastSeq:       consumed.LastSeq,
		PreKillBufferAheadSec: consumed.PreKillBufferAheadSec,
		BeyondPreKillBuffer:   consumed.BeyondPreKillBuffer,
		KillCommandRan:        killRan,
		KillTimedOut:          killTimedOut,
		WorkerID:              holder.Worker,
		ReplacementWorkerID:   replacementWorker,
		JobID:                 holder.JobID,
		ReplacementJobID:      replacementJob,
	}
	if killErr != nil {
		rec.KillError = killErr.Error()
	}
	res.Recovery = rec
	res.Startup = &consumed.Startup
	res.Sustained = &consumed.Sustained
	res.Waits = &consumed.Waits
	if consumed.TTFBWaits.Count > 0 {
		tw := consumed.TTFBWaits
		res.TTFBWaits = &tw
	}
	res.Stalls = &consumed.Stalls
	res.HTTPStatuses = consumed.Statuses
	res.DurationMs = time.Since(started).Milliseconds()
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "kill-command-executed",
		Passed: killRan && !killTimedOut && killErr == nil,
		Detail: fmt.Sprintf("ran=%v timedOut=%v err=%v", killRan, killTimedOut, killErr),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "worker-disruption-observed",
		Passed: disrupted,
		Detail: fmt.Sprintf("disrupted=%v signal=%q", disrupted, signal),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "progressed-beyond-prekill",
		Passed: consumed.BeyondPreKillBuffer,
		Detail: fmt.Sprintf("preKillLastSeq=%d postKillLastSeq=%d (need > preKillLastSeq+1)", consumed.PreKillLastSeq, consumed.LastSeq),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "playback-survived",
		Passed: consumed.FatalErr == nil,
		Detail: fmt.Sprintf("fatal=%v dropped=%d retried=%d recoveryMs=%d", consumed.FatalErr, consumed.DroppedSegs, consumed.RetriedReqs, recoveryMs),
	})
	if r.opt.MaxRecoveryMs > 0 {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "recovery-latency-budget",
			Passed: recoveryMs <= r.opt.MaxRecoveryMs,
			Detail: fmt.Sprintf("recoveryMs=%d (want <= %d)", recoveryMs, r.opt.MaxRecoveryMs),
		})
	}
	r.finishAssertions(&res)
	return res
}

// 9. cold-subtitle (strict track matching, no silent substitution, pack verified)
func (r *benchmarkRunner) runColdSubtitle(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.ColdSubtitleTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.hasSubtitle()
	})
	if !ok {
		return newScenarioResult("cold-subtitle", benchNotAvailable, why)
	}
	explicitTrack := r.opt.ColdSubtitleTrack != ""
	subID := r.opt.ColdSubtitleTrack
	if subID == "" {
		tr, found := v.firstSubtitle(true)
		if !found {
			return newScenarioResult("cold-subtitle", benchNotAvailable, "selected title has no subtitle track")
		}
		subID = tr.ID
	}

	res := newScenarioResult("cold-subtitle", benchFail, "")
	res.TitleLabel = dt.Label
	res.VersionID = v.ID
	started := time.Now()
	token := r.tokenFor(0)
	before := r.captureResources(ctx)

	device := map[string]any{
		"delivery": []string{"hls", "file"},
		"file": map[string]any{
			"containers":   []string{"mp4", "mkv", "mov"},
			"choosesAudio": true,
		},
		"subtitles": map[string]any{
			"externalText":   []string{"webvtt"},
			"unselectedText": true,
			"externalBitmap": []string{"bitmap-cues-png"},
		},
		"video": []map[string]any{videoCapForSource(v)},
		"audio": audioCapsForSource(v),
	}
	playTime := time.Now()
	pb, playDur, status, reason, err := r.startPlayFull(ctx, token, map[string]any{
		"titleId":         dt.ID,
		"versionId":       v.ID,
		"startMs":         0,
		"subtitleTrackId": subID,
		"device":          device,
	})
	if err != nil {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("Play failed: %v", err)
		return res
	}
	if status != http.StatusCreated {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Reason = fmt.Sprintf("Play refused HTTP %d (%s)", status, reason)
		return res
	}
	defer r.endPlayback(ctx, token, pb.ID)
	res.Playback = pb.summary()
	res.Startup = &startupMetrics{
		PlayResponseMs: playDur.Milliseconds(),
		FirstByteMs:    time.Since(playTime).Milliseconds(),
	}

	// Never silently substitute another subtitle track.
	subLink := ""
	subDelivery := ""
	for _, s := range pb.Subtitles {
		if s.TrackID == subID && s.Link != "" {
			subLink = s.Link
			subDelivery = s.Delivery
			break
		}
	}
	if subLink == "" {
		res.DurationMs = time.Since(started).Milliseconds()
		if explicitTrack {
			res.Status = benchFail
			res.Reason = fmt.Sprintf("requested subtitle track %q was not offered with an external link (refusing silent substitution)", subID)
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "requested-subtitle-offered",
				Passed: false,
				Detail: res.Reason,
			})
		} else {
			res.Status = benchNotAvailable
			res.Reason = fmt.Sprintf("selected subtitle track %q was not offered with an external link (webvtt or bitmap-cues)", subID)
		}
		return res
	}

	sc := newStatusCounter()
	sc.add(status)
	sm, pollErr := r.pollSubtitle(ctx, subID, subDelivery, subLink, r.opt.SubtitleTimeout, sc)
	after := r.captureResources(ctx)
	res.Subtitle = &sm
	res.HTTPStatuses = sc.snapshot()
	res.Resources = computeResourceDelta(before, nil, after)
	// Refine cacheState using Prometheus jellyscale_subtitle_delivery_total deltas when available.
	if res.Resources != nil {
		switch {
		case res.Resources.SubtitleColdDelta > 0:
			sm.CacheState = "cold"
		case res.Resources.SubtitleWarmingDelta > 0:
			sm.CacheState = "warming"
		case res.Resources.SubtitlePreparedDelta > 0 && sm.SubtitlePreparing == 0 && sm.FirstPackPreparing == 0:
			sm.CacheState = "warm-cache"
		}
		res.Subtitle = &sm
	}
	res.DurationMs = time.Since(started).Milliseconds()
	res.Notes = append(res.Notes, fmt.Sprintf("subtitle cacheState=%s (preparing=%d, packPreparing=%d)", sm.CacheState, sm.SubtitlePreparing, sm.FirstPackPreparing))
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "requested-subtitle-offered",
		Passed: true,
		Detail: fmt.Sprintf("track=%s delivery=%s", subID, subDelivery),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "subtitle-ready",
		Passed: pollErr == nil,
		Detail: fmt.Sprintf("cache=%s first=%dms ready=%dms retries=%d bytes=%d cues=%d err=%v", sm.CacheState, sm.FirstResponseMs, sm.TimeToReadyMs, sm.Retries, sm.Bytes, sm.CueCount, pollErr),
	})
	if subDelivery == "bitmap-cues" && sm.WindowCount > 0 {
		res.Assertions = append(res.Assertions, benchmarkAssert{
			Check:  "bitmap-pack-delivered",
			Passed: sm.FirstPackFetched,
			Detail: fmt.Sprintf("fetched=%v bytes=%d emptyOk=%v popWin=%d popBytes=%d", sm.FirstPackFetched, sm.FirstPackBytes, sm.FirstPackEmptyOK, sm.PopulatedWindow, sm.PopulatedPackBytes),
		})
	}
	r.finishAssertions(&res)
	return res
}

// 10. prepared (proves prepared reuse without new video encoding + audio switch & continued video)
func (r *benchmarkRunner) runPrepared(ctx context.Context) benchmarkScenarioResult {
	if len(r.opt.MetricsURLs) == 0 {
		return newScenarioResult("prepared", benchNotAvailable, "no --metrics-urls supplied to verify prepared video reuse without new video encoding")
	}
	dt, v, ok, why := r.selectTitle(r.opt.PreparedTitle, func(_ discoveredTitle, v richVersion) bool {
		return (v.Picture != nil && v.Picture.Height >= 1080) || (v.Picture != nil && v.audioCount() >= 2)
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.PreparedTitle, nil)
		if !ok {
			return newScenarioResult("prepared", benchNotAvailable, why)
		}
	}
	device := map[string]any{
		"delivery": []string{"hls"},
		"hls": map[string]any{
			"separateAudio": true,
		},
		"video": []map[string]any{h264SDRCap(1920, 1080)},
		"audio": []map[string]any{
			{"codec": "aac", "maxChannels": 2},
			{"codec": "ac3", "maxChannels": 6},
			{"codec": "eac3", "maxChannels": 6},
		},
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
	}

	res := r.executeSingleScenario(ctx, "prepared", dt, v, device, "", 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			pm := &preparedMetrics{
				SeparateAudio:      res.Playback != nil && res.Playback.SeparateAudio,
				InitialRenditionID: consumed.ActiveAudioID,
			}
			r.checkMetricsClean(res, true)
			cpuDelta, vaapiDelta := int64(0), int64(0)
			hwVerified := false
			if res.Resources != nil {
				cpuDelta = res.Resources.CPUEncodeDelta
				vaapiDelta = res.Resources.VAAPIEncodeDelta
				hwVerified = res.Resources.HardwareMetricsVerified
			}
			pm.HardwareVerified = hwVerified
			pm.NoNewVideoEncode = hwVerified && cpuDelta == 0 && vaapiDelta == 0
			noEncodeDetail := fmt.Sprintf("hardwareMetricsVerified=%v cpuEncodeDelta=%d vaapiEncodeDelta=%d (want verified 0/0 for prepared reuse)", hwVerified, cpuDelta, vaapiDelta)
			if !hwVerified {
				noEncodeDetail = "hardware encode counters absent or unscraped; cannot claim verified zero new video encode"
			}
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "no-new-video-encode",
				Passed: pm.NoNewVideoEncode,
				Detail: noEncodeDetail,
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "prepared-reencoded",
				Passed: pb.How.Picture.Sent == "re-encoded",
				Detail: fmt.Sprintf("how.picture.sent=%q renditionId=%q (want re-encoded)", pb.How.Picture.Sent, pb.RenditionID),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "hls-delivered",
				Passed: pb.Delivery == "hls",
				Detail: fmt.Sprintf("delivery=%q renditionId=%q", pb.Delivery, pb.RenditionID),
			})
			r.checkSustainedThresholds(res, consumed)

			// Map hlsRenditionId -> trackId from Playback.audio[].hlsRenditions.
			renditionToTrack := map[string]string{}
			for _, a := range pb.Audio {
				for _, hr := range a.HLSRenditions {
					renditionToTrack[hr.HLSRenditionID] = a.TrackID
				}
			}

			if consumed.Multivariant != nil && consumed.PlaylistURL != "" {
				sc := newStatusCounter()
				// Verify default audio track (playlist, init segment, and media segment) returns 200 with bytes.
				for _, aud := range consumed.Multivariant.Audio {
					if aud.Default && aud.URI != "" {
						defOK := false
						defDetail := ""
						defURL, uErr := resolveMediaURL(consumed.PlaylistURL, aud.URI)
						if uErr != nil {
							defDetail = uErr.Error()
						} else {
							defBody, defSt, _, _, defErr := r.fetchURL(ctx, defURL, nil, sc)
							if defErr != nil || defSt != http.StatusOK || len(defBody) == 0 {
								defDetail = fmt.Sprintf("default audio playlist status=%d bytes=%d err=%v", defSt, len(defBody), defErr)
							} else {
								defPL := parseHLSMediaPlaylist(string(defBody))
								initOK := true
								if defPL.MapURI != "" {
									initOK = false
									if initURL, iErr := resolveMediaURL(defURL, defPL.MapURI); iErr == nil {
										initBody, initSt, _, _, initErr := r.fetchURL(ctx, initURL, nil, sc)
										initOK = initErr == nil && initSt == http.StatusOK && len(initBody) > 0
										if !initOK {
											defDetail = fmt.Sprintf("default audio init status=%d bytes=%d err=%v", initSt, len(initBody), initErr)
										}
									} else {
										defDetail = iErr.Error()
									}
								}
								if initOK {
									if len(defPL.Segments) == 0 {
										defDetail = "default audio playlist listed no segments"
									} else if segURL, sErr := resolveMediaURL(defURL, defPL.Segments[0].URI); sErr != nil {
										defDetail = sErr.Error()
									} else {
										segBody, segSt, _, _, segErr := r.fetchURL(ctx, segURL, nil, sc)
										if segErr == nil && segSt == http.StatusOK && len(segBody) > 0 {
											defOK = true
											defDetail = fmt.Sprintf("default audio %s delivered (%d bytes)", aud.URI, len(segBody))
										} else {
											defDetail = fmt.Sprintf("default audio segment status=%d bytes=%d err=%v", segSt, len(segBody), segErr)
										}
									}
								}
							}
						}
						res.Assertions = append(res.Assertions, benchmarkAssert{
							Check:  "default-audio-delivered",
							Passed: defOK,
							Detail: defDetail,
						})
						break
					}
				}

				if len(consumed.Multivariant.Audio) >= 2 {
					var alternate *hlsAudioRendition
					for i := range consumed.Multivariant.Audio {
						cand := &consumed.Multivariant.Audio[i]
						if cand.StableRenditionID != "" && cand.StableRenditionID != consumed.ActiveAudioID && cand.URI != "" {
							alternate = cand
							break
						}
					}
					if alternate != nil {
						pm.SwitchAttempted = true
						pm.SwitchedRenditionID = alternate.StableRenditionID
						pm.ExpectedAudioTrackID = renditionToTrack[alternate.StableRenditionID]
						altAudioOK := false
						if altURL, uErr := resolveMediaURL(consumed.PlaylistURL, alternate.URI); uErr == nil {
							if plBody, plStatus, _, _, plErr := r.fetchURL(ctx, altURL, nil, sc); plErr == nil && plStatus == http.StatusOK {
								pl := parseHLSMediaPlaylist(string(plBody))
								initOK := true
								if pl.MapURI != "" {
									initOK = false
									if initURL, iErr := resolveMediaURL(altURL, pl.MapURI); iErr == nil {
										initBody, initSt, _, _, initErr := r.fetchURL(ctx, initURL, nil, sc)
										initOK = initErr == nil && initSt == http.StatusOK && len(initBody) > 0
									}
								}
								if initOK && len(pl.Segments) > 0 {
									if segURL, sErr := resolveMediaURL(altURL, pl.Segments[0].URI); sErr == nil {
										segBody, segStatus, _, segLat, segErr := r.fetchURL(ctx, segURL, nil, sc)
										if segErr == nil && segStatus == http.StatusOK && len(segBody) > 0 {
											pm.SwitchedSegmentBytes = int64(len(segBody))
											pm.SwitchedSegmentLatency = segLat.Milliseconds()
											altAudioOK = true
										}
									}
								}
							}
						}
						// Report the switched hlsRenditionId and verify getPlaybackDelivery.
						token := r.tokenFor(0)
						_, _ = r.api.Send(ctx, http.MethodPost, "/api/"+apiVersion(r.api)+"/playbacks/"+pb.ID+"/reports", token, map[string]any{
							"positionMs":     pb.StreamStartMs + 2000,
							"paused":         false,
							"hlsRenditionId": alternate.StableRenditionID,
						})
						deliveryMatch := false
						if delGot, delErr := r.api.Send(ctx, http.MethodGet, "/api/"+apiVersion(r.api)+"/playbacks/"+pb.ID+"/delivery", token, nil); delErr == nil {
							pm.DeliveryCheckStatus = delGot.Status
							if delGot.Status == http.StatusOK {
								var del struct {
									SelectedAudio *string `json:"selectedAudioTrackId"`
								}
								if json.Unmarshal(delGot.Body, &del) == nil && del.SelectedAudio != nil {
									pm.DeliveryAudioTrackID = *del.SelectedAudio
									deliveryMatch = pm.ExpectedAudioTrackID == "" || pm.DeliveryAudioTrackID == pm.ExpectedAudioTrackID
								}
							}
						}
						// Verify continued video delivery at the next expected video segment strictly after consumed.LastSeq.
						pm.PreSwitchVideoSeq = consumed.LastSeq
						if consumed.StreamURL != "" {
							if vBody, vSt, _, _, vErr := r.fetchURL(ctx, consumed.StreamURL, nil, sc); vErr == nil && vSt == http.StatusOK {
								vPL := parseHLSMediaPlaylist(string(vBody))
								var nextSeg *hlsSegment
								for i := range vPL.Segments {
									if vPL.Segments[i].Sequence == consumed.LastSeq+1 {
										nextSeg = &vPL.Segments[i]
										break
									}
									if nextSeg == nil && vPL.Segments[i].Sequence > consumed.LastSeq {
										nextSeg = &vPL.Segments[i]
									}
								}
								if nextSeg != nil {
									if vSegURL, vsErr := resolveMediaURL(consumed.StreamURL, nextSeg.URI); vsErr == nil {
										if vsBody, vsSt, _, _, vsErr := r.fetchURL(ctx, vSegURL, nil, sc); vsErr == nil && vsSt == http.StatusOK && len(vsBody) > 0 {
											pm.VideoContinued = true
											pm.PostSwitchVideoSeq = nextSeg.Sequence
										}
									}
								}
							}
						}
						pm.SwitchVerified = altAudioOK && deliveryMatch && pm.VideoContinued
						res.Assertions = append(res.Assertions, benchmarkAssert{
							Check:  "separate-audio-switch",
							Passed: pm.SwitchVerified,
							Detail: fmt.Sprintf("altAudioOK=%v deliveryStatus=%d selected=%q expected=%q videoContinued=%v", altAudioOK, pm.DeliveryCheckStatus, pm.DeliveryAudioTrackID, pm.ExpectedAudioTrackID, pm.VideoContinued),
						})
					}
				} else {
					res.Notes = append(res.Notes, "combined or single-audio HLS stream served (audio switch not exercised)")
				}
			}
			res.Prepared = pm
		})
	return res
}

// sortedStatusKeys returns deterministic sorted HTTP status keys.
func sortedStatusKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
