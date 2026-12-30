package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBenchmarkOptionsValidationAndSelectors(t *testing.T) {
	outDir := t.TempDir()
	tok := filepath.Join(outDir, "tv.token")

	opt := benchmarkOptions{
		Target:    "http://127.0.0.1:8420",
		TokenFile: tok,
		Out:       outDir,
	}
	opt.defaults()
	if len(opt.Scenarios) != 10 {
		t.Fatalf("default scenarios = %d, want 10", len(opt.Scenarios))
	}
	if err := opt.validate(); err != nil {
		t.Fatalf("valid benchmarkOptions rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*benchmarkOptions)
	}{
		{"missing-target", func(o *benchmarkOptions) { o.Target = "" }},
		{"bad-target-url", func(o *benchmarkOptions) { o.Target = "not-a-url" }},
		{"missing-token", func(o *benchmarkOptions) { o.TokenFile = "" }},
		{"token-in-repo", func(o *benchmarkOptions) { o.TokenFile = "tv.token" }},
		{"out-in-repo", func(o *benchmarkOptions) { o.Out = "bench-out" }},
		{"unknown-scenario", func(o *benchmarkOptions) { o.Scenarios = []string{"direct-play", "bogus"} }},
		{"zero-concurrency", func(o *benchmarkOptions) { o.Concurrency = 0 }},
		{"over-device-concurrency", func(o *benchmarkOptions) { o.Concurrency = 9 }},
		{"bad-concurrent-mode", func(o *benchmarkOptions) { o.ConcurrentMode = "invalid" }},
		{"zero-sustain", func(o *benchmarkOptions) { o.SustainDuration = 0 }},
		{"one-segment-min", func(o *benchmarkOptions) { o.MinSegments = 1 }},
		{"bad-seek-mode", func(o *benchmarkOptions) { o.SeekModes = []string{"bogus"} }},
		{"zero-retries", func(o *benchmarkOptions) { o.MaxRetries = 0 }},
		{"bad-metrics-url", func(o *benchmarkOptions) { o.MetricsURLs = []string{"ftp://bench.example.test/metrics"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copyOpt := opt
			tc.mutate(&copyOpt)
			if err := copyOpt.validate(); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	sel := parseTitleSelector("Meridian@ver-2")
	if sel.Title != "Meridian" || sel.VersionID != "ver-2" {
		t.Fatalf("parseTitleSelector = %+v, want Meridian/ver-2", sel)
	}
	selNoVer := parseTitleSelector("Oakhaven")
	if selNoVer.Title != "Oakhaven" || selNoVer.VersionID != "" {
		t.Fatalf("parseTitleSelector = %+v, want Oakhaven/empty", selNoVer)
	}
	sm, err := parseSourceMap("Meridian=/media/m.mkv,Oakhaven=o.mp4")
	if err != nil {
		t.Fatalf("parseSourceMap failed: %v", err)
	}
	if sm["Meridian"] != "/media/m.mkv" || sm["Oakhaven"] != "o.mp4" {
		t.Fatalf("unexpected source map: %+v", sm)
	}
	if _, err := parseSourceMap("missing-equals"); err == nil {
		t.Fatalf("expected error for malformed source map")
	}
}

func TestWaitPercentilesAndPlaybackBuffer(t *testing.T) {
	samples := make([]time.Duration, 0, 100)
	for i := 1; i <= 100; i++ {
		samples = append(samples, time.Duration(i*10)*time.Millisecond)
	}
	wp := computeWaitPercentiles(samples)
	if wp.Count != 100 || wp.P50Ms != 500 || wp.P95Ms != 950 || wp.P99Ms != 990 || wp.MaxMs != 1000 {
		t.Fatalf("unexpected percentiles: %+v", wp)
	}

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	buf := newPlaybackBuffer(4.0)
	// Before first segment arrives, clock must not stall.
	buf.advance(t0.Add(2 * time.Second))
	if buf.stallMetrics().Count != 0 {
		t.Fatalf("expected 0 stalls before first media, got %+v", buf.stallMetrics())
	}
	// First 2s segment arrives -> playback begins at t0+2s.
	buf.addMedia(2.0, t0.Add(2*time.Second))
	if buf.aheadSec() != 2.0 {
		t.Fatalf("ahead = %v, want 2.0", buf.aheadSec())
	}
	// Add 2s more instantly -> buffer hits cap (4s), backpressure pauses fetch.
	buf.addMedia(2.0, t0.Add(2*time.Second))
	if !buf.shouldPauseFetch() {
		t.Fatalf("expected shouldPauseFetch at capSec=4.0, ahead=%v", buf.aheadSec())
	}
	// Advance 5s -> consumes 4s and opens a single 1s stall (not double-counted).
	buf.advance(t0.Add(7 * time.Second))
	buf.advance(t0.Add(8 * time.Second))
	if buf.stallMetrics().Count != 1 {
		t.Fatalf("expected 1 open stall across consecutive ticks, got %+v", buf.stallMetrics())
	}
	// Deliver new segment at t0+9s -> closes stall at 3000ms.
	buf.addMedia(2.0, t0.Add(9*time.Second))
	sm := buf.stallMetrics()
	if sm.Count != 1 || sm.TotalMs != 3000 || sm.MaxMs != 3000 {
		t.Fatalf("unexpected stall metrics: %+v", sm)
	}
	if buf.downloadedSec != 6.0 || buf.consumedSec != 4.0 {
		t.Fatalf("downloaded/consumed = %v/%v, want 6.0/4.0", buf.downloadedSec, buf.consumedSec)
	}
}

func TestHLSPlaylistParsersIncludingStartOffset(t *testing.T) {
	master := `#EXTM3U
#EXT-X-START:TIME-OFFSET=24.5
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-aac",NAME="English",LANGUAGE="eng",STABLE-RENDITION-ID="trk.0.aac",DEFAULT=YES,AUTOSELECT=YES,URI="a0/index.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-aac",NAME="Spanish",LANGUAGE="spa",STABLE-RENDITION-ID="trk.1.aac",DEFAULT=NO,AUTOSELECT=YES,URI="a1/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,AUDIO="audio-aac"
v/index.m3u8
`
	mv := parseHLSMultivariant(master)
	if mv.VideoURI != "v/index.m3u8" || !mv.HasStartOffset || mv.StartOffsetSec != 24.5 {
		t.Fatalf("unexpected multivariant: %+v", mv)
	}
	if len(mv.Audio) != 2 || mv.Audio[0].StableRenditionID != "trk.0.aac" || !mv.Audio[0].Default || mv.Audio[1].URI != "a1/index.m3u8" {
		t.Fatalf("unexpected audio renditions: %+v", mv.Audio)
	}

	media := `#EXTM3U
#EXT-X-START:TIME-OFFSET=12.0
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:10
#EXT-X-MAP:URI="init.mp4"
#EXTINF:4.000,
seg10.mp4
#EXTINF:3.500,
seg11.mp4
#EXT-X-ENDLIST
`
	pl := parseHLSMediaPlaylist(media)
	if pl.TargetDuration != 4 || pl.MediaSequence != 10 || pl.MapURI != "init.mp4" || !pl.EndList || !pl.HasStartOffset || pl.StartOffsetSec != 12.0 {
		t.Fatalf("unexpected playlist header: %+v", pl)
	}
	if len(pl.Segments) != 2 || pl.Segments[0].Sequence != 10 || pl.Segments[1].Sequence != 11 || pl.Segments[1].Duration != 3.5 {
		t.Fatalf("unexpected segments: %+v", pl.Segments)
	}

	if s, e, total, ok := parseContentRange("bytes 1024-2047/100000"); !ok || s != 1024 || e != 2047 || total != 100000 {
		t.Fatalf("unexpected parseContentRange: %d %d %d %v", s, e, total, ok)
	}
}

func TestQualityOutputParsersHDRCheckAndAlignment(t *testing.T) {
	probeJSON := `{
		"format": {"bit_rate": "5200000", "duration": "10.0"},
		"streams": [
			{"codec_type": "audio", "codec_name": "aac"},
			{
				"codec_type": "video",
				"codec_name": "hevc",
				"profile": "Main 10",
				"width": 3840,
				"height": 2160,
				"pix_fmt": "yuv420p10le",
				"color_space": "bt2020nc",
				"color_transfer": "smpte2084",
				"color_primaries": "bt2020",
				"bit_rate": "4800000",
				"duration": "10.0"
			}
		]
	}`
	info, err := parseFFProbeOutput([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseFFProbeOutput failed: %v", err)
	}
	if info.Codec != "hevc" || info.BitDepth != 10 || info.ColorTransfer != "smpte2084" {
		t.Fatalf("unexpected probe info: %+v", info)
	}
	hdrOK := evaluateHDRPreservation(info, "hdr10")
	if !hdrOK.Passed || hdrOK.ActualRange != "hdr10" {
		t.Fatalf("expected HDR10 preservation pass, got %+v", hdrOK)
	}
	hdrBad := evaluateHDRPreservation(info, "sdr")
	if hdrBad.Passed || len(hdrBad.Mismatches) == 0 {
		t.Fatalf("expected HDR-claimed-as-SDR mismatch failure, got %+v", hdrBad)
	}
	sdrProbe := &mediaProbeInfo{Codec: "h264", BitDepth: 8, ColorTransfer: "bt709", ColorPrimaries: "bt709", ColorSpace: "bt709"}
	if chk := evaluateHDRPreservation(sdrProbe, "hdr10"); chk.Passed || len(chk.Mismatches) < 3 {
		t.Fatalf("expected SDR-claimed-as-HDR10 mismatch failure, got %+v", chk)
	}

	if err := validateFrameAlignment(24, 24, 2); err != nil {
		t.Fatalf("matching frame counts rejected: %v", err)
	}
	if err := validateFrameAlignment(24, 1, 2); err == nil {
		t.Fatalf("expected degenerate 1-frame mismatch rejected")
	}
	if err := validateFrameAlignment(100, 80, 2); err == nil {
		t.Fatalf("expected large frame mismatch rejected")
	}

	ssimText := "[Parsed_ssim_0 @ 0x1] SSIM Y:0.985123 (18.27) U:0.992000 V:0.993000 All:0.987654 (19.09)\n"
	if ssim, ok := parseSSIMOutput(ssimText); !ok || ssim < 0.987 || ssim > 0.988 {
		t.Fatalf("parseSSIMOutput = %v, %v", ssim, ok)
	}
	psnrText := "[Parsed_psnr_1 @ 0x2] PSNR y:42.10 u:45.20 v:46.10 average:43.25 min:40.00 max:48.00\n"
	if psnr, ok := parsePSNROutput(psnrText); !ok || psnr < 43.2 || psnr > 43.3 {
		t.Fatalf("parsePSNROutput = %v, %v", psnr, ok)
	}
	if psnrInf, ok := parsePSNROutput("PSNR average:inf\n"); !ok || psnrInf != 100.0 {
		t.Fatalf("parsePSNROutput(inf) = %v, %v", psnrInf, ok)
	}
	vmafJSON := `{"pooled_metrics":{"vmaf":{"mean":93.45}}}`
	if vmaf, ok := parseVMAFOutput(vmafJSON); !ok || vmaf < 93.4 || vmaf > 93.5 {
		t.Fatalf("parseVMAFOutput(json) = %v, %v", vmaf, ok)
	}
	vmafText := "[Parsed_libvmaf_2 @ 0x3] VMAF score: 91.280000\n"
	if vmaf, ok := parseVMAFOutput(vmafText); !ok || vmaf < 91.2 || vmaf > 91.3 {
		t.Fatalf("parseVMAFOutput(text) = %v, %v", vmaf, ok)
	}
}

func TestPrometheusParserRejectsNaNInfAndTracksDeltas(t *testing.T) {
	if _, ok := parsePromLine("some_metric NaN"); ok {
		t.Fatalf("expected NaN rejected")
	}
	if _, ok := parsePromLine("some_metric +Inf"); ok {
		t.Fatalf("expected +Inf rejected")
	}
	if _, ok := parsePromLine(`some_metric{k="v"} -Inf`); ok {
		t.Fatalf("expected -Inf rejected")
	}

	beforeText := `
process_cpu_seconds_total 12.5
process_resident_memory_bytes 268435456
jellyscale_transcode_store_bytes 104857600
jellyscale_transcode_queue_depth 0
jellyscale_transcode_jobs_running{kind="reencode"} 0
jellyscale_segment_stalls_total{kind="reencode"} 1
jellyscale_play_refusals_total{reason="machines-busy",cause="workers_busy"} 2
jellyscale_segment_requests_refused_total{reason="busy"} 0
jellyscale_worker_gpu_decode_profile{profile="hevc10"} 1
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="vaapi",encode="vaapi"} 0
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="cpu",encode="cpu"} 1
jellyscale_subtitle_delivery_total{kind="webvtt",readiness="cold"} 2
`
	b := &resourceSnapshot{Endpoints: []endpointMetrics{summarizeEndpointMetrics("endpoint-1", parsePrometheusText(beforeText))}}
	// Decode-only profile with encode counter 0 must NOT qualify as GPU encode.
	if gpuOK, profiles := hasQualifiedGPU(b, false); gpuOK || len(profiles) != 1 || profiles[0] != "hevc10" {
		t.Fatalf("decode-only profile must not qualify GPU encode: ok=%v profiles=%v", gpuOK, profiles)
	}
	// Explicit operator declaration qualifies encode while still reporting decode profile.
	if gpuOK, _ := hasQualifiedGPU(b, true); !gpuOK {
		t.Fatalf("expected operator-declared GPU encode capability to qualify")
	}

	afterText := `
process_cpu_seconds_total 19.0
process_resident_memory_bytes 402653184
jellyscale_transcode_store_bytes 115343360
jellyscale_transcode_jobs_running{kind="reencode"} 0
jellyscale_segment_stalls_total{kind="reencode"} 3
jellyscale_play_refusals_total{reason="machines-busy",cause="workers_busy"} 3
jellyscale_segment_requests_refused_total{reason="busy"} 1
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="vaapi",encode="vaapi"} 2
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="cpu",encode="cpu"} 3
jellyscale_subtitle_delivery_total{kind="webvtt",readiness="cold"} 3
jellyscale_worker_draining 1
`
	a := &resourceSnapshot{Endpoints: []endpointMetrics{summarizeEndpointMetrics("endpoint-1", parsePrometheusText(afterText))}}
	delta := computeResourceDelta(b, nil, a)
	if delta.CPUSecondsDelta != 6.5 || delta.VAAPIEncodeDelta != 2 || delta.CPUEncodeDelta != 2 {
		t.Fatalf("unexpected deltas: cpu=%v vaapi=%d cpuEnc=%d", delta.CPUSecondsDelta, delta.VAAPIEncodeDelta, delta.CPUEncodeDelta)
	}
	if delta.SubtitleColdDelta != 1 || !delta.DrainingObserved {
		t.Fatalf("expected subtitleColdDelta=1 and drainingObserved=true, got %+v", delta)
	}
}

func TestBenchmarkAllScenariosEndToEndAgainstMockServer(t *testing.T) {
	var gpuEncodeMode atomic.Bool
	var cpuEncCount atomic.Int64
	var vaapiEncCount atomic.Int64
	var subPollCount atomic.Int32
	var segFailOnce atomic.Bool
	var workerDraining atomic.Bool
	var pbCounter atomic.Int64
	var failPBID atomic.Value
	failPBID.Store("")
	var activeReencodeBefore atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"jellyscale","versions":["v1"]}`))
	})
	mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(servedContract))
	})
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"user-1"}`))
	})
	mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Meridian"}],"next":null}`))
	})
	mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"versions": [{
				"id": "v-1",
				"state": "ready",
				"lengthMs": 120000,
				"picture": {"codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10"},
				"tracks": [
					{"id": "trk.0", "kind": "audio", "codec": "eac3", "language": "eng", "channels": 6, "default": true},
					{"id": "trk.1", "kind": "audio", "codec": "aac", "language": "spa", "channels": 2, "default": false},
					{"id": "trk.2", "kind": "subtitle", "codec": "subrip", "language": "eng", "text": true, "beside": false}
				]
			}]
		}`))
	})
	mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TitleID         string         `json:"titleId"`
			VersionID       string         `json:"versionId"`
			StartMs         int64          `json:"startMs"`
			AudioTrackID    string         `json:"audioTrackId"`
			SubtitleTrackID string         `json:"subtitleTrackId"`
			Device          map[string]any `json:"device"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		id := fmt.Sprintf("pb-%d", pbCounter.Add(1))
		delivJSON, _ := json.Marshal(req.Device["delivery"])
		hasFile := strings.Contains(string(delivJSON), `"file"`)
		hasSepAudio := false
		if hlsMap, ok := req.Device["hls"].(map[string]any); ok {
			if sa, ok := hlsMap["separateAudio"].(bool); ok && sa {
				hasSepAudio = true
			}
		}
		audioJSON, _ := json.Marshal(req.Device["audio"])
		videoJSON, _ := json.Marshal(req.Device["video"])
		supportsHEVC := strings.Contains(string(videoJSON), `"hevc"`)
		supportsEAC3 := strings.Contains(string(audioJSON), `"eac3"`)

		var resp map[string]any
		switch {
		case req.SubtitleTrackID != "":
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "original",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "as-it-is", "codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10", "shown": "hdr10", "rangePreservation": "full-preservation"},
					"sound":   map[string]any{"sent": "as-it-is", "codec": "eac3", "channels": 6},
					"why":     []string{},
				},
				"subtitles": []map[string]any{
					{"trackId": req.SubtitleTrackID, "delivery": "webvtt", "link": "/api/stream/v1/playbacks/" + id + "/subtitles/selected.vtt"},
				},
			}
		case hasFile && supportsHEVC && supportsEAC3:
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "file", "link": "/api/stream/v1/playbacks/" + id + "/movie.mp4",
				"lengthMs": 120000, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "original",
				"how": map[string]any{
					"as":      "as-it-is",
					"picture": map[string]any{"sent": "as-it-is", "codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10", "shown": "hdr10", "rangePreservation": "full-preservation"},
					"sound":   map[string]any{"sent": "as-it-is", "codec": "eac3", "channels": 6},
					"why":     []string{},
				},
			}
		case hasSepAudio:
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/sep-main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "prepared-1080p",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "re-encoded", "codec": "h264", "width": 1920, "height": 1080, "hdr": "hdr10", "shown": "sdr", "rangePreservation": "range-conversion"},
					"sound":   map[string]any{"sent": "as-it-is", "codec": "eac3", "channels": 6},
					"why":     []string{"fewer-lines", "standard-range"},
				},
				"audio": []map[string]any{
					{"trackId": "trk.0", "delivery": "separate-stream", "hlsRenditions": []map[string]any{{"hlsRenditionId": "trk.0.eac3", "groupId": "audio-eac3", "name": "English", "codec": "eac3", "channels": 6}}},
					{"trackId": "trk.1", "delivery": "separate-stream", "hlsRenditions": []map[string]any{{"hlsRenditionId": "trk.1.aac", "groupId": "audio-aac", "name": "Spanish", "codec": "aac", "channels": 2}}},
				},
			}
		case supportsHEVC && supportsEAC3:
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "original",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "as-it-is", "codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10", "shown": "hdr10", "rangePreservation": "full-preservation"},
					"sound":   map[string]any{"sent": "as-it-is", "codec": "eac3", "channels": 6},
					"why":     []string{"container-not-played"},
				},
			}
		case supportsHEVC && !supportsEAC3:
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "original",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "as-it-is", "codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10", "shown": "hdr10", "rangePreservation": "full-preservation"},
					"sound":   map[string]any{"sent": "converted", "codec": "aac", "channels": 2},
					"why":     []string{"sound-not-played"},
				},
			}
		default:
			if gpuEncodeMode.Load() {
				vaapiEncCount.Add(1)
			} else {
				cpuEncCount.Add(1)
			}
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "startMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "re-encoded-1920x1080",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "re-encoded", "codec": "h264", "width": 1920, "height": 1080, "hdr": "hdr10", "shown": "sdr", "rangePreservation": "range-conversion"},
					"sound":   map[string]any{"sent": "converted", "codec": "aac", "channels": 2},
					"why":     []string{"picture-not-played", "standard-range"},
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/reports"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/delivery"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"revision":1,"versionId":"v-1","selectedAudioTrackId":"trk.1","selectedSubtitleTrackId":null}`))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/api/stream/v1/playbacks/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/movie.mp4"):
			// 480 MiB over 120s = 4 MiB/s (32 Mbps 4K remux), so 1 MiB chunks = 0.25s each.
			const totalSize int64 = 480 * 1024 * 1024
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", totalSize))
				w.WriteHeader(http.StatusOK)
				return
			}
			var start, end int64
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				fmt.Sscanf(strings.TrimPrefix(rng, "bytes="), "%d-%d", &start, &end)
			}
			chunkLen := int64(1 << 20)
			if end >= start && end-start+1 < chunkLen {
				chunkLen = end - start + 1
			}
			if start+chunkLen > totalSize {
				chunkLen = totalSize - start
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+chunkLen-1, totalSize))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, chunkLen))
		case strings.HasSuffix(p, "/sep-main.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",STABLE-RENDITION-ID=\"trk.0.eac3\",DEFAULT=YES,URI=\"a0/index.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Spanish\",STABLE-RENDITION-ID=\"trk.1.aac\",DEFAULT=NO,URI=\"a1/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv/index.m3u8\n"))
		case strings.HasSuffix(p, "/main.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv/index.m3u8\n"))
		case strings.HasSuffix(p, "/index.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXTINF:0.2,\nseg2.mp4\n#EXTINF:0.2,\nseg3.mp4\n#EXTINF:0.2,\nseg4.mp4\n#EXTINF:0.2,\nseg5.mp4\n#EXT-X-ENDLIST\n"))
		case strings.HasSuffix(p, "/init.mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("init-bytes"))
		case strings.HasSuffix(p, "/seg1.mp4") && failPBID.Load().(string) != "" && strings.Contains(p, "/"+failPBID.Load().(string)+"/") && segFailOnce.CompareAndSwap(true, false):
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"reason":"unavailable","action":"retry"}`))
		case strings.HasSuffix(p, ".mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(make([]byte, 16*1024))
		case strings.HasSuffix(p, "/subtitles/selected.vtt"):
			if subPollCount.Add(1) <= 1 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"reason":"subtitle-preparing","action":"retry"}`))
				return
			}
			w.Header().Set("Content-Type", "text/vtt")
			_, _ = w.Write([]byte("WEBVTT\n\n00:00.500 --> 00:02.000\nSample dialogue.\n\n00:03.000 --> 00:05.000\nSecond line.\n"))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		fmt.Fprintf(&b, "process_cpu_seconds_total 4.5\n")
		fmt.Fprintf(&b, "process_resident_memory_bytes 104857600\n")
		fmt.Fprintf(&b, "jellyscale_transcode_jobs_running{kind=\"reencode\"} %d\n", activeReencodeBefore.Load())
		fmt.Fprintf(&b, "jellyscale_transcode_store_bytes 2097152\n")
		fmt.Fprintf(&b, "jellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"cpu\",encode=\"cpu\"} %d\n", cpuEncCount.Load())
		fmt.Fprintf(&b, "jellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"vaapi\",encode=\"vaapi\"} %d\n", vaapiEncCount.Load())
		if gpuEncodeMode.Load() {
			fmt.Fprintf(&b, "jellyscale_worker_gpu_decode_profile{profile=\"hevc10\"} 1\n")
		}
		if workerDraining.Load() {
			fmt.Fprintf(&b, "jellyscale_worker_draining 1\n")
		}
		_, _ = w.Write([]byte(b.String()))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	outDir := t.TempDir()
	tokPath := filepath.Join(outDir, "tv.token")
	if err := os.WriteFile(tokPath, []byte("mock-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pass 1: full suite without GPU encode capability or kill command.
	// Expect gpu-transcode=not-available, worker-loss=skipped, remaining 8=pass.
	opt1 := benchmarkOptions{
		Target:             srv.URL,
		TokenFile:          tokPath,
		Out:                filepath.Join(outDir, "no-gpu"),
		SustainDuration:    400 * time.Millisecond,
		MinSustainDuration: 100 * time.Millisecond,
		MinSegments:        2,
		MinDeliveryRatio:   0.5,
		BufferSeconds:      0.5,
		SeekCount:          2,
		SeekModes:          []string{"direct-play", "remux", "cpu-transcode", "prepared"},
		Concurrency:        3,
		ConcurrentMode:     "mixed",
		SubtitleTimeout:    5 * time.Second,
		MetricsURLs:        []string{srv.URL + "/metrics"},
	}
	if err := runBenchmark(context.Background(), opt1); err != nil {
		t.Fatalf("runBenchmark (no gpu) failed: %v", err)
	}
	var rep1 benchmarkReport
	raw1, err := os.ReadFile(filepath.Join(opt1.Out, "benchmark.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw1, &rep1); err != nil {
		t.Fatal(err)
	}
	if rep1.Summary.Total != 10 || rep1.Summary.Passed != 8 || rep1.Summary.NotAvailable != 1 || rep1.Summary.Skipped != 1 || rep1.Summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", rep1.Summary)
	}
	if strings.Contains(string(raw1), "Meridian") {
		t.Errorf("benchmark.json leaked raw title name")
	}
	byName := map[string]benchmarkScenarioResult{}
	for _, s := range rep1.Scenarios {
		byName[s.Name] = s
	}
	if byName["gpu-transcode"].Status != benchNotAvailable {
		t.Errorf("gpu-transcode status = %s, want not-available", byName["gpu-transcode"].Status)
	}
	if byName["worker-loss"].Status != benchSkipped {
		t.Errorf("worker-loss status = %s, want skipped", byName["worker-loss"].Status)
	}
	if byName["cold-subtitle"].Subtitle == nil || byName["cold-subtitle"].Subtitle.CacheState != "cold" || byName["cold-subtitle"].Subtitle.CueCount != 2 {
		t.Errorf("unexpected cold-subtitle metrics: %+v", byName["cold-subtitle"].Subtitle)
	}
	if byName["prepared"].Prepared == nil || !byName["prepared"].Prepared.SwitchVerified || !byName["prepared"].Prepared.VideoContinued || !byName["prepared"].Prepared.NoNewVideoEncode {
		t.Errorf("unexpected prepared metrics: %+v", byName["prepared"].Prepared)
	}

	// Pass 2: clean CPU baseline, then GPU transcode with --gpu-encode-capable, then worker-loss with disruption + continuation past pre-kill buffer.
	killMarker := filepath.Join(outDir, "killed.txt")
	opt2CPU := benchmarkOptions{
		Target:             srv.URL,
		TokenFile:          tokPath,
		Out:                filepath.Join(outDir, "cpu-only"),
		Scenarios:          []string{"cpu-transcode"},
		SustainDuration:    300 * time.Millisecond,
		MinSustainDuration: 50 * time.Millisecond,
		MinSegments:        2,
		MinDeliveryRatio:   0.5,
		BufferSeconds:      0.5,
		MetricsURLs:        []string{srv.URL + "/metrics"},
	}
	if err := runBenchmark(context.Background(), opt2CPU); err != nil {
		t.Fatalf("clean cpu-transcode failed: %v", err)
	}

	gpuEncodeMode.Store(true)
	segFailOnce.Store(true)
	workerDraining.Store(false)
	failPBID.Store(fmt.Sprintf("pb-%d", pbCounter.Load()+2))
	// Simulate worker draining signal emitted when kill command executes.
	mux.HandleFunc("/__mock_drain", func(w http.ResponseWriter, _ *http.Request) {
		workerDraining.Store(true)
		w.WriteHeader(http.StatusOK)
	})
	opt2 := benchmarkOptions{
		Target:             srv.URL,
		TokenFile:          tokPath,
		Out:                filepath.Join(outDir, "with-gpu"),
		Scenarios:          []string{"gpu-transcode", "worker-loss"},
		GPUEncodeCapable:   true,
		SustainDuration:    300 * time.Millisecond,
		MinSustainDuration: 50 * time.Millisecond,
		MinSegments:        2,
		MinDeliveryRatio:   0.5,
		BufferSeconds:      0.5,
		WorkerLossWait:     3 * time.Second,
		MaxRecoveryMs:      5000,
		KillCommand:        fmt.Sprintf("printf '%%s' \"$PILOT_PLAYBACK\" > %s && curl -sf %s/__mock_drain > /dev/null", killMarker, srv.URL),
		MetricsURLs:        []string{srv.URL + "/metrics"},
	}
	if err := runBenchmark(context.Background(), opt2); err != nil {
		t.Fatalf("runBenchmark (with gpu + worker-loss) failed: %v", err)
	}
	var rep2 benchmarkReport
	raw2, err := os.ReadFile(filepath.Join(opt2.Out, "benchmark.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw2, &rep2); err != nil {
		t.Fatal(err)
	}
	if rep2.Summary.Passed != 2 || rep2.Summary.Failed != 0 {
		t.Fatalf("unexpected pass 2 summary: %+v", rep2.Summary)
	}
	rec := rep2.Scenarios[1].Recovery
	if !rec.Survived || !rec.DisruptionObserved || !rec.BeyondPreKillBuffer || rec.RetriedRequests < 1 {
		t.Fatalf("expected verified worker-loss recovery, got %+v", rec)
	}
}

func TestNegativeScenariosNeverFalsePass(t *testing.T) {
	var mode atomic.Value
	mode.Store("cpu-contaminated")
	var vaapiEnc atomic.Int64
	var cpuEnc atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"versions":["v1"]}`))
	})
	mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(servedContract))
	})
	mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"u1"}`))
	})
	mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Caldera"}],"next":null}`))
	})
	mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true},{"id":"trk.2","kind":"subtitle","codec":"subrip","text":true},{"id":"trk.3","kind":"subtitle","codec":"subrip","text":true}]}]}`))
	})
	mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
		m := mode.Load().(string)
		switch m {
		case "cpu-contaminated":
			vaapiEnc.Add(1) // Contaminate CPU baseline with GPU encode!
		case "prepared-reencode":
			cpuEnc.Add(1) // Contaminate prepared reuse with new CPU encode!
		case "gpu-cpu-fallback":
			cpuEnc.Add(1) // GPU silently fell back to CPU encode!
		}
		if m == "sub-substitute" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"how":{"as":"converted","picture":{"sent":"as-it-is"},"sound":{"sent":"as-it-is"}},"subtitles":[{"trackId":"trk.3","delivery":"webvtt","link":"/s/other.vtt"}]}`))
			return
		}
		if m == "prepared-remux" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"renditionId":"original","how":{"as":"converted","picture":{"sent":"as-it-is","codec":"h264","width":1920,"height":1080,"shown":"sdr"},"sound":{"sent":"as-it-is","codec":"aac","channels":2}}}`))
			return
		}
		if m == "prepared-broken-a0" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/broken-a0.m3u8","lengthMs":120000,"renditionId":"prepared-1080p","how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1920,"height":1080,"shown":"sdr"},"sound":{"sent":"as-it-is","codec":"aac","channels":2}},"audio":[{"trackId":"trk.0","delivery":"separate-stream","hlsRenditions":[{"hlsRenditionId":"trk.0.aac","groupId":"a","name":"English","codec":"aac","channels":2}]}]}`))
			return
		}
		startMs := 0
		if m == "wrong-seek" {
			startMs = 99999 // Wildly off from requested target!
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"streamStartMs":%d,"startMs":%d,"how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1280,"height":720,"shown":"sdr"},"sound":{"sent":"converted","codec":"aac","channels":2}}}`, startMs, startMs)
	})
	mux.HandleFunc("/s/broken-a0.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",STABLE-RENDITION-ID=\"trk.0.aac\",DEFAULT=YES,URI=\"a0/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nmain.m3u8\n"))
	})
	mux.HandleFunc("/s/a0/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/s/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		m := mode.Load().(string)
		switch m {
		case "one-seg", "worker-no-disrupt-short":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.mp4\n#EXT-X-ENDLIST\n"))
		default:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.mp4\n#EXTINF:2.0,\nseg1.mp4\n#EXTINF:2.0,\nseg2.mp4\n#EXT-X-ENDLIST\n"))
		}
	})
	mux.HandleFunc("/s/seg1.mp4", func(w http.ResponseWriter, _ *http.Request) {
		if mode.Load().(string) == "seg-perm-503" {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"reason":"unavailable","action":"retry"}`))
			return
		}
		_, _ = w.Write([]byte("seg1"))
	})
	mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("seg"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "jellyscale_transcode_jobs_running{kind=\"reencode\"} 0\n")
		fmt.Fprintf(w, "jellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"cpu\",encode=\"cpu\"} %d\n", cpuEnc.Load())
		fmt.Fprintf(w, "jellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"vaapi\",encode=\"vaapi\"} %d\n", vaapiEnc.Load())
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	tok := filepath.Join(dir, "tv.token")
	if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		mode     string
		scenario string
		mutate   func(*benchmarkOptions)
		wantErr  bool
		wantStat string
	}{
		{"gpu-contaminates-cpu-baseline", "cpu-contaminated", "cpu-transcode", nil, true, benchFail},
		{"cached-rendition-during-cpu", "cached-cpu", "cpu-transcode", nil, true, benchFail},
		{"gpu-fallback-to-cpu", "gpu-cpu-fallback", "gpu-transcode", func(o *benchmarkOptions) { o.GPUEncodeCapable = true }, true, benchFail},
		{"prepared-triggers-reencode", "prepared-reencode", "prepared", nil, true, benchFail},
		{"prepared-remux-as-it-is", "prepared-remux", "prepared", nil, true, benchFail},
		{"prepared-broken-default-audio", "prepared-broken-a0", "prepared", nil, true, benchFail},
		{"one-segment-not-sustained", "one-seg", "cpu-transcode", func(o *benchmarkOptions) { o.MinSegments = 2 }, true, benchFail},
		{"worker-loss-no-disruption", "worker-no-disrupt-short", "worker-loss", func(o *benchmarkOptions) { o.KillCommand = "true"; o.WorkerLossWait = 500 * time.Millisecond }, true, benchFail},
		{"worker-loss-perm-503-never-skips", "seg-perm-503", "worker-loss", func(o *benchmarkOptions) {
			o.KillCommand = "true"
			o.MaxRetries = 2
			o.RetryBudget = 2 * time.Second
			o.WorkerLossWait = 500 * time.Millisecond
		}, true, benchFail},
		{"subtitle-no-silent-substitution", "sub-substitute", "cold-subtitle", func(o *benchmarkOptions) { o.ColdSubtitleTrack = "trk.2" }, true, benchFail},
		{"wrong-seek-landing", "wrong-seek", "seek", func(o *benchmarkOptions) {
			o.SeekModes = []string{"remux"}
			o.SeekCount = 1
			o.MaxSeekErrorMs = 1000
		}, true, benchFail},
		{"audio-convert-only-stereo-aac", "cached-cpu", "audio-convert", nil, false, benchNotAvailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode.Store(tc.mode)
			out := filepath.Join(dir, tc.name)
			opt := benchmarkOptions{
				Target:             srv.URL,
				TokenFile:          tok,
				Out:                out,
				Scenarios:          []string{tc.scenario},
				SustainDuration:    150 * time.Millisecond,
				MinSustainDuration: 50 * time.Millisecond,
				MinSegments:        2,
				MinDeliveryRatio:   0.1,
				MetricsURLs:        []string{srv.URL + "/metrics"},
			}
			if tc.mutate != nil {
				tc.mutate(&opt)
			}
			err := runBenchmark(context.Background(), opt)
			if tc.wantErr && err == nil {
				t.Fatalf("expected failure for %s, got nil", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %s: %v", tc.name, err)
			}
			var rep benchmarkReport
			raw, rErr := os.ReadFile(filepath.Join(out, "benchmark.json"))
			if rErr != nil {
				t.Fatal(rErr)
			}
			if uErr := json.Unmarshal(raw, &rep); uErr != nil {
				t.Fatal(uErr)
			}
			if len(rep.Scenarios) != 1 || rep.Scenarios[0].Status != tc.wantStat {
				t.Fatalf("status = %+v, want %s", rep.Scenarios, tc.wantStat)
			}
		})
	}
}

func TestBitmapSubtitlePackRequiredAndWarmCache(t *testing.T) {
	var failPack atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/sub/warm.vtt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nReady.\n"))
	})
	mux.HandleFunc("/sub/bitmap/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"windowCount":1,"cues":[{"startMs":1000}]}`))
	})
	mux.HandleFunc("/sub/bitmap/windows/0.pack", func(w http.ResponseWriter, _ *http.Request) {
		if failPack.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("png-pack-bytes"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &benchmarkRunner{
		opt:        benchmarkOptions{Target: srv.URL, RequestTimeout: 5 * time.Second, MaxRetries: 2, RetryBudget: 2 * time.Second},
		httpClient: srv.Client(),
	}
	sc := newStatusCounter()
	warm, err := runner.pollSubtitle(context.Background(), "trk.2", "webvtt", "/sub/warm.vtt", 5*time.Second, sc)
	if err != nil || warm.CacheState != "served-immediately" || warm.CueCount != 1 {
		t.Fatalf("unexpected warm subtitle result: %+v err=%v", warm, err)
	}
	failPack.Store(true)
	if bm, err := runner.pollSubtitle(context.Background(), "trk.3", "bitmap-cues", "/sub/bitmap/manifest.json", 5*time.Second, sc); err == nil || bm.CacheState != "failed" {
		t.Fatalf("expected failed bitmap subtitle when windows/0.pack fails, got %+v err=%v", bm, err)
	}
	failPack.Store(false)
	bmOK, err := runner.pollSubtitle(context.Background(), "trk.3", "bitmap-cues", "/sub/bitmap/manifest.json", 5*time.Second, sc)
	if err != nil || !bmOK.FirstPackFetched || bmOK.FirstPackBytes == 0 {
		t.Fatalf("expected bitmap pack success, got %+v err=%v", bmOK, err)
	}
}

func TestSixFinalMeasurementValidityFixes(t *testing.T) {
	t.Run("valid-empty-bitmap-pack-and-populated-window", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/bm/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Window 0 has no cue objects (valid empty pack); window 1 has a cue object.
			_, _ = w.Write([]byte(`{"windowCount":2,"windowMs":60000,"cues":[{"startMs":65000,"objects":[{"off":0,"len":12}]}]}`))
		})
		mux.HandleFunc("/bm/windows/0.pack", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK) // Empty body is valid per contract.
		})
		mux.HandleFunc("/bm/windows/1.pack", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("png-object-1"))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		runner := &benchmarkRunner{
			opt:        benchmarkOptions{Target: srv.URL, RequestTimeout: 5 * time.Second, MaxRetries: 2, RetryBudget: 2 * time.Second},
			httpClient: srv.Client(),
		}
		sm, err := runner.pollSubtitle(context.Background(), "trk.3", "bitmap-cues", "/bm/manifest.json", 5*time.Second, newStatusCounter())
		if err != nil || !sm.FirstPackFetched || !sm.FirstPackEmptyOK || sm.PopulatedWindow != 1 || sm.PopulatedPackBytes == 0 {
			t.Fatalf("expected valid empty win0 + populated win1, got %+v err=%v", sm, err)
		}
	})

	t.Run("noop-kill-with-transient-503-fails-worker-loss", func(t *testing.T) {
		var failOnce atomic.Bool
		failOnce.Store(true)
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"versions":["v1"]}`)) })
		mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(servedContract)) })
		mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) })
		mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Vesper"}],"next":null}`))
		})
		mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true}]}]}`))
		})
		mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1280,"height":720,"shown":"sdr"},"sound":{"sent":"converted","codec":"aac","channels":2}}}`))
		})
		mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/s/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXTINF:0.2,\nseg2.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/seg1.mp4", func(w http.ResponseWriter, _ *http.Request) {
			if failOnce.CompareAndSwap(true, false) {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"reason":"unavailable","action":"retry"}`))
				return
			}
			_, _ = w.Write([]byte("seg1"))
		})
		mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("seg")) })
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("process_cpu_seconds_total 1.0\njellyscale_transcode_jobs_running{kind=\"reencode\"} 0\njellyscale_worker_draining 0\n"))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		dir := t.TempDir()
		tok := filepath.Join(dir, "tv.token")
		if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		err := runBenchmark(context.Background(), benchmarkOptions{
			Target: srv.URL, TokenFile: tok, Out: out,
			Scenarios: []string{"worker-loss"}, KillCommand: "true",
			WorkerLossWait: 2 * time.Second, BufferSeconds: 0.5,
			MetricsURLs: []string{srv.URL + "/metrics"},
		})
		if err == nil {
			t.Fatalf("expected no-op kill + transient 503 to fail worker-loss")
		}
		var rep benchmarkReport
		raw, _ := os.ReadFile(filepath.Join(out, "benchmark.json"))
		_ = json.Unmarshal(raw, &rep)
		if rep.Scenarios[0].Recovery.DisruptionObserved {
			t.Fatalf("transient 503 must not prove worker disruption: %+v", rep.Scenarios[0].Recovery)
		}
	})

	t.Run("prepared-absent-hardware-counters-fails-no-new-encode", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"versions":["v1"]}`)) })
		mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(servedContract)) })
		mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) })
		mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Alba"}],"next":null}`))
		})
		mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true}]}]}`))
		})
		mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"renditionId":"prepared-1080p","how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1920,"height":1080,"shown":"sdr"},"sound":{"sent":"as-it-is","codec":"aac","channels":2}}}`))
		})
		mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/s/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("seg")) })
		// Metrics endpoint omits jellyscale_transcode_jobs_hardware_total completely.
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("process_cpu_seconds_total 1.0\n"))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		dir := t.TempDir()
		tok := filepath.Join(dir, "tv.token")
		if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		err := runBenchmark(context.Background(), benchmarkOptions{
			Target: srv.URL, TokenFile: tok, Out: out,
			Scenarios: []string{"prepared"}, SustainDuration: 150 * time.Millisecond,
			MinSustainDuration: 50 * time.Millisecond, MinSegments: 2, MinDeliveryRatio: 0.1,
			MetricsURLs: []string{srv.URL + "/metrics"},
		})
		if err == nil {
			t.Fatalf("expected prepared to fail when hardware encode counters are absent")
		}
		var rep benchmarkReport
		raw, _ := os.ReadFile(filepath.Join(out, "benchmark.json"))
		_ = json.Unmarshal(raw, &rep)
		if rep.Scenarios[0].Prepared == nil || rep.Scenarios[0].Prepared.HardwareVerified || rep.Scenarios[0].Prepared.NoNewVideoEncode {
			t.Fatalf("must not claim verified zero encode without hardware counters: %+v", rep.Scenarios[0].Prepared)
		}
	})

	t.Run("direct-file-seek-unverified-without-pts-and-cpu-gpu-nonequivalent-skipped", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"versions":["v1"]}`)) })
		mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(servedContract)) })
		mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) })
		mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Solstice"}],"next":null}`))
		})
		mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true}]}]}`))
		})
		var vaapiCnt atomic.Int64
		mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Device map[string]any `json:"device"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			dj, _ := json.Marshal(req.Device["delivery"])
			w.WriteHeader(http.StatusCreated)
			if strings.Contains(string(dj), `"file"`) {
				_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"file","link":"/s/movie.mp4","lengthMs":120000,"startMs":12000,"how":{"as":"as-it-is","picture":{"sent":"as-it-is","codec":"h264","width":1920,"height":1080,"shown":"sdr"},"sound":{"sent":"as-it-is","codec":"aac","channels":2}}}`))
				return
			}
			vaapiCnt.Add(1)
			// Return 640x360 to differ from cpuRef's 1280x720.
			_, _ = w.Write([]byte(`{"id":"pb-2","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"renditionId":"re-encoded-640x360","how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":640,"height":360,"shown":"sdr"},"sound":{"sent":"converted","codec":"aac","channels":2}}}`))
		})
		mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/s/movie.mp4", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", "1000000")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Range", "bytes 100000-100999/1000000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("not-an-mp4-container"))
		})
		mux.HandleFunc("/s/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("seg")) })
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "jellyscale_transcode_jobs_running{kind=\"reencode\"} 0\njellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"vaapi\",encode=\"vaapi\"} %d\njellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"cpu\",encode=\"cpu\"} 0\n", vaapiCnt.Load())
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		dir := t.TempDir()
		tok := filepath.Join(dir, "tv.token")
		if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		// Run seek (direct-play) and verify LandingVerified is false (not circular byte math).
		_ = runBenchmark(context.Background(), benchmarkOptions{
			Target: srv.URL, TokenFile: tok, Out: out,
			Scenarios: []string{"seek"}, SeekModes: []string{"direct-play"}, SeekCount: 1,
		})
		var rep benchmarkReport
		raw, _ := os.ReadFile(filepath.Join(out, "benchmark.json"))
		_ = json.Unmarshal(raw, &rep)
		if len(rep.Scenarios[0].Recovery.SeekHops) != 1 || rep.Scenarios[0].Recovery.SeekHops[0].LandingVerified {
			t.Fatalf("direct-file seek without packet PTS must be marked LandingVerified=false: %+v", rep.Scenarios[0].Recovery.SeekHops)
		}
		// Run gpu-transcode with non-equivalent cpuRef (1280x720 vs 640x360) and confirm Comparison is nil.
		runner := &benchmarkRunner{
			opt: benchmarkOptions{
				Target: srv.URL, GPUEncodeCapable: true, SustainDuration: 150 * time.Millisecond,
				MinSustainDuration: 50 * time.Millisecond, MinSegments: 2, MinDeliveryRatio: 0.1,
				MetricsURLs: []string{srv.URL + "/metrics"}, RequestTimeout: 5 * time.Second,
			},
			api: newClient(srv.URL), tokens: []string{"tok"}, httpClient: srv.Client(),
			library: []discoveredTitle{{ID: "t-1", Name: "Solstice", Label: "title-01", Versions: []richVersion{{ID: "v-1", State: "ready", LengthMs: 120000, Picture: &richPicture{Codec: "h264", Width: 1920, Height: 1080, HDR: "sdr"}}}}},
			cpuRef: &benchmarkScenarioResult{
				Name: "cpu-transcode", Status: benchPass, TitleLabel: "title-01", VersionID: "v-1",
				Playback:  &playbackSummary{PictureCodec: "h264", PictureWidth: 1280, PictureHeight: 720, ShownRange: "sdr"},
				Startup:   &startupMetrics{FirstSegmentMs: 100},
				Sustained: &sustainedMetrics{DeliveryRatio: 1.5},
			},
		}
		gpuRes := runner.runGPUTranscode(context.Background())
		if gpuRes.Comparison != nil {
			t.Fatalf("expected nil CPU/GPU comparison for non-equivalent output resolution, got %+v", gpuRes.Comparison)
		}
	})

	t.Run("concurrent-per-stream-failure-fails-scenario", func(t *testing.T) {
		var pbNum atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"versions":["v1"]}`)) })
		mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(servedContract)) })
		mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) })
		mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Halcyon"}],"next":null}`))
		})
		mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true}]}]}`))
		})
		mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
			n := pbNum.Add(1)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"id":"pb-%d","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/%d/main.m3u8","lengthMs":120000,"how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1280,"height":720,"shown":"sdr"},"sound":{"sent":"converted","codec":"aac","channels":2}}}`, n, n)
		})
		mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/s/1/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			// Stream 1 ends after 1 segment (fails per-stream min-segments=2).
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\nseg0.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/2/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			// Stream 2 delivers plenty of segments.
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXTINF:0.2,\nseg2.mp4\n#EXTINF:0.2,\nseg3.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("seg")) })
		srv := httptest.NewServer(mux)
		defer srv.Close()
		dir := t.TempDir()
		tok := filepath.Join(dir, "tv.token")
		if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		err := runBenchmark(context.Background(), benchmarkOptions{
			Target: srv.URL, TokenFile: tok, Out: out,
			Scenarios: []string{"concurrent"}, Concurrency: 2, ConcurrentMode: "transcode",
			SustainDuration: 150 * time.Millisecond, MinSustainDuration: 50 * time.Millisecond,
			MinSegments: 2, MinDeliveryRatio: 0.1,
		})
		if err == nil {
			t.Fatalf("expected concurrent scenario to fail when one stream delivered only 1 segment")
		}
	})

	t.Run("audio-switch-requires-next-expected-video-segment", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"versions":["v1"]}`)) })
		mux.HandleFunc("/api/v1/contract", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(servedContract)) })
		mux.HandleFunc("/api/v1/me", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) })
		mux.HandleFunc("/api/v1/films", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Aurora"}],"next":null}`))
		})
		mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":120000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"eac3","channels":6,"default":true},{"id":"trk.1","kind":"audio","codec":"aac","channels":2}]}]}`))
		})
		mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1","titleId":"t-1","versionId":"v-1","delivery":"hls","link":"/s/main.m3u8","lengthMs":120000,"renditionId":"prepared-1080p","how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1920,"height":1080,"shown":"sdr"},"sound":{"sent":"as-it-is","codec":"eac3","channels":6}},"audio":[{"trackId":"trk.0","delivery":"separate-stream","hlsRenditions":[{"hlsRenditionId":"trk.0.eac3","groupId":"a","name":"English","codec":"eac3","channels":6}]},{"trackId":"trk.1","delivery":"separate-stream","hlsRenditions":[{"hlsRenditionId":"trk.1.aac","groupId":"b","name":"Spanish","codec":"aac","channels":2}]}]}`))
		})
		mux.HandleFunc("/api/v1/playbacks/pb-1/reports", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/api/v1/playbacks/pb-1/delivery", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"revision":1,"versionId":"v-1","selectedAudioTrackId":"trk.1"}`))
		})
		mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("/s/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",STABLE-RENDITION-ID=\"trk.0.eac3\",DEFAULT=YES,URI=\"a0/index.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"b\",NAME=\"Spanish\",STABLE-RENDITION-ID=\"trk.1.aac\",DEFAULT=NO,URI=\"a1/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv/index.m3u8\n"))
		})
		// Only 2 video segments exist, so consumeHLS consumes up to LastSeq=1 and no seg > LastSeq exists after switch!
		mux.HandleFunc("/s/v/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:0.2,\nseg0.mp4\n#EXTINF:0.2,\nseg1.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/a0/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\na0.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/a1/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:0.2,\na1.mp4\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/s/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("seg")) })
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("jellyscale_transcode_jobs_running{kind=\"reencode\"} 0\njellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"cpu\",encode=\"cpu\"} 0\njellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"vaapi\",encode=\"vaapi\"} 0\n"))
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		dir := t.TempDir()
		tok := filepath.Join(dir, "tv.token")
		if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out")
		err := runBenchmark(context.Background(), benchmarkOptions{
			Target: srv.URL, TokenFile: tok, Out: out,
			Scenarios: []string{"prepared"}, SustainDuration: 150 * time.Millisecond,
			MinSustainDuration: 50 * time.Millisecond, MinSegments: 2, MinDeliveryRatio: 0.1,
			MetricsURLs: []string{srv.URL + "/metrics"},
		})
		if err == nil {
			t.Fatalf("expected prepared audio switch to fail when no next-expected video segment exists after switch")
		}
		var rep benchmarkReport
		raw, _ := os.ReadFile(filepath.Join(out, "benchmark.json"))
		_ = json.Unmarshal(raw, &rep)
		if rep.Scenarios[0].Prepared == nil || rep.Scenarios[0].Prepared.VideoContinued || rep.Scenarios[0].Prepared.SwitchVerified {
			t.Fatalf("must not mark audio switch verified without post-switch video segment: %+v", rep.Scenarios[0].Prepared)
		}
	})
}

func TestConsumeHLSHonorsBoundedBufferOnVODPlaylist(t *testing.T) {
	var segFetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/vod/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
		for i := 0; i < 30; i++ {
			fmt.Fprintf(&b, "#EXTINF:0.5,\nseg%d.mp4\n", i)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/vod/", func(w http.ResponseWriter, _ *http.Request) {
		segFetches.Add(1)
		_, _ = w.Write(make([]byte, 1024))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &benchmarkRunner{
		opt: benchmarkOptions{
			Target:          srv.URL,
			RequestTimeout:  5 * time.Second,
			SustainDuration: 300 * time.Millisecond,
			BufferSeconds:   1.0,
			MaxRetries:      2,
			RetryBudget:     2 * time.Second,
		},
		httpClient: srv.Client(),
	}
	pb := playResponse{ID: "pb-vod", Delivery: "hls", Link: "/vod/main.m3u8", LengthMs: 15000}
	res := runner.consumePlayback(context.Background(), "", pb, time.Now(), 1, consumeHooks{
		MaxDuration:  300 * time.Millisecond,
		PaceRealtime: true,
	})
	if res.FatalErr != nil {
		t.Fatalf("unexpected error: %v", res.FatalErr)
	}
	// With 0.5s segments and BufferSeconds=1.0, it must pause after 2-3 segments, never draining all 30.
	if res.Sustained.SegmentCount > 4 {
		t.Fatalf("VOD playlist bypassed bounded buffer: fetched %d segments (bufferAhead=%.2fs)", res.Sustained.SegmentCount, res.Sustained.LastBufferAheadSec)
	}
	if res.Sustained.LastBufferAheadSec > 1.6 {
		t.Fatalf("buffer ahead %.2fs exceeded bounded cap (1.0s + 1 segment)", res.Sustained.LastBufferAheadSec)
	}
}
