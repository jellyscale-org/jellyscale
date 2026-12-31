package main

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestParsePlaylistAndSegmentAlignment(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-VERSION:7\n#EXTINF:4.004000,\nseg_0.m4s\n#EXTINF:4.004000,\nseg_1.m4s\n#EXTINF:2.100000,\nseg_2.m4s\n#EXT-X-ENDLIST\n"
	durs, err := parsePlaylist(playlist)
	if err != nil {
		t.Fatalf("parsePlaylist failed: %v", err)
	}
	if len(durs) != 3 {
		t.Fatalf("got %d durations, want 3", len(durs))
	}
	ok, drift := checkSegmentAlignment(durs, 4.0, 0.10)
	if !ok || math.Abs(drift-0.004) > 1e-6 {
		t.Fatalf("alignment = (%t, %.6f), want (true, 0.004)", ok, drift)
	}

	drifted := []float64{4.0, 5.2, 1.0}
	ok, drift = checkSegmentAlignment(drifted, 4.0, 0.10)
	if ok || math.Abs(drift-1.2) > 1e-6 {
		t.Fatalf("drifted alignment = (%t, %.6f), want (false, 1.2)", ok, drift)
	}
}

func TestCheckBitrateCapUsesPlaybackCapHolds(t *testing.T) {
	// With an encoder ceiling of 8 Mbps, Jellyscale's 1.25x viewer cap is 10 Mbps.
	// Compliant VBR/CBR outputs at 81-100% of the ceiling must pass CapHolds.
	const encoderCeiling int64 = 8_000_000
	viewerCap := viewerCapForCeiling(encoderCeiling)
	if viewerCap != 10_000_000 {
		t.Fatalf("viewerCapForCeiling(%d) = %d, want 10000000", encoderCeiling, viewerCap)
	}
	within := []SegmentMetric{
		{Index: 0, DurationSec: 4, Bytes: 3_800_000, BitrateBps: 7_600_000},
		{Index: 1, DurationSec: 4, Bytes: 3_950_000, BitrateBps: 7_900_000},
	}
	avg, peak, avgOK, peakOK := checkBitrateCap(viewerCap, within)
	if !avgOK || !peakOK || avg != 7_750_000 || peak != 7_900_000 {
		t.Fatalf("within ceiling got (avg=%d peak=%d avgOK=%t peakOK=%t)", avg, peak, avgOK, peakOK)
	}

	overshoot := []SegmentMetric{
		{Index: 0, DurationSec: 4, Bytes: 3_000_000, BitrateBps: 6_000_000},
		{Index: 1, DurationSec: 4, Bytes: 4_500_000, BitrateBps: 9_000_000},
	}
	avg, peak, avgOK, peakOK = checkBitrateCap(viewerCap, overshoot)
	if !avgOK || peakOK || avg != 7_500_000 || peak != 9_000_000 {
		t.Fatalf("peak overshoot got (avg=%d peak=%d avgOK=%t peakOK=%t), want avgOK=true peakOK=false", avg, peak, avgOK, peakOK)
	}
}

func TestQualityFilterSplitAndInfinitePSNRSerialization(t *testing.T) {
	noVMAF := buildQualityFilter(false)
	for _, want := range []string{"split=2[d1][d2]", "split=2[r1][r2]", "[d1][r1]ssim;[d2][r2]psnr"} {
		if !strings.Contains(noVMAF, want) {
			t.Fatalf("non-libvmaf filter missing %q: %s", want, noVMAF)
		}
	}
	withVMAF := buildQualityFilter(true)
	for _, want := range []string{"split=3[d1][d2][d3]", "split=3[r1][r2][r3]", "libvmaf=log_fmt=json:log_path=vmaf.json:n_subsample=5"} {
		if !strings.Contains(withVMAF, want) {
			t.Fatalf("libvmaf filter missing %q: %s", want, withVMAF)
		}
	}

	psnr, ok := parsePSNRLine("[Parsed_psnr_2 @ 0x1] PSNR y:inf u:inf v:inf average:inf min:inf max:inf")
	if !ok || !math.IsInf(psnr, 1) {
		t.Fatalf("expected +Inf parse, got (%v, %t)", psnr, ok)
	}
	res := PipelineResult{Name: "cpu-libx264", PSNR: psnr, SSIM: math.NaN()}
	sanitizeMetrics(&res)
	if !res.PSNRInfinite || res.PSNR != 0 || res.SSIM != 0 {
		t.Fatalf("sanitizeMetrics did not guard non-finite metrics: %+v", res)
	}
	if _, err := json.MarshalIndent(res, "", "  "); err != nil {
		t.Fatalf("json.MarshalIndent failed after sanitizeMetrics: %v", err)
	}
}

func TestParseVMAFSSIMPSNRAndLuma(t *testing.T) {
	raw := `{
		"frames": [
			{"metrics": {"vmaf": 70}},
			{"metrics": {"vmaf": 80}},
			{"metrics": {"vmaf": 90}},
			{"metrics": {"vmaf": 95}},
			{"metrics": {"vmaf": 100}}
		],
		"pooled_metrics": {"vmaf": {"mean": 87.0}}
	}`
	mean, p05, err := parseVMAFJSON([]byte(raw))
	if err != nil {
		t.Fatalf("parseVMAFJSON failed: %v", err)
	}
	if mean != 87.0 || p05 != 70.0 {
		t.Fatalf("vmaf got (%.2f, %.2f), want (87.00, 70.00)", mean, p05)
	}

	ssim, ok := parseSSIMLine("[Parsed_ssim_1 @ 0x1] SSIM Y:0.971234 U:0.99 V:0.99 All:0.976543 (16.30)")
	if !ok || math.Abs(ssim-0.976543) > 1e-6 {
		t.Fatalf("ssim = (%.6f, %t), want (0.976543, true)", ssim, ok)
	}
	psnr, ok := parsePSNRLine("[Parsed_psnr_2 @ 0x1] PSNR y:40.1 u:45.2 v:46.3 average:41.25 min:38.00 max:49.00")
	if !ok || math.Abs(psnr-41.25) > 1e-6 {
		t.Fatalf("psnr = (%.2f, %t), want (41.25, true)", psnr, ok)
	}
	luma, ok := parseMeanLuma("frame:0\nlavfi.signalstats.YAVG=18.5\nframe:1\nlavfi.signalstats.YAVG=22.5\n")
	if !ok || math.Abs(luma-20.5) > 1e-6 {
		t.Fatalf("luma = (%.2f, %t), want (20.50, true)", luma, ok)
	}
}

func TestParseHasBFramesAndFirstPTS(t *testing.T) {
	bframes, err := parseHasBFrames("2\n")
	if err != nil || bframes != 2 {
		t.Fatalf("parseHasBFrames = (%d, %v), want (2, nil)", bframes, err)
	}
	pts, err := parseFirstPTS("104.004000\n104.045667\n")
	if err != nil || math.Abs(pts-104.004) > 1e-6 {
		t.Fatalf("parseFirstPTS = (%.6f, %v), want (104.004, nil)", pts, err)
	}
}

func TestBuildArgsMatchHLSContract(t *testing.T) {
	sdr := ClipInfo{Path: "film.mkv", Width: 1920, Height: 1080, FPS: 24, DurationSec: 12}
	cpu := buildCPUArgs(sdr, 1920, 1080, 12_441_600, 2, 4.0, 1, "/out")
	for _, want := range []string{"-copyts", "-ss", "libx264", "bframes=2:b-adapt=0:open-gop=0:scenecut=0", "fmp4", hlsSegmentOptions, "-start_number"} {
		if !slices.Contains(cpu, want) {
			t.Errorf("buildCPUArgs missing %q: %v", want, cpu)
		}
	}

	hdr := ClipInfo{Path: "hdr.mkv", Width: 3840, Height: 2160, FPS: 24, DurationSec: 12, HDR: true, Transfer: "smpte2084"}
	vaapiTM := buildVAAPIArgs(Config{RCMode: "VBR", BFrames: 2, GPUToneMap: true}, hdr, "/dev/dri/renderD128", 1920, 1080, 8_000_000, 0, 0, "/out")
	joined := strings.Join(vaapiTM, " ")
	for _, want := range []string{"h264_vaapi", "-low_power 0", "-rc_mode VBR", "tonemap_vaapi=", "scale_vaapi=w=1920:h=1080", "-bf 2", hlsSegmentOptions} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildVAAPIArgs(HDR GPU TM) missing %q: %s", want, joined)
		}
	}

	vaapiCQP := buildVAAPIArgs(Config{RCMode: "CQP", QP: 22, LowPower: true, BFrames: 2}, sdr, "/dev/dri/renderD128", 1920, 1080, 8_000_000, 4.0, 1, "/out")
	joinedCQP := strings.Join(vaapiCQP, " ")
	for _, want := range []string{"-low_power 1", "-rc_mode CQP", "-qp 22", "-copyts", "-ss"} {
		if !strings.Contains(joinedCQP, want) {
			t.Errorf("buildVAAPIArgs(CQP LP) missing %q: %s", want, joinedCQP)
		}
	}
	if strings.Contains(joinedCQP, "-maxrate") {
		t.Errorf("CQP args must not pass -maxrate: %s", joinedCQP)
	}

	vaapiICQ := buildVAAPIArgs(Config{RCMode: "ICQ", GlobalQuality: 23, BFrames: 2}, sdr, "/dev/dri/renderD128", 1920, 1080, 8_000_000, 0, 0, "/out")
	joinedICQ := strings.Join(vaapiICQ, " ")
	for _, want := range []string{"-rc_mode ICQ", "-global_quality 23", "setsar=1"} {
		if !strings.Contains(joinedICQ, want) {
			t.Errorf("buildVAAPIArgs(ICQ) missing %q: %s", want, joinedICQ)
		}
	}
	if strings.Contains(joinedICQ, "-maxrate") {
		t.Errorf("ICQ args must not pass -maxrate: %s", joinedICQ)
	}

	vaapiQVBR := buildVAAPIArgs(Config{RCMode: "QVBR", GlobalQuality: 24, TargetBitrate: 4_000_000, BFrames: 2}, hdr, "/dev/dri/renderD128", 1920, 1080, 12_000_000, 0, 0, "/out")
	joinedQVBR := strings.Join(vaapiQVBR, " ")
	for _, want := range []string{"-rc_mode QVBR", "-global_quality 24", "-b:v 4000000", "-maxrate 12000000", "-bufsize 24000000", "setsar=1"} {
		if !strings.Contains(joinedQVBR, want) {
			t.Errorf("buildVAAPIArgs(QVBR) missing %q: %s", want, joinedQVBR)
		}
	}

	vaapiDecoupledVBR := buildVAAPIArgs(Config{RCMode: "VBR", TargetBitrate: 6_000_000, BFrames: 2}, sdr, "/dev/dri/renderD128", 1920, 1080, 12_000_000, 0, 0, "/out")
	joinedDecoupled := strings.Join(vaapiDecoupledVBR, " ")
	for _, want := range []string{"-rc_mode VBR", "-b:v 6000000", "-maxrate 12000000", "-bufsize 24000000"} {
		if !strings.Contains(joinedDecoupled, want) {
			t.Errorf("buildVAAPIArgs(decoupled VBR) missing %q: %s", want, joinedDecoupled)
		}
	}
}
