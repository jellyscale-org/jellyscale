package transcode

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// Live-grid 10-bit HDR re-encodes emit pinned x265 and SVT-AV1 flags:
// 10-bit pixel format last in -vf, dynamic HDR10+/DV side-data deletion, zero
// tone-mapping or bt709 overrides, Main-tier level pinning, bounded encoder
// pools/lp, and rate ceilings on both encoders.
func TestHDRLiveReencodeCommandArguments(t *testing.T) {
	for _, tc := range []struct {
		name           string
		codec          string
		transfer       string
		width, height  int
		level          int
		wantLevelFlag  string
		wantPools      int
		wantMaxrate    string
		wantBufsize    string
		wantVBVMaxKbps int64
		wantVBVBufKbps int64
	}{
		{"hevc PQ 1080p", "hevc", playback.PQ, 1920, 1080, 120, "40", 4, "", "", 8294, 16588},
		{"hevc HLG 1080p", "hevc", playback.HLG, 1920, 1080, 120, "40", 4, "", "", 8294, 16588},
		{"hevc PQ 1440p", "hevc", playback.PQ, 2560, 1440, 150, "50", 8, "", "", 14745, 29490},
		{"hevc PQ 4K", "hevc", playback.PQ, 3840, 2160, 153, "51", 8, "", "", 33177, 66354},
		{"hevc PQ 4K scope 1440p box", "hevc", playback.PQ, 2560, 1070, 150, "50", 8, "", "", 10956, 21912},
		{"av1 PQ 1080p", "av1", playback.PQ, 1920, 1080, 8, "4.0", 0, "8294400", "16588800", 0, 0},
		{"av1 HLG 1080p", "av1", playback.HLG, 1920, 1080, 8, "4.0", 0, "8294400", "16588800", 0, 0},
		{"av1 PQ 1440p", "av1", playback.PQ, 2560, 1440, 12, "5.0", 0, "14745600", "29491200", 0, 0},
		{"av1 PQ 4K", "av1", playback.PQ, 3840, 2160, 13, "5.1", 0, "33177600", "66355200", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atZero.shim(t)
			s := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.
				FramedHDR(tc.width, tc.height, tc.level, "hevc", tc.codec, tc.transfer)
			cmd, err := Command(context.Background(), "/media/film.mkv", s, 0, t.TempDir(), "", nil, encoderFor(s), gpuDecode{})
			if err != nil {
				t.Fatalf("Command() error = %v", err)
			}
			joined := strings.Join(cmd.Args, " ")
			for _, forbidden := range []string{"tonemap", "zscale", "gbrpf32le", "bt709", "libx264", "-x264-params", "rtc=1"} {
				if strings.Contains(joined, forbidden) {
					t.Errorf("HDR args unexpectedly contain %q: %s", forbidden, joined)
				}
			}
			vf := after(cmd.Args, "-vf", 0)
			if !strings.HasSuffix(vf, ",format=yuv420p10le") {
				t.Errorf("-vf %q does not end with ,format=yuv420p10le", vf)
			}
			for _, strip := range []string{
				"sidedata=mode=delete:type=DYNAMIC_HDR_PLUS",
				"sidedata=mode=delete:type=DOVI_RPU_BUFFER",
				"sidedata=mode=delete:type=DOVI_METADATA",
			} {
				if !strings.Contains(vf, strip) {
					t.Errorf("-vf %q missing dynamic metadata strip %q", vf, strip)
				}
			}
			if got := after(cmd.Args, "-dolbyvision", 0); got != "0" {
				t.Errorf("-dolbyvision = %q, want 0", got)
			}

			switch tc.codec {
			case "hevc":
				wantRun := []string{"-c:v", "libx265", "-preset", "veryfast", "-tag:v", "hvc1", "-crf", "26", "-forced-idr", "1", "-dolbyvision", "0"}
				if !containsRun(cmd.Args, wantRun) {
					t.Errorf("x265 args missing %v in %v", wantRun, cmd.Args)
				}
				params := after(cmd.Args, "-x265-params", 0)
				wantParams := "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000:vbv-maxrate=" +
					strconv.FormatInt(tc.wantVBVMaxKbps, 10) + ":vbv-bufsize=" + strconv.FormatInt(tc.wantVBVBufKbps, 10) +
					":level-idc=" + tc.wantLevelFlag + ":high-tier=0:pools=" + strconv.Itoa(tc.wantPools) + ":log-level=error"
				if params != wantParams {
					t.Errorf("-x265-params = %q, want %q", params, wantParams)
				}
			case "av1":
				wantRun := []string{"-c:v", "libsvtav1", "-preset", "9", "-crf", "32", "-g", "100000", "-dolbyvision", "0"}
				if !containsRun(cmd.Args, wantRun) {
					t.Errorf("SVT-AV1 args missing %v in %v", wantRun, cmd.Args)
				}
				if got := after(cmd.Args, "-maxrate", 0); got != tc.wantMaxrate {
					t.Errorf("-maxrate = %q, want %s", got, tc.wantMaxrate)
				}
				if got := after(cmd.Args, "-bufsize", 0); got != tc.wantBufsize {
					t.Errorf("-bufsize = %q, want %s", got, tc.wantBufsize)
				}
				if got := after(cmd.Args, "-svtav1-params", 0); got != "scd=0:lp=2:mbr-overshoot-pct=10" {
					t.Errorf("-svtav1-params = %q, want scd=0:lp=2:mbr-overshoot-pct=10", got)
				}
				if got := after(cmd.Args, "-level", 0); got != tc.wantLevelFlag {
					t.Errorf("-level = %q, want %s", got, tc.wantLevelFlag)
				}
			}
		})
	}
}

// Prepared 10-bit HDR re-encodes apply each encoder's configured prepared
// preset and CRF while keeping pools/lp, level pinning, rate ceilings, and
// 10-bit side-data stripping unchanged; unconfigured prepared encoders,
// subtitle burn-ins, and mismatched encoders fail closed in Command.
func TestPreparedHDRReencodeCommandAndGuards(t *testing.T) {
	// Install the probe shim so Command can build a full command if a guard is
	// missing, ensuring every fail-closed check can genuinely fail.
	atZero.shim(t)
	for _, tc := range []struct {
		name       string
		codec      string
		transfer   string
		width      int
		height     int
		level      int
		wantPreset string
		wantCRF    string
		wantPools  int
	}{
		{"hevc PQ 4K prepared", "hevc", playback.PQ, 3840, 2160, 153, playback.PreparedHEVCPreset, playback.PreparedHEVCCRF, 8},
		{"hevc HLG 1080p prepared", "hevc", playback.HLG, 1920, 1080, 120, playback.PreparedHEVCPreset, playback.PreparedHEVCCRF, 4},
		{"av1 PQ 4K prepared", "av1", playback.PQ, 3840, 2160, 13, playback.PreparedAV1Preset, playback.PreparedAV1CRF, 0},
		{"av1 HLG 1080p prepared", "av1", playback.HLG, 1920, 1080, 8, playback.PreparedAV1Preset, playback.PreparedAV1CRF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.
				FramedHDR(tc.width, tc.height, tc.level, "hevc", tc.codec, tc.transfer)
			s.Prepared = true
			cmd, err := Command(context.Background(), "/media/film.mkv", s, 0, t.TempDir(), "", nil, encoderFor(s), gpuDecode{})
			if err != nil {
				t.Fatalf("prepared %s HDR Command() error = %v", tc.codec, err)
			}
			if got := after(cmd.Args, "-preset", 0); got != tc.wantPreset {
				t.Errorf("-preset = %q, want %q", got, tc.wantPreset)
			}
			if got := after(cmd.Args, "-crf", 0); got != tc.wantCRF {
				t.Errorf("-crf = %q, want %q", got, tc.wantCRF)
			}
			if tc.codec == "hevc" {
				params := after(cmd.Args, "-x265-params", 0)
				if !strings.Contains(params, ":pools="+strconv.Itoa(tc.wantPools)+":") {
					t.Errorf("-x265-params = %q, missing deterministic pools=%d", params, tc.wantPools)
				}
			} else {
				if got := after(cmd.Args, "-svtav1-params", 0); got != "scd=0:lp=2:mbr-overshoot-pct=10" {
					t.Errorf("-svtav1-params = %q, want scd=0:lp=2:mbr-overshoot-pct=10", got)
				}
			}
		})
	}
	// An HDR encoder without configured prepared preset/CRF fails closed.
	unconfigured := x265
	unconfigured.preparedPreset, unconfigured.preparedCRF = "", ""
	prepSpec := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.
		FramedHDR(1920, 1080, 120, "hevc", "hevc", playback.PQ)
	prepSpec.Prepared = true
	if cmd, err := Command(context.Background(), "/media/film.mkv", prepSpec, 0, t.TempDir(), "", nil, unconfigured, gpuDecode{}); err == nil || cmd != nil || !strings.Contains(err.Error(), "prepared 10-bit HDR re-encode is not configured") {
		t.Errorf("unconfigured prepared HDR Command = (%v, %v), want error and nil cmd", cmd, err)
	}
	// Burning subtitles (text ASS or image overlay) into a 10-bit HDR re-encode
	// fails closed until 10-bit overlay is implemented.
	hdrLevels := map[string]int{"hevc": 120, "av1": 8}
	subIdx := 2
	for _, codec := range []string{"hevc", "av1"} {
		t.Run("subtitle-text/"+codec, func(t *testing.T) {
			s := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160, Subtitle: &subIdx}.
				FramedHDR(1920, 1080, hdrLevels[codec], "hevc", codec, playback.PQ)
			cmd, err := Command(context.Background(), "/media/film.mkv", s, 0, t.TempDir(), sampleASS, nil, encoderFor(s), gpuDecode{})
			if err == nil || cmd != nil || !strings.Contains(err.Error(), "burning subtitles into a 10-bit HDR re-encode is not supported") {
				t.Errorf("text-subtitled %s HDR Command = (%v, %v), want HDR subtitle error and nil cmd", codec, cmd, err)
			}
		})
		t.Run("subtitle-image/"+codec, func(t *testing.T) {
			s := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160, Subtitle: &subIdx}.
				FramedHDR(1920, 1080, hdrLevels[codec], "hevc", codec, playback.PQ)
			cmd, err := Command(context.Background(), "/media/film.mkv", s, 0, t.TempDir(), "", &playback.Stream{Index: subIdx}, encoderFor(s), gpuDecode{})
			if err == nil || cmd != nil || !strings.Contains(err.Error(), "burning subtitles into a 10-bit HDR re-encode is not supported") {
				t.Errorf("image-subtitled %s HDR Command = (%v, %v), want HDR subtitle error and nil cmd", codec, cmd, err)
			}
		})
	}
	// Passing x264 for an HDR spec also fails closed.
	s := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.
		FramedHDR(1920, 1080, 120, "hevc", "hevc", playback.PQ)
	if cmd, err := Command(context.Background(), "/media/film.mkv", s, 0, t.TempDir(), "", nil, x264, gpuDecode{}); err == nil || cmd != nil || !strings.Contains(err.Error(), "HDR spec wants hevc encoder") {
		t.Errorf("HDR spec with x264 encoder = (%v, %v), want encoder mismatch error and nil cmd", cmd, err)
	}
}

// x265 holds back 2 frames (bframes=2, closed GOP) and SVT-AV1 holds back 0
// frames (pts == dts), so seamPlan computes the matching audio cut for each.
func TestHDRLiveEncodersPinReorderFrames(t *testing.T) {
	if x265.reorderFrames != 2 {
		t.Errorf("x265.reorderFrames = %d, want 2", x265.reorderFrames)
	}
	if svtAV1.reorderFrames != 0 {
		t.Errorf("svtAV1.reorderFrames = %d, want 0", svtAV1.reorderFrames)
	}
	_, x264AAC, x264Drop := seamPlan(x264, 0, ntsc, 20.02, -1024, false, 5)
	_, x265AAC, x265Drop := seamPlan(x265, 0, ntsc, 20.02, -1024, false, 5)
	_, _, av1Drop := seamPlan(svtAV1, 0, ntsc, 20.02, -1024, false, 5)
	if seconds(x265AAC) != seconds(x264AAC) || x265Drop != x264Drop {
		t.Errorf("x265 seamPlan (%s, %s) != x264 (%s, %s)", seconds(x265AAC), x265Drop, seconds(x264AAC), x264Drop)
	}
	if av1Drop == x264Drop {
		t.Errorf("svtAV1 reorderFrames=0 produced same audio drop as reorderFrames=2: %s", av1Drop)
	}
	if !slices.Contains([]string{`noise=drop=lt(pts\,961536)`}, av1Drop) {
		t.Errorf("svtAV1 drop = %s, want noise=drop=lt(pts\\,961536)", av1Drop)
	}
}
