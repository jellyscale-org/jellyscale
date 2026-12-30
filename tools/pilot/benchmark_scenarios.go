// All ten benchmark scenarios for `tools/pilot benchmark`:
// direct-play, remux, audio-convert, cpu-transcode, gpu-transcode, concurrent,
// seek, worker-loss, cold-subtitle, and prepared.
package main

import (
	"context"
	"encoding/json"
	"fmt"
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
			return discoveredTitle{}, richVersion{}, false, fmt.Sprintf("title found but requested version %q is not ready", sel.VersionID)
		}
		return discoveredTitle{}, richVersion{}, false, fmt.Sprintf("configured title %q not found in deployment library", sel.Title)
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

// videoCapForSource creates a video capability entry that accepts the version's own picture.
func videoCapForSource(v richVersion) map[string]any {
	codec := "h264"
	width, height := 3840, 2160
	maxLevel := 153
	ranges := []string{"sdr"}
	profiles := []string{"constrained-baseline", "baseline", "main", "high"}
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
			ranges = []string{"sdr", "hdr10"}
		case "hlg":
			ranges = []string{"sdr", "hlg"}
		case "dolby-vision":
			ranges = []string{"sdr", "hdr10", "dolby-vision"}
		}
	}
	entry := map[string]any{
		"codec":        codec,
		"profiles":     profiles,
		"maxLevel":     maxLevel,
		"maxWidth":     width,
		"maxHeight":    height,
		"maxFrameRate": 60,
		"interlaced":   false,
		"ranges":       ranges,
	}
	if codec == "hevc" || (v.Picture != nil && strings.ToLower(v.Picture.HDR) == "dolby-vision") {
		entry["dolbyVisionProfiles"] = []int{5, 7, 8}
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

func audioConvertDevice(v richVersion) map[string]any {
	audio := []map[string]any{{"codec": "aac", "maxChannels": 2}}
	if def, ok := v.defaultAudio(); ok && strings.EqualFold(def.Codec, "aac") && (def.Channels == nil || *def.Channels <= 2) {
		// Force conversion when source is already stereo AAC.
		audio = []map[string]any{{"codec": "ac3", "maxChannels": 2}}
	}
	return map[string]any{
		"delivery": []string{"hls"},
		"video":    []map[string]any{videoCapForSource(v)},
		"audio":    audio,
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
	}
}

func (r *benchmarkRunner) executeSingleScenario(ctx context.Context, name string, dt discoveredTitle, v richVersion, device map[string]any, startMs int64, qualityCheck bool, assertFn func(*benchmarkScenarioResult, playResponse, consumeResult)) benchmarkScenarioResult {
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

	// Capture a mid-stream resource snapshot in the background while sustaining.
	var during *resourceSnapshot
	var duringWG sync.WaitGroup
	if len(r.opt.MetricsURLs) > 0 || strings.TrimSpace(r.opt.ResourceCommand) != "" {
		duringWG.Add(1)
		go func() {
			defer duringWG.Done()
			wait := r.opt.SustainDuration / 2
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			sleepCtx(ctx, wait)
			during = r.captureResources(ctx)
		}()
	}

	consumed := r.consumePlayback(ctx, token, pb, playTime, playDur.Milliseconds(), consumeHooks{
		PaceRealtime: true,
	})
	duringWG.Wait()
	after := r.captureResources(ctx)

	res.Startup = &consumed.Startup
	res.Sustained = &consumed.Sustained
	res.Waits = &consumed.Waits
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
		res.Quality = evaluateQuality(ctx, r.opt, r.hasVMAF, dt.Name, consumed.CapturedMedia, consumed.CaptureSuffix, startSec)
	} else if len(consumed.CapturedMedia) > 0 {
		if probe, pErr := probeMediaBytes(ctx, consumed.CapturedMedia, consumed.CaptureSuffix); pErr == nil {
			res.Quality = &qualityMetrics{Probe: probe, Note: "probe only"}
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
		// Fall back to any ready title.
		dt, v, ok, why = r.selectTitle(r.opt.DirectTitle, nil)
		if !ok {
			return newScenarioResult("direct-play", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "direct-play", dt, v, directPlayDevice(v), 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, _ consumeResult) {
			isDirect := pb.Delivery == "file" && pb.How.As == "as-it-is"
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "direct-delivery",
				Passed: isDirect,
				Detail: fmt.Sprintf("delivery=%q how.as=%q (want file / as-it-is)", pb.Delivery, pb.How.As),
			})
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
	return r.executeSingleScenario(ctx, "remux", dt, v, remuxDevice(v), 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, _ consumeResult) {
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
		})
}

// 3. audio-convert (video copy + audio re-encode over HLS)
func (r *benchmarkRunner) runAudioConvert(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.AudioConvertTitle, func(_ discoveredTitle, v richVersion) bool {
		def, hasA := v.defaultAudio()
		return hasA && !strings.EqualFold(def.Codec, "aac")
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.AudioConvertTitle, func(_ discoveredTitle, v richVersion) bool {
			_, hasA := v.defaultAudio()
			return hasA
		})
		if !ok {
			return newScenarioResult("audio-convert", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "audio-convert", dt, v, audioConvertDevice(v), 0, false,
		func(res *benchmarkScenarioResult, pb playResponse, _ consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "video-copied",
				Passed: pb.How.Picture.Sent == "as-it-is",
				Detail: fmt.Sprintf("how.picture.sent=%q (want as-it-is)", pb.How.Picture.Sent),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "audio-converted",
				Passed: pb.How.Sound.Sent == "converted",
				Detail: fmt.Sprintf("how.sound.sent=%q (want converted)", pb.How.Sound.Sent),
			})
		})
}

// 4. cpu-transcode
func (r *benchmarkRunner) runCPUTranscode(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.CPUTranscodeTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && (strings.EqualFold(v.Picture.Codec, "hevc") || v.Picture.Height >= 1080)
	})
	if !ok {
		dt, v, ok, why = r.selectTitle(r.opt.CPUTranscodeTitle, nil)
		if !ok {
			return newScenarioResult("cpu-transcode", benchNotAvailable, why)
		}
	}
	return r.executeSingleScenario(ctx, "cpu-transcode", dt, v, forceReencodeDevice(v), 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "picture-reencoded",
				Passed: pb.Delivery == "hls" && pb.How.Picture.Sent == "re-encoded",
				Detail: fmt.Sprintf("delivery=%q how.picture.sent=%q (want hls / re-encoded)", pb.Delivery, pb.How.Picture.Sent),
			})
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "sustained-segments",
				Passed: consumed.Sustained.SegmentCount > 0,
				Detail: fmt.Sprintf("segments=%d deliveryRatio=%.2fx", consumed.Sustained.SegmentCount, consumed.Sustained.DeliveryRatio),
			})
		})
}

// 5. gpu-transcode (verifies qualified GPU worker via Prometheus metrics)
func (r *benchmarkRunner) runGPUTranscode(ctx context.Context) benchmarkScenarioResult {
	if len(r.opt.MetricsURLs) == 0 {
		return newScenarioResult("gpu-transcode", benchNotAvailable, "no --metrics-urls supplied to verify a qualified GPU worker")
	}
	probeSnap := r.captureResources(ctx)
	gpuOK, profiles := hasQualifiedGPU(probeSnap)
	if !gpuOK {
		return newScenarioResult("gpu-transcode", benchNotAvailable, "no qualified GPU worker detected (no jellyscale_worker_gpu_decode_profile or VAAPI encode metrics)")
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
	res := r.executeSingleScenario(ctx, "gpu-transcode", dt, v, forceReencodeDevice(v), 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, _ consumeResult) {
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "picture-reencoded",
				Passed: pb.Delivery == "hls" && pb.How.Picture.Sent == "re-encoded",
				Detail: fmt.Sprintf("delivery=%q how.picture.sent=%q", pb.Delivery, pb.How.Picture.Sent),
			})
			vaapiDelta := int64(0)
			if res.Resources != nil {
				vaapiDelta = res.Resources.VAAPIEncodeDelta
			}
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "vaapi-encode-observed",
				Passed: vaapiDelta > 0,
				Detail: fmt.Sprintf("jellyscale_transcode_jobs_hardware_total{encode=vaapi} delta=%d (profiles=%v)", vaapiDelta, profiles),
			})
		})
	if r.cpuRef != nil && res.Startup != nil && res.Sustained != nil && r.cpuRef.Startup != nil && r.cpuRef.Sustained != nil {
		cmp := &gpuCPUComparison{
			CPUFirstSegmentMs: r.cpuRef.Startup.FirstSegmentMs,
			GPUFirstSegmentMs: res.Startup.FirstSegmentMs,
			CPUDeliveryRatio:  r.cpuRef.Sustained.DeliveryRatio,
			GPUDeliveryRatio:  res.Sustained.DeliveryRatio,
			CPUKbps:           r.cpuRef.Sustained.EffectiveKbps,
			GPUKbps:           res.Sustained.EffectiveKbps,
			GPUWorkerProfiles: profiles,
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
	}
	return res
}

// 6. concurrent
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
	var allWaits []time.Duration
	var waitsMu sync.Mutex
	aggStatuses := newStatusCounter()

	var during *resourceSnapshot
	var duringWG sync.WaitGroup
	if len(r.opt.MetricsURLs) > 0 || strings.TrimSpace(r.opt.ResourceCommand) != "" {
		duringWG.Add(1)
		go func() {
			defer duringWG.Done()
			wait := r.opt.SustainDuration / 2
			if wait > 5*time.Second {
				wait = 5 * time.Second
			}
			sleepCtx(ctx, wait)
			during = r.captureResources(ctx)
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
			sr.BytesFetched = consumed.Sustained.BytesFetched
			sr.DeliveryRatio = consumed.Sustained.DeliveryRatio
			sr.Stalls = consumed.Stalls
			sr.Waits = consumed.Waits
			sr.HTTPStatuses = consumed.Statuses
			if consumed.FatalErr != nil {
				sr.Error = consumed.FatalErr.Error()
			}
			waitsMu.Lock()
			if consumed.Waits.Count > 0 {
				allWaits = append(allWaits, time.Duration(consumed.Waits.P50Ms)*time.Millisecond, time.Duration(consumed.Waits.P95Ms)*time.Millisecond, time.Duration(consumed.Waits.MaxMs)*time.Millisecond)
			}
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
	duringWG.Wait()
	after := r.captureResources(ctx)

	elapsed := time.Since(started)
	var aggBytes int64
	var totalStalls int
	var totalStallMs, maxStallMs int64
	failedStreams := 0
	for _, sr := range streamResults {
		aggBytes += sr.BytesFetched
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
	res.Streams = streamResults
	res.Sustained = &sustainedMetrics{
		ElapsedMs:      elapsed.Milliseconds(),
		BytesFetched:   aggBytes,
		AggregateBytes: aggBytes,
		AggregateKbps:  aggKbps,
		Concurrency:    n,
	}
	if len(allWaits) > 0 {
		w := computeWaitPercentiles(allWaits)
		res.Waits = &w
	}
	res.Stalls = &stallMetrics{Count: totalStalls, TotalMs: totalStallMs, MaxMs: maxStallMs}
	res.HTTPStatuses = aggStatuses.snapshot()
	res.Resources = computeResourceDelta(before, during, after)
	res.DurationMs = elapsed.Milliseconds()
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "all-streams-succeeded",
		Passed: failedStreams == 0,
		Detail: fmt.Sprintf("%d/%d concurrent streams succeeded (mode=%s, agg=%.1f kbps)", n-failedStreams, n, r.opt.ConcurrentMode, aggKbps),
	})
	r.finishAssertions(&res)
	return res
}

// 7. seek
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
	// Pattern of forward/backward seeks across the film.
	fractions := []float64{0.10, 0.50, 0.25, 0.75, 0.35, 0.60, 0.15, 0.85}
	hops := make([]seekHop, 0, r.opt.SeekCount)
	var seekLatencies []time.Duration
	aggStatuses := newStatusCounter()
	failedHops := 0
	totalStalls := 0
	var totalStallMs, maxStallMs int64

	for i := 0; i < r.opt.SeekCount; i++ {
		targetMs := int64(float64(lengthMs) * fractions[i%len(fractions)])
		hop := seekHop{TargetMs: targetMs}
		hopStart := time.Now()
		pb, playDur, status, reason, err := r.startPlayFull(ctx, token, map[string]any{
			"titleId":   dt.ID,
			"versionId": v.ID,
			"startMs":   targetMs,
			"device":    remuxDevice(v),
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
		consumed := r.consumePlayback(ctx, token, pb, hopStart, playDur.Milliseconds(), consumeHooks{
			MaxDuration:     4 * time.Second,
			MaxCaptureBytes: 512 << 10,
			SkipReport:      true,
		})
		r.endPlayback(ctx, token, pb.ID)
		hop.FirstSegMs = consumed.Startup.FirstSegmentMs
		hop.TotalMs = time.Since(hopStart).Milliseconds()
		hop.PostSeekSegs = consumed.Sustained.SegmentCount
		hop.PostSeekBytes = consumed.Sustained.BytesFetched
		hop.Stalled = consumed.Stalls.Count > 0
		totalStalls += consumed.Stalls.Count
		totalStallMs += consumed.Stalls.TotalMs
		maxStallMs = max(maxStallMs, consumed.Stalls.MaxMs)
		if consumed.FatalErr != nil {
			hop.Error = consumed.FatalErr.Error()
			failedHops++
		} else {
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

	after := r.captureResources(ctx)
	rec := &recoveryMetrics{
		Kind:     "seek",
		Survived: failedHops == 0,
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
		Check:  "seeks-succeeded",
		Passed: failedHops == 0 && len(hops) > 0,
		Detail: fmt.Sprintf("%d/%d seek hops succeeded", len(hops)-failedHops, len(hops)),
	})
	r.finishAssertions(&res)
	return res
}

// 8. worker-loss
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

	triggerKill := func() {
		killMu.Lock()
		if killRan {
			killMu.Unlock()
			return
		}
		killRan = true
		killStartedAt = time.Now()
		if len(r.opt.Logs) > 0 {
			if text, logErr := readLogs(r.opt.Logs); logErr == nil {
				if h := currentHolder(parseLogText(text), pb.ID); h.Found {
					holder = h
				}
			}
		}
		killMu.Unlock()
		go func() {
			defer close(killDone)
			err := runKillCommand(ctx, r.opt.KillCommand, holder, pb.ID)
			killMu.Lock()
			killErr = err
			killMu.Unlock()
		}()
	}

	consumed := r.consumePlayback(ctx, token, pb, playTime, playDur.Milliseconds(), consumeHooks{
		OnAfterFirstSegment: triggerKill,
		MaxDuration:         r.opt.WorkerLossWait,
		MaxCaptureBytes:     512 << 10,
	})
	if killRan {
		select {
		case <-killDone:
		case <-time.After(15 * time.Second):
		}
	}
	after := r.captureResources(ctx)

	recoveryMs := int64(0)
	if !killStartedAt.IsZero() && consumed.FatalErr == nil && (consumed.RetriedReqs > 0 || consumed.DroppedSegs > 0) {
		recoveryMs = consumed.Waits.MaxMs
	}
	rec := &recoveryMetrics{
		Kind:            "worker-loss",
		RecoveryMs:      recoveryMs,
		DroppedSegments: consumed.DroppedSegs,
		RetriedRequests: consumed.RetriedReqs,
		Survived:        consumed.FatalErr == nil && killRan,
		KillCommandRan:  killRan,
		WorkerID:        holder.Worker,
		JobID:           holder.JobID,
	}
	if killErr != nil {
		rec.KillError = killErr.Error()
	}
	res.Recovery = rec
	res.Startup = &consumed.Startup
	res.Sustained = &consumed.Sustained
	res.Waits = &consumed.Waits
	res.Stalls = &consumed.Stalls
	res.HTTPStatuses = consumed.Statuses
	res.Resources = computeResourceDelta(before, nil, after)
	res.DurationMs = time.Since(started).Milliseconds()
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "kill-command-executed",
		Passed: killRan && killErr == nil,
		Detail: fmt.Sprintf("ran=%v err=%v", killRan, killErr),
	})
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "playback-survived",
		Passed: consumed.FatalErr == nil,
		Detail: fmt.Sprintf("fatal=%v dropped=%d retried=%d recoveryMs=%d", consumed.FatalErr, consumed.DroppedSegs, consumed.RetriedReqs, recoveryMs),
	})
	r.finishAssertions(&res)
	return res
}

// 9. cold-subtitle
func (r *benchmarkRunner) runColdSubtitle(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.ColdSubtitleTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.hasSubtitle()
	})
	if !ok {
		return newScenarioResult("cold-subtitle", benchNotAvailable, why)
	}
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
		// Fall back to any linked subtitle track returned.
		for _, s := range pb.Subtitles {
			if s.Link != "" {
				subID = s.TrackID
				subLink = s.Link
				subDelivery = s.Delivery
				break
			}
		}
	}
	if subLink == "" {
		res.DurationMs = time.Since(started).Milliseconds()
		res.Status = benchNotAvailable
		res.Reason = "Play response offered no external subtitle link (webvtt or bitmap-cues)"
		return res
	}

	sc := newStatusCounter()
	sc.add(status)
	sm, pollErr := r.pollSubtitle(ctx, subID, subDelivery, subLink, r.opt.SubtitleTimeout, sc)
	after := r.captureResources(ctx)
	res.Subtitle = &sm
	res.HTTPStatuses = sc.snapshot()
	res.Resources = computeResourceDelta(before, nil, after)
	res.DurationMs = time.Since(started).Milliseconds()
	if sm.CacheState == "warm-cache" {
		res.Notes = append(res.Notes, "subtitle served immediately from warm cache (no 503 subtitle-preparing observed)")
	} else if sm.CacheState == "cold" {
		res.Notes = append(res.Notes, fmt.Sprintf("cold extraction observed (%d subtitle-preparing poll(s))", sm.SubtitlePreparing))
	}
	res.Assertions = append(res.Assertions, benchmarkAssert{
		Check:  "subtitle-ready",
		Passed: pollErr == nil,
		Detail: fmt.Sprintf("cache=%s first=%dms ready=%dms retries=%d err=%v", sm.CacheState, sm.FirstResponseMs, sm.TimeToReadyMs, sm.Retries, pollErr),
	})
	r.finishAssertions(&res)
	return res
}

// 10. prepared (including separate-audio track switch verification when supported)
func (r *benchmarkRunner) runPrepared(ctx context.Context) benchmarkScenarioResult {
	dt, v, ok, why := r.selectTitle(r.opt.PreparedTitle, func(_ discoveredTitle, v richVersion) bool {
		return v.Picture != nil && v.Picture.Height >= 1080 || (v.Picture != nil && v.audioCount() >= 2)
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

	res := r.executeSingleScenario(ctx, "prepared", dt, v, device, 0, true,
		func(res *benchmarkScenarioResult, pb playResponse, consumed consumeResult) {
			pm := &preparedMetrics{
				SeparateAudio:      res.Playback != nil && res.Playback.SeparateAudio,
				InitialRenditionID: consumed.ActiveAudioID,
			}
			res.Assertions = append(res.Assertions, benchmarkAssert{
				Check:  "hls-delivered",
				Passed: pb.Delivery == "hls",
				Detail: fmt.Sprintf("delivery=%q renditionId=%q", pb.Delivery, pb.RenditionID),
			})

			// If separate-stream audio offers multiple renditions, verify switching.
			if consumed.Multivariant != nil && len(consumed.Multivariant.Audio) >= 2 && consumed.PlaylistURL != "" {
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
					sc := newStatusCounter()
					altURL, uErr := resolveMediaURL(consumed.PlaylistURL, alternate.URI)
					if uErr == nil {
						plBody, plStatus, _, _, plErr := r.fetchURL(ctx, altURL, nil, sc)
						if plErr == nil && plStatus == http.StatusOK {
							pl := parseHLSMediaPlaylist(string(plBody))
							if len(pl.Segments) > 0 {
								segURL, sErr := resolveMediaURL(altURL, pl.Segments[0].URI)
								if sErr == nil {
									segBody, segStatus, _, segLat, segErr := r.fetchURL(ctx, segURL, nil, sc)
									if segErr == nil && segStatus == http.StatusOK {
										pm.SwitchedSegmentBytes = int64(len(segBody))
										pm.SwitchedSegmentLatency = segLat.Milliseconds()
										pm.SwitchVerified = true
									}
								}
							}
						}
					}
					// Report the switched hlsRenditionId and inspect getPlaybackDelivery.
					token := r.tokenFor(0)
					_, _ = r.api.Send(ctx, http.MethodPost, "/api/"+apiVersion(r.api)+"/playbacks/"+pb.ID+"/reports", token, map[string]any{
						"positionMs":     pb.StreamStartMs + 2000,
						"paused":         false,
						"hlsRenditionId": alternate.StableRenditionID,
					})
					if delGot, delErr := r.api.Send(ctx, http.MethodGet, "/api/"+apiVersion(r.api)+"/playbacks/"+pb.ID+"/delivery", token, nil); delErr == nil {
						pm.DeliveryCheckStatus = delGot.Status
						if delGot.Status == http.StatusOK {
							var del struct {
								SelectedAudio *string `json:"selectedAudioTrackId"`
							}
							if json.Unmarshal(delGot.Body, &del) == nil && del.SelectedAudio != nil {
								pm.DeliveryAudioTrackID = *del.SelectedAudio
							}
						}
					}
					res.Assertions = append(res.Assertions, benchmarkAssert{
						Check:  "separate-audio-switch",
						Passed: pm.SwitchVerified,
						Detail: fmt.Sprintf("switched to %s bytes=%d latency=%dms deliveryStatus=%d", pm.SwitchedRenditionID, pm.SwitchedSegmentBytes, pm.SwitchedSegmentLatency, pm.DeliveryCheckStatus),
					})
				} else {
					res.Notes = append(res.Notes, "single audio rendition in multivariant playlist; audio switch not exercised")
				}
			} else {
				res.Notes = append(res.Notes, "combined HLS stream served (separate-audio switch not applicable for this title/version)")
			}
			res.Prepared = pm
		})
	return res
}

// Helper: keep deterministic sorting on status keys if needed elsewhere.
func sortedStatusKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
