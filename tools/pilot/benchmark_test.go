package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
		{"bad-concurrent-mode", func(o *benchmarkOptions) { o.ConcurrentMode = "invalid" }},
		{"zero-sustain", func(o *benchmarkOptions) { o.SustainDuration = 0 }},
		{"bad-metrics-url", func(o *benchmarkOptions) { o.MetricsURLs = []string{"ftp://example.invalid/metrics"} }},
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

func TestWaitPercentilesAndStallTracker(t *testing.T) {
	samples := make([]time.Duration, 0, 100)
	for i := 1; i <= 100; i++ {
		samples = append(samples, time.Duration(i*10)*time.Millisecond)
	}
	wp := computeWaitPercentiles(samples)
	if wp.Count != 100 || wp.P50Ms != 500 || wp.P95Ms != 950 || wp.P99Ms != 990 || wp.MaxMs != 1000 {
		t.Fatalf("unexpected percentiles: %+v", wp)
	}

	var st stallTracker
	st.record(500 * time.Millisecond)  // Ahead of clock: not a stall.
	st.record(-250 * time.Millisecond) // Behind 250ms.
	st.record(-800 * time.Millisecond) // Behind 800ms.
	sm := st.metrics()
	if sm.Count != 2 || sm.TotalMs != 1050 || sm.MaxMs != 800 {
		t.Fatalf("unexpected stall metrics: %+v", sm)
	}
}

func TestHLSPlaylistParsers(t *testing.T) {
	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-aac",NAME="English",LANGUAGE="eng",STABLE-RENDITION-ID="trk.0.aac",DEFAULT=YES,AUTOSELECT=YES,URI="a0/index.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-aac",NAME="Spanish",LANGUAGE="spa",STABLE-RENDITION-ID="trk.1.aac",DEFAULT=NO,AUTOSELECT=YES,URI="a1/index.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,AUDIO="audio-aac"
v/index.m3u8
`
	mv := parseHLSMultivariant(master)
	if mv.VideoURI != "v/index.m3u8" {
		t.Fatalf("video URI = %q, want v/index.m3u8", mv.VideoURI)
	}
	if len(mv.Audio) != 2 || mv.Audio[0].StableRenditionID != "trk.0.aac" || !mv.Audio[0].Default || mv.Audio[1].URI != "a1/index.m3u8" {
		t.Fatalf("unexpected audio renditions: %+v", mv.Audio)
	}

	media := `#EXTM3U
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
	if pl.TargetDuration != 4 || pl.MediaSequence != 10 || pl.MapURI != "init.mp4" || !pl.EndList {
		t.Fatalf("unexpected playlist header: %+v", pl)
	}
	if len(pl.Segments) != 2 || pl.Segments[0].Sequence != 10 || pl.Segments[1].Sequence != 11 || pl.Segments[1].Duration != 3.5 {
		t.Fatalf("unexpected segments: %+v", pl.Segments)
	}
}

func TestQualityOutputParsers(t *testing.T) {
	probeJSON := `{
		"format": {"bit_rate": "5200000", "duration": "10.0"},
		"streams": [
			{"codec_type": "audio", "codec_name": "aac"},
			{
				"codec_type": "video",
				"codec_name": "h264",
				"profile": "High",
				"width": 1920,
				"height": 1080,
				"pix_fmt": "yuv420p",
				"color_space": "bt709",
				"color_transfer": "bt709",
				"color_primaries": "bt709",
				"bit_rate": "4800000",
				"duration": "10.0"
			}
		]
	}`
	info, err := parseFFProbeOutput([]byte(probeJSON))
	if err != nil {
		t.Fatalf("parseFFProbeOutput failed: %v", err)
	}
	if info.Codec != "h264" || info.Width != 1920 || info.Height != 1080 || info.ColorTransfer != "bt709" || info.BitRateBps != 4800000 {
		t.Fatalf("unexpected probe info: %+v", info)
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

func TestPrometheusParserAndDelta(t *testing.T) {
	beforeText := `
# HELP process_cpu_seconds_total Total CPU time.
process_cpu_seconds_total 12.5
process_resident_memory_bytes 268435456
jellyscale_transcode_cores 4.0
jellyscale_transcode_cores_busy 0.0
jellyscale_transcode_memory_busy_bytes 0
jellyscale_transcode_store_bytes 104857600
jellyscale_transcode_queue_depth 0
jellyscale_transcode_jobs_running{kind="reencode"} 0
jellyscale_segment_stalls_total{kind="reencode"} 1
jellyscale_play_refusals_total{reason="machines-busy",cause="workers_busy"} 2
jellyscale_segment_requests_refused_total{reason="busy"} 0
jellyscale_worker_gpu_decode_profile{profile="hevc10"} 1
jellyscale_worker_gpu_decode_profile{profile="h264"} 1
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="vaapi",encode="vaapi"} 3
`
	duringText := strings.ReplaceAll(beforeText, `jellyscale_transcode_jobs_running{kind="reencode"} 0`, `jellyscale_transcode_jobs_running{kind="reencode"} 2`)
	duringText = strings.ReplaceAll(duringText, `jellyscale_transcode_queue_depth 0`, `jellyscale_transcode_queue_depth 1`)
	duringText = strings.ReplaceAll(duringText, `process_resident_memory_bytes 268435456`, `process_resident_memory_bytes 536870912`)

	afterText := `
process_cpu_seconds_total 19.0
process_resident_memory_bytes 402653184
jellyscale_transcode_store_bytes 115343360
jellyscale_transcode_jobs_running{kind="reencode"} 0
jellyscale_segment_stalls_total{kind="reencode"} 3
jellyscale_play_refusals_total{reason="machines-busy",cause="workers_busy"} 3
jellyscale_segment_requests_refused_total{reason="busy"} 1
jellyscale_worker_gpu_decode_profile{profile="hevc10"} 1
jellyscale_transcode_jobs_hardware_total{kind="reencode",decode="vaapi",encode="vaapi"} 5
`
	b := &resourceSnapshot{Endpoints: []endpointMetrics{summarizeEndpointMetrics("endpoint-1", parsePrometheusText(beforeText))}}
	d := &resourceSnapshot{Endpoints: []endpointMetrics{summarizeEndpointMetrics("endpoint-1", parsePrometheusText(duringText))}}
	a := &resourceSnapshot{Endpoints: []endpointMetrics{summarizeEndpointMetrics("endpoint-1", parsePrometheusText(afterText))}}

	gpuOK, profiles := hasQualifiedGPU(b)
	if !gpuOK || len(profiles) != 2 || profiles[0] != "h264" || profiles[1] != "hevc10" {
		t.Fatalf("hasQualifiedGPU = %v %v, want true [h264 hevc10]", gpuOK, profiles)
	}
	delta := computeResourceDelta(b, d, a)
	if delta.CPUSecondsDelta != 6.5 {
		t.Errorf("CPUSecondsDelta = %v, want 6.5", delta.CPUSecondsDelta)
	}
	if delta.MemoryPeakBytes != 536870912 {
		t.Errorf("MemoryPeakBytes = %d, want 536870912", delta.MemoryPeakBytes)
	}
	if delta.ActiveJobsDuring != 2 || delta.QueueDepthPeak != 1 {
		t.Errorf("active/queue = %d/%d, want 2/1", delta.ActiveJobsDuring, delta.QueueDepthPeak)
	}
	if delta.SegmentStallsDelta != 2 || delta.RefusalsDelta != 2 {
		t.Errorf("stalls/refusals delta = %d/%d, want 2/2", delta.SegmentStallsDelta, delta.RefusalsDelta)
	}
	if delta.StoreBytesAfter != 115343360 || delta.VAAPIEncodeDelta != 2 {
		t.Errorf("store/vaapi = %d/%d, want 115343360/2", delta.StoreBytesAfter, delta.VAAPIEncodeDelta)
	}
}

func TestBenchmarkAllScenariosEndToEndAgainstMockServer(t *testing.T) {
	var mu sync.Mutex
	var gpuMetricsOn atomic.Bool
	var vaapiEncCount atomic.Int64
	var subPollCount atomic.Int32
	var segFailOnce atomic.Bool
	var pbCounter atomic.Int64
	var failPBID atomic.Value
	failPBID.Store("")

	var serverURL string
	mux := http.NewServeMux()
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
				"lengthMs": 120000, "streamStartMs": req.StartMs, "reportEveryMs": 5000,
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
				"lengthMs": 120000, "streamStartMs": req.StartMs, "reportEveryMs": 5000,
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
				"lengthMs": 120000, "streamStartMs": req.StartMs, "reportEveryMs": 5000,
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
				"lengthMs": 120000, "streamStartMs": req.StartMs, "reportEveryMs": 5000,
				"renditionId": "original",
				"how": map[string]any{
					"as":      "converted",
					"picture": map[string]any{"sent": "as-it-is", "codec": "hevc", "width": 3840, "height": 2160, "hdr": "hdr10", "shown": "hdr10", "rangePreservation": "full-preservation"},
					"sound":   map[string]any{"sent": "converted", "codec": "aac", "channels": 2},
					"why":     []string{"sound-not-played"},
				},
			}
		default:
			if gpuMetricsOn.Load() {
				vaapiEncCount.Add(1)
			}
			resp = map[string]any{
				"id": id, "titleId": req.TitleID, "versionId": req.VersionID,
				"delivery": "hls", "link": "/api/stream/v1/playbacks/" + id + "/main.m3u8",
				"lengthMs": 120000, "streamStartMs": req.StartMs, "reportEveryMs": 5000,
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
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 64*1024))
		case strings.HasSuffix(p, "/sep-main.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"English\",STABLE-RENDITION-ID=\"trk.0.eac3\",DEFAULT=YES,URI=\"a0/index.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Spanish\",STABLE-RENDITION-ID=\"trk.1.aac\",DEFAULT=NO,URI=\"a1/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv/index.m3u8\n"))
		case strings.HasSuffix(p, "/main.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv/index.m3u8\n"))
		case strings.HasSuffix(p, "/index.m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.0,\nseg0.mp4\n#EXTINF:2.0,\nseg1.mp4\n#EXT-X-ENDLIST\n"))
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
		mu.Lock()
		defer mu.Unlock()
		var b strings.Builder
		fmt.Fprintf(&b, "process_cpu_seconds_total 4.5\n")
		fmt.Fprintf(&b, "process_resident_memory_bytes 104857600\n")
		fmt.Fprintf(&b, "jellyscale_transcode_jobs_running{kind=\"reencode\"} 1\n")
		fmt.Fprintf(&b, "jellyscale_transcode_store_bytes 2097152\n")
		if gpuMetricsOn.Load() {
			fmt.Fprintf(&b, "jellyscale_worker_gpu_decode_profile{profile=\"hevc10\"} 1\n")
			fmt.Fprintf(&b, "jellyscale_transcode_jobs_hardware_total{kind=\"reencode\",decode=\"vaapi\",encode=\"vaapi\"} %d\n", vaapiEncCount.Load())
		}
		_, _ = w.Write([]byte(b.String()))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	serverURL = srv.URL

	outDir := t.TempDir()
	tokPath := filepath.Join(outDir, "tv.token")
	if err := os.WriteFile(tokPath, []byte("mock-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pass 1: run full suite without GPU metrics or kill command.
	// Expect gpu-transcode=not-available, worker-loss=skipped, remaining 8=pass.
	opt1 := benchmarkOptions{
		Target:          serverURL,
		TokenFile:       tokPath,
		Out:             filepath.Join(outDir, "no-gpu"),
		SustainDuration: 500 * time.Millisecond,
		SeekCount:       3,
		Concurrency:     3,
		ConcurrentMode:  "mixed",
		SubtitleTimeout: 5 * time.Second,
		MetricsURLs:     []string{serverURL + "/metrics"},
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
	mdBytes, err := os.ReadFile(filepath.Join(opt1.Out, "benchmark.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(mdBytes)
	if !strings.Contains(md, "not-available") || !strings.Contains(md, "skipped") || strings.Contains(md, "Meridian") {
		t.Errorf("unexpected benchmark.md contents:\n%s", md)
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
	if byName["cold-subtitle"].Subtitle == nil || byName["cold-subtitle"].Subtitle.CacheState != "cold" || byName["cold-subtitle"].Subtitle.SubtitlePreparing != 1 || byName["cold-subtitle"].Subtitle.CueCount != 2 {
		t.Errorf("unexpected cold-subtitle metrics: %+v", byName["cold-subtitle"].Subtitle)
	}
	if byName["prepared"].Prepared == nil || !byName["prepared"].Prepared.SwitchVerified || byName["prepared"].Prepared.DeliveryAudioTrackID != "trk.1" {
		t.Errorf("unexpected prepared metrics: %+v", byName["prepared"].Prepared)
	}

	// Pass 2: enable GPU metrics + kill command + transient segment 503 on worker-loss playback.
	// In pass 2, cpu-transcode and gpu-transcode run first, so worker-loss is pbCounter+3.
	gpuMetricsOn.Store(true)
	segFailOnce.Store(true)
	failPBID.Store(fmt.Sprintf("pb-%d", pbCounter.Load()+3))
	killMarker := filepath.Join(outDir, "killed.txt")
	opt2 := benchmarkOptions{
		Target:          serverURL,
		TokenFile:       tokPath,
		Out:             filepath.Join(outDir, "with-gpu"),
		Scenarios:       []string{"cpu-transcode", "gpu-transcode", "worker-loss"},
		SustainDuration: 500 * time.Millisecond,
		WorkerLossWait:  3 * time.Second,
		KillCommand:     fmt.Sprintf("printf '%%s' \"$PILOT_PLAYBACK\" > %s", killMarker),
		MetricsURLs:     []string{serverURL + "/metrics"},
	}
	if err := runBenchmark(context.Background(), opt2); err != nil {
		t.Fatalf("runBenchmark (with gpu + kill) failed: %v", err)
	}
	var rep2 benchmarkReport
	raw2, err := os.ReadFile(filepath.Join(opt2.Out, "benchmark.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw2, &rep2); err != nil {
		t.Fatal(err)
	}
	if rep2.Summary.Passed != 3 || rep2.Summary.Failed != 0 {
		t.Fatalf("unexpected pass 2 summary: %+v", rep2.Summary)
	}
	if rep2.Scenarios[1].Comparison == nil || rep2.Scenarios[1].Comparison.GPUHardwareDelta <= 0 {
		t.Errorf("expected gpu-transcode CPU/GPU comparison with vaapi delta, got %+v", rep2.Scenarios[1].Comparison)
	}
	if !rep2.Scenarios[2].Recovery.Survived || rep2.Scenarios[2].Recovery.RetriedRequests < 1 {
		t.Errorf("expected worker-loss recovery with retry, got %+v", rep2.Scenarios[2].Recovery)
	}
	killedData, err := os.ReadFile(killMarker)
	if err != nil || len(killedData) == 0 {
		t.Errorf("expected kill command marker file written, err=%v data=%q", err, killedData)
	}
}

func TestEvaluateQualityWithRealFFmpeg(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg required on PATH: %v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "Vespera.mp4")
	cmd := exec.CommandContext(context.Background(), ff,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=10:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test clip: %v\n%s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	hasVMAF, _ := detectLibVMAF(context.Background())
	opt := benchmarkOptions{SourceDir: dir, QualitySeconds: 1}
	qm := evaluateQuality(context.Background(), opt, hasVMAF, "Vespera", data, ".mp4", 0)
	if qm.Probe == nil || qm.Probe.Codec != "h264" || qm.Probe.Width != 160 || qm.Probe.Height != 90 {
		t.Fatalf("unexpected probe: %+v", qm.Probe)
	}
	if !qm.Measured || qm.SSIM < 0.99 || qm.PSNR < 40 {
		t.Fatalf("expected identical clip high SSIM/PSNR, got %+v (note=%s)", qm, qm.Note)
	}
}

func TestSubtitlePollingWarmAndBitmapAndDirectPlayFailure(t *testing.T) {
	var bitmapManifestCalls, bitmapPackCalls atomic.Int32
	mux := http.NewServeMux()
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
		_, _ = w.Write([]byte(`{"films":[{"id":"t-1","name":"Caldera"}],"next":null}`))
	})
	mux.HandleFunc("/api/v1/titles/t-1", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"versions":[{"id":"v-1","state":"ready","lengthMs":60000,"picture":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[{"id":"trk.0","kind":"audio","codec":"aac","channels":2,"default":true}]}]}`))
	})
	mux.HandleFunc("/api/v1/playbacks", func(w http.ResponseWriter, _ *http.Request) {
		// Deliberately return HLS when direct-play expects file/as-it-is.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"id":"pb-bad","titleId":"t-1","versionId":"v-1","delivery":"hls",
			"link":"/api/stream/v1/playbacks/pb-bad/main.m3u8","lengthMs":60000,"reportEveryMs":5000,
			"how":{"as":"converted","picture":{"sent":"re-encoded","codec":"h264","width":1280,"height":720},"sound":{"sent":"as-it-is","codec":"aac","channels":2},"why":["fewer-lines"]}
		}`))
	})
	mux.HandleFunc("/api/v1/playbacks/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/stream/v1/playbacks/pb-bad/main.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.mp4\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/api/stream/v1/playbacks/pb-bad/seg0.mp4", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("bytes"))
	})
	mux.HandleFunc("/sub/warm.vtt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nReady.\n"))
	})
	mux.HandleFunc("/sub/bitmap/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		bitmapManifestCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"windowCount":1,"cues":[{"startMs":1000}]}`))
	})
	mux.HandleFunc("/sub/bitmap/windows/0.pack", func(w http.ResponseWriter, _ *http.Request) {
		if bitmapPackCalls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"reason":"subtitle-preparing","action":"retry"}`))
			return
		}
		_, _ = w.Write([]byte("png-pack-bytes"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &benchmarkRunner{
		opt:        benchmarkOptions{Target: srv.URL, RequestTimeout: 5 * time.Second},
		httpClient: srv.Client(),
	}
	sc := newStatusCounter()
	warm, err := runner.pollSubtitle(context.Background(), "trk.2", "webvtt", "/sub/warm.vtt", 5*time.Second, sc)
	if err != nil || warm.CacheState != "warm-cache" || warm.Retries != 0 || warm.CueCount != 1 {
		t.Fatalf("unexpected warm subtitle result: %+v err=%v", warm, err)
	}
	bm, err := runner.pollSubtitle(context.Background(), "trk.3", "bitmap-cues", "/sub/bitmap/manifest.json", 5*time.Second, sc)
	if err != nil || !bm.FirstPackFetched || bm.FirstPackPreparing != 1 || bm.WindowCount != 1 || bm.CueCount != 1 {
		t.Fatalf("unexpected bitmap subtitle result: %+v err=%v", bm, err)
	}
	if bitmapManifestCalls.Load() != 1 || bitmapPackCalls.Load() != 2 {
		t.Fatalf("unexpected bitmap calls: manifest=%d pack=%d", bitmapManifestCalls.Load(), bitmapPackCalls.Load())
	}

	outDir := t.TempDir()
	tok := filepath.Join(outDir, "tv.token")
	if err := os.WriteFile(tok, []byte("mock-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = runBenchmark(context.Background(), benchmarkOptions{
		Target:          srv.URL,
		TokenFile:       tok,
		Out:             filepath.Join(outDir, "fail-direct"),
		Scenarios:       []string{"direct-play"},
		SustainDuration: 200 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("expected direct-play assertion failure when server serves hls instead of file")
	}
	var rep benchmarkReport
	raw, readErr := os.ReadFile(filepath.Join(outDir, "fail-direct", "benchmark.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if unErr := json.Unmarshal(raw, &rep); unErr != nil {
		t.Fatal(unErr)
	}
	if rep.Summary.Failed != 1 || rep.Scenarios[0].Status != benchFail {
		t.Fatalf("expected failed direct-play in report, got %+v", rep.Summary)
	}
}
