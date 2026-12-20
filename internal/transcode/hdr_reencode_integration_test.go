//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func runLiveHDR(t *testing.T, input string, spec playback.Spec, start int) string {
	t.Helper()
	dir := t.TempDir()
	cmd, err := Command(context.Background(), input, spec, start, dir, "", nil, encoderFor(spec), gpuDecode{})
	if err != nil {
		t.Fatalf("Command() error = %v", err)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", cmd.Args, err, out)
	}
	return dir
}

func hdrLiveSpec(width, height int, fps float64, sourceCodec, videoCodec, transfer string) playback.Spec {
	var level int
	if videoCodec == "hevc" {
		level, _ = playback.HEVCLevelFor(width, height, fps, int64(width)*int64(height)*playback.HDRBitsPerPixel)
	} else {
		level, _ = playback.AV1LevelFor(width, height, fps, int64(width)*int64(height)*playback.HDRBitsPerPixel)
	}
	return playback.Spec{
		Item: "11111111222233334444555555555555", Source: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ETag: "etag",
		AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: height,
	}.FramedHDR(width, height, level, sourceCodec, videoCodec, transfer)
}

type probeMetadata struct {
	Streams []struct {
		CodecName      string `json:"codec_name"`
		Profile        string `json:"profile"`
		PixFmt         string `json:"pix_fmt"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		SAR            string `json:"sample_aspect_ratio"`
		ColorPrimaries string `json:"color_primaries"`
		ColorTransfer  string `json:"color_transfer"`
		ColorSpace     string `json:"color_space"`
		ColorRange     string `json:"color_range"`
		SideDataList   []struct {
			Type string `json:"side_data_type"`
		} `json:"side_data_list"`
	} `json:"streams"`
	Frames []struct {
		PixFmt       string `json:"pix_fmt"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		KeyFrame     int    `json:"key_frame"`
		SideDataList []struct {
			Type        string `json:"side_data_type"`
			RedX        string `json:"red_x"`
			RedY        string `json:"red_y"`
			GreenX      string `json:"green_x"`
			GreenY      string `json:"green_y"`
			BlueX       string `json:"blue_x"`
			BlueY       string `json:"blue_y"`
			WhitePointX string `json:"white_point_x"`
			WhitePointY string `json:"white_point_y"`
			MinLum      string `json:"min_luminance"`
			MaxLum      string `json:"max_luminance"`
			MaxContent  int    `json:"max_content"`
			MaxAverage  int    `json:"max_average"`
		} `json:"side_data_list"`
	} `json:"frames"`
}

func probeHDRFile(t *testing.T, path string) probeMetadata {
	t.Helper()
	out := run(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_streams", "-show_frames", "-read_intervals", "%+#4", "-of", "json", path)
	var parsed probeMetadata
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("ffprobe parse %s: %v\n%s", path, err, out)
	}
	return parsed
}

func parseRational(t *testing.T, s string) float64 {
	t.Helper()
	num, den, ok := strings.Cut(s, "/")
	if !ok {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("parse rational %q: %v", s, err)
		}
		return v
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d == 0 {
		t.Fatalf("parse rational %q", s)
	}
	return n / d
}

// Live-grid 10-bit HDR re-encodes (HEVC x265 and AV1 SVT-AV1) across PQ, HLG,
// HDR10+, and Dolby Vision 8.1 produce decodable 10-bit BT.2020 Main 10 / Main
// streams with hvc1/av01 sample entries, preserve static HDR10 mastering
// display and content light level metadata (within fixed-point tolerance) while
// adding none to HLG, and strip dynamic HDR10+ SEI and Dolby Vision RPUs/boxes.
func TestHDRLiveReencodeMediaPropertiesAndMetadata(t *testing.T) {
	testenv.FFmpeg(t)
	cases := []struct {
		name       string
		film       testenv.HDRFilm
		transfer   string
		wantStatic bool
	}{
		{"pq hdr10", testenv.HDRFilm{Base: "pq", Seconds: 4}, playback.PQ, true},
		{"hlg", testenv.HDRFilm{Base: "hlg", Seconds: 4}, playback.HLG, false},
		{"hdr10+", testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 4}, playback.PQ, true},
		{"dv 8.1", testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 4}, playback.PQ, true},
	}
	for _, tc := range cases {
		input := filepath.Join(t.TempDir(), "src.mp4")
		if err := testenv.MakeHDRFilm(input, tc.film); err != nil {
			t.Fatalf("MakeHDRFilm(%s): %v", tc.name, err)
		}
		for _, codec := range []string{"hevc", "av1"} {
			t.Run(tc.name+"/"+codec, func(t *testing.T) {
				s := hdrLiveSpec(640, 360, 24, "hevc", codec, tc.transfer)
				dir := runLiveHDR(t, input, s, 0)

				initBytes := readFile(t, filepath.Join(dir, "init.mp4"))
				if codec == "hevc" {
					if !bytes.Contains(initBytes, []byte("hvc1")) || bytes.Contains(initBytes, []byte("hev1")) {
						t.Error("HEVC init.mp4 does not use hvc1 sample entry")
					}
				} else if !bytes.Contains(initBytes, []byte("av01")) {
					t.Error("AV1 init.mp4 does not use av01 sample entry")
				}
				if bytes.Contains(initBytes, []byte("dvcC")) || bytes.Contains(initBytes, []byte("dvvC")) {
					t.Error("HDR re-encode init.mp4 kept Dolby Vision configuration box")
				}

				joined := join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, "0.m4s"))
				// Decode whole segment with ffmpeg to verify bitstream integrity.
				run(t, "ffmpeg", "-nostdin", "-v", "error", "-i", joined, "-f", "null", "-")

				meta := probeHDRFile(t, joined)
				if len(meta.Streams) != 1 {
					t.Fatalf("streams = %d, want 1", len(meta.Streams))
				}
				st := meta.Streams[0]
				wantProfile := map[string]string{"hevc": "Main 10", "av1": "Main"}[codec]
				if st.CodecName != codec || st.Profile != wantProfile || st.PixFmt != "yuv420p10le" ||
					st.Width != 640 || st.Height != 360 ||
					st.ColorTransfer != tc.transfer || st.ColorPrimaries != "bt2020" ||
					st.ColorSpace != "bt2020nc" || st.ColorRange != "tv" {
					t.Errorf("stream = %+v, want %s %s yuv420p10le 640x360 %s/bt2020/bt2020nc/tv", st, codec, wantProfile, tc.transfer)
				}
				for _, sd := range st.SideDataList {
					if strings.Contains(sd.Type, "DOVI") || strings.Contains(sd.Type, "2094-40") {
						t.Errorf("stream retained dynamic HDR side data: %q", sd.Type)
					}
				}
				if len(meta.Frames) == 0 {
					t.Fatal("ffprobe returned no frames")
				}
				sawMDCV, sawCLL := false, false
				for i, f := range meta.Frames {
					if f.PixFmt != "yuv420p10le" || f.Width != 640 || f.Height != 360 {
						t.Errorf("frame %d = %s %dx%d, want yuv420p10le 640x360", i, f.PixFmt, f.Width, f.Height)
					}
					for _, sd := range f.SideDataList {
						if strings.Contains(sd.Type, "DOVI") || strings.Contains(sd.Type, "Dolby Vision") || strings.Contains(sd.Type, "2094-40") {
							t.Errorf("frame %d retained dynamic HDR side data: %q", i, sd.Type)
						}
						switch sd.Type {
						case "Mastering display metadata":
							sawMDCV = true
							if math.Abs(parseRational(t, sd.RedX)-0.68) > 0.002 ||
								math.Abs(parseRational(t, sd.GreenY)-0.69) > 0.002 ||
								math.Abs(parseRational(t, sd.MaxLum)-1000.0) > 1.0 ||
								math.Abs(parseRational(t, sd.MinLum)-0.0001) > 0.0005 {
								t.Errorf("MDCV values out of tolerance: %+v", sd)
							}
						case "Content light level metadata":
							sawCLL = true
							if sd.MaxContent != 1000 || sd.MaxAverage != 400 {
								t.Errorf("CLL = (%d, %d), want (1000, 400)", sd.MaxContent, sd.MaxAverage)
							}
						}
					}
				}
				if tc.wantStatic && (!sawMDCV || !sawCLL) {
					t.Errorf("static HDR10 metadata missing: MDCV=%v CLL=%v", sawMDCV, sawCLL)
				}
				if !tc.wantStatic && (sawMDCV || sawCLL) {
					t.Errorf("HLG unexpectedly gained static metadata: MDCV=%v CLL=%v", sawMDCV, sawCLL)
				}
			})
		}
	}
}

// Odd-height scope output (1920x804, where SVT-AV1 pads internally to 808)
// decodes as exact 1920x804 with square pixels (SAR 1:1) on both encoders.
func TestHDRLiveReencodeOddHeightPreservesGeometryAndSquarePixels(t *testing.T) {
	testenv.FFmpeg(t)
	src := filepath.Join(t.TempDir(), "scope.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1920x804:rate=24:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=24:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
		"-c:a", "aac", src)

	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			s := hdrLiveSpec(1920, 804, 24, "hevc", codec, playback.PQ)
			dir := runLiveHDR(t, src, s, 0)
			joined := join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, "0.m4s"))
			meta := probeHDRFile(t, joined)
			if len(meta.Streams) != 1 || len(meta.Frames) == 0 {
				t.Fatalf("unexpected probe: %+v", meta)
			}
			st := meta.Streams[0]
			if st.Width != 1920 || st.Height != 804 || (st.SAR != "1:1" && st.SAR != "") {
				t.Errorf("stream geometry = %dx%d SAR %q, want 1920x804 SAR 1:1", st.Width, st.Height, st.SAR)
			}
			if meta.Frames[0].Width != 1920 || meta.Frames[0].Height != 804 {
				t.Errorf("decoded frame = %dx%d, want 1920x804", meta.Frames[0].Width, meta.Frames[0].Height)
			}
		})
	}
}

// Restarting a live-grid 10-bit HDR re-encode at segment N produces identical
// video frame PTS, keyframe flags, and audio packet PTS to an uninterrupted
// run from segment 0 on both fractional (24000/1001) and integer (25) fps.
func TestHDRLiveReencodeRestartSplicesCleanly(t *testing.T) {
	testenv.FFmpeg(t)
	for _, rate := range []string{"24000/1001", "25"} {
		src := filepath.Join(t.TempDir(), "splice.mp4")
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=640x360:rate=%s:duration=12", rate),
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
			"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
			"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
			"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
			"-c:a", "aac", src)

		fps := 25.0
		if rate == "24000/1001" {
			fps = 24000.0 / 1001.0
		}
		for _, codec := range []string{"hevc", "av1"} {
			t.Run(rate+"/"+codec, func(t *testing.T) {
				s := hdrLiveSpec(640, 360, fps, "hevc", codec, playback.PQ)
				whole := runLiveHDR(t, src, s, 0)
				for _, restart := range []int{1, 2} {
					resumed := runLiveHDR(t, src, s, restart)
					for n := restart; n < 3; n++ {
						want := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, fmt.Sprintf("%d.m4s", n)))
						got := join(t, filepath.Join(resumed, "init.mp4"), filepath.Join(resumed, fmt.Sprintf("%d.m4s", n)))
						compare(t, fmt.Sprintf("restart %d seg %d video", restart, n),
							times(t, want, "v:0", "frame=pts_time"), times(t, got, "v:0", "frame=pts_time"), 0.001)
						if meta := probeHDRFile(t, got); len(meta.Frames) == 0 || meta.Frames[0].KeyFrame != 1 {
							t.Errorf("restart %d seg %d does not start with a keyframe", restart, n)
						}
						if n < 2 {
							compare(t, fmt.Sprintf("restart %d seg %d audio", restart, n),
								times(t, want, "a:0", "packet=pts_time"), times(t, got, "a:0", "packet=pts_time"), 0.0005)
						}
					}
				}
			})
		}
	}
}

// findMP4BoxPayload returns the payload bytes of the first box with fourcc in data.
func findMP4BoxPayload(data []byte, fourcc string) ([]byte, bool) {
	tag := []byte(fourcc)
	for at := 0; at+8 <= len(data); {
		idx := bytes.Index(data[at:], tag)
		if idx < 0 {
			return nil, false
		}
		pos := at + idx
		if pos >= 4 {
			size := int(binary.BigEndian.Uint32(data[pos-4 : pos]))
			if size >= 8 && pos-4+size <= len(data) {
				return data[pos+4 : pos-4+size], true
			}
		}
		at = pos + 4
	}
	return nil, false
}

// Both x265 (high-tier=0 + level-idc) and SVT-AV1 (-level) write Main-tier
// levels in init.mp4 (hvcC / av1C) matching StreamInf's CODECS across 1080p
// (L4.0/L4.1), 1440p (L5.0), and 4K (L5.1 at 4 bpp/s and L5.2 at 49.77 Mbps).
func TestHDRLiveReencodeLevelSignalingMatchesCodecString(t *testing.T) {
	testenv.FFmpeg(t)
	for _, tc := range []struct {
		name     string
		w, h     int
		fps      int
		bitrate  int64 // 0 for default 4 bpp/s
		wantHEVC byte  // general_level_idc
		wantAV1  byte  // seq_level_idx_0
	}{
		{"1080p24", 1920, 1080, 24, 0, 120, 8},
		{"1080p60", 1920, 1080, 60, 0, 123, 9},
		{"1440p24", 2560, 1440, 24, 0, 150, 12},
		{"4K24", 3840, 2160, 24, 0, 153, 13},
		{"4K24-L52", 3840, 2160, 24, 49_766_400, 156, 14},
	} {
		src := filepath.Join(t.TempDir(), tc.name+".mp4")
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d:duration=1", tc.w, tc.h, tc.fps),
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
			"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
			"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
			"-x265-params", "keyint=60:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
			"-c:a", "aac", src)

		t.Run(tc.name+"/hevc", func(t *testing.T) {
			s := hdrLiveSpec(tc.w, tc.h, float64(tc.fps), "hevc", "hevc", playback.PQ)
			if tc.bitrate > 0 {
				lvl, _ := playback.HEVCLevelFor(tc.w, tc.h, float64(tc.fps), tc.bitrate)
				s.VideoBitrate, s.Level = tc.bitrate, lvl
			}
			dir := runLiveHDR(t, src, s, 0)
			init := readFile(t, filepath.Join(dir, "init.mp4"))
			hvcc, ok := findMP4BoxPayload(init, "hvcC")
			if !ok || len(hvcc) < 13 {
				t.Fatalf("no valid hvcC box in init.mp4 (ok=%v len=%d)", ok, len(hvcc))
			}
			tier := (hvcc[1] >> 5) & 1
			profile := hvcc[1] & 0x1f
			levelIDC := hvcc[12]
			if tier != 0 || profile != 2 || levelIDC != tc.wantHEVC {
				t.Errorf("hvcC tier=%d profile=%d level_idc=%d, want Main(0) Main10(2) L%d", tier, profile, levelIDC, tc.wantHEVC)
			}
			wantCodec := fmt.Sprintf("hvc1.2.4.L%d.B0", levelIDC)
			if got := playback.HDRLevelCodec("hevc", s.Level); got != wantCodec {
				t.Errorf("HDRLevelCodec = %q, want %q", got, wantCodec)
			}
		})

		t.Run(tc.name+"/av1", func(t *testing.T) {
			s := hdrLiveSpec(tc.w, tc.h, float64(tc.fps), "hevc", "av1", playback.PQ)
			if tc.bitrate > 0 {
				lvl, _ := playback.AV1LevelFor(tc.w, tc.h, float64(tc.fps), tc.bitrate)
				s.VideoBitrate, s.Level = tc.bitrate, lvl
			}
			dir := runLiveHDR(t, src, s, 0)
			init := readFile(t, filepath.Join(dir, "init.mp4"))
			av1c, ok := findMP4BoxPayload(init, "av1C")
			if !ok || len(av1c) < 3 {
				t.Fatalf("no valid av1C box in init.mp4 (ok=%v len=%d)", ok, len(av1c))
			}
			profile := (av1c[1] >> 5) & 0x7
			levelIdx := av1c[1] & 0x1f
			tier := (av1c[2] >> 7) & 1
			highBitdepth := (av1c[2] >> 6) & 1
			if profile != 0 || tier != 0 || highBitdepth != 1 || levelIdx != tc.wantAV1 {
				t.Errorf("av1C profile=%d tier=%d highBitdepth=%d seq_level_idx_0=%d, want 0/0/1/%d",
					profile, tier, highBitdepth, levelIdx, tc.wantAV1)
			}
			wantCodec := fmt.Sprintf("av01.0.%02dM.10", levelIdx)
			if got := playback.HDRLevelCodec("av1", s.Level); got != wantCodec {
				t.Errorf("HDRLevelCodec = %q, want %q", got, wantCodec)
			}
		})
	}
}

// A 4K 10-bit PQ live-grid re-encode (SVT-AV1 and x265) splices cleanly across
// a restart at segment 1 with byte-identical init.mp4 and zero PTS drift, and
// bounds high-entropy 4K noise inside VBV and CapHolds (+25%) at 4 bpp/s.
func TestHDRLiveReencode4KRestartSpliceAndRateCeiling(t *testing.T) {
	testenv.FFmpeg(t)
	spliceSrc := filepath.Join(t.TempDir(), "4k_splice.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
		"-c:a", "aac", spliceSrc)

	for _, codec := range []string{"av1", "hevc"} {
		t.Run("splice/"+codec, func(t *testing.T) {
			s := hdrLiveSpec(3840, 2160, 24, "hevc", codec, playback.PQ)
			whole := runLiveHDR(t, spliceSrc, s, 0)
			resumed := runLiveHDR(t, spliceSrc, s, 1)
			if !bytes.Equal(readFile(t, filepath.Join(whole, "init.mp4")), readFile(t, filepath.Join(resumed, "init.mp4"))) {
				t.Errorf("4K %s restart init.mp4 differs from run-from-start", codec)
			}
			want := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, "1.m4s"))
			got := join(t, filepath.Join(resumed, "init.mp4"), filepath.Join(resumed, "1.m4s"))
			compare(t, "4K restart seg 1 video",
				times(t, want, "v:0", "frame=pts_time"), times(t, got, "v:0", "frame=pts_time"), 0.001)
			if meta := probeHDRFile(t, got); len(meta.Frames) == 0 || meta.Frames[0].KeyFrame != 1 {
				t.Errorf("4K %s restart seg 1 does not start with a keyframe", codec)
			}
			spliced := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, "0.m4s"), filepath.Join(resumed, "1.m4s"))
			if warnings := bytes.TrimSpace([]byte(run(t, "ffmpeg", "-nostdin", "-v", "warning", "-i", spliced, "-f", "null", "-"))); len(warnings) > 0 {
				t.Errorf("4K %s spliced decoder warnings:\n%s", codec, warnings)
			}
		})
	}

	noiseSrc := filepath.Join(t.TempDir(), "4k_noise.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=4,noise=alls=45:allf=t+u",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-crf", "16", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
		"-c:a", "aac", noiseSrc)

	const vb = int64(3840 * 2160 * playback.HDRBitsPerPixel) // 33,177,600 bps
	const ab = int64(192_000)
	const containerAllowance = int64(256 * 1024)
	vbvBound := (4*vb+2*vb+4*ab)/8 + containerAllowance
	capBound := (4*(vb+ab)/8)*125/100 + containerAllowance
	for _, codec := range []string{"av1", "hevc"} {
		t.Run("cap/"+codec, func(t *testing.T) {
			s := hdrLiveSpec(3840, 2160, 24, "hevc", codec, playback.PQ)
			dir := runLiveHDR(t, noiseSrc, s, 0)
			info, err := os.Stat(filepath.Join(dir, "0.m4s"))
			if err != nil {
				t.Fatalf("segment 0 missing: %v", err)
			}
			if info.Size() > vbvBound || info.Size() > capBound {
				t.Errorf("4K %s capped segment 0 = %d B, exceeds bounds (VBV %d B, CapHolds+25%% %d B)",
					codec, info.Size(), vbvBound, capBound)
			}
		})
	}
}

// Prepared 4K 10-bit HDR renditions (both SVT-AV1 and x265) pass 10-bit color,
// Main-tier Level 5.1 signaling, static HDR10 metadata preservation (and none
// added to HLG), HDR10+/DV dynamic metadata stripping, 0 ms restart splice,
// and keep total stored bytes <= preparedCeiling under 4 bpp/s.
func TestPrepared4KHDRMediaPropertiesLevelsSpliceAndCeiling(t *testing.T) {
	testenv.FFmpeg(t)
	pq4k := filepath.Join(t.TempDir(), "prepared_4k_pq.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=8,noise=alls=10:allf=t+u",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-c:a", "aac", "-b:a", "192k", pq4k)

	hlg4k := filepath.Join(t.TempDir(), "prepared_4k_hlg.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=arib-std-b67",
		"-c:a", "aac", "-b:a", "192k", hlg4k)

	dv81 := filepath.Join(t.TempDir(), "prepared_dv81.mp4")
	if err := testenv.MakeHDRFilm(dv81, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 4}); err != nil {
		t.Fatalf("MakeHDRFilm(dv81): %v", err)
	}
	hdr10Plus := filepath.Join(t.TempDir(), "prepared_hdr10plus.mp4")
	if err := testenv.MakeHDRFilm(hdr10Plus, testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 4}); err != nil {
		t.Fatalf("MakeHDRFilm(hdr10+): %v", err)
	}

	for _, codec := range []string{"av1", "hevc"} {
		t.Run("4k-pq/"+codec, func(t *testing.T) {
			s := hdrLiveSpec(3840, 2160, 24, "hevc", codec, playback.PQ)
			s.Prepared = true
			s.LengthMs = 8_000
			whole := runLiveHDR(t, pq4k, s, 0)
			resumed := runLiveHDR(t, pq4k, s, 1)

			initBytes := readFile(t, filepath.Join(whole, "init.mp4"))
			if !bytes.Equal(initBytes, readFile(t, filepath.Join(resumed, "init.mp4"))) {
				t.Errorf("prepared 4K %s restart init.mp4 differs from run-from-start", codec)
			}
			// Check Main-tier Level 5.1 box signaling.
			if codec == "hevc" {
				hvcc, ok := findMP4BoxPayload(initBytes, "hvcC")
				if !ok || len(hvcc) < 13 || (hvcc[1]>>5)&1 != 0 || hvcc[1]&0x1f != 2 || hvcc[12] != 153 {
					t.Errorf("prepared 4K HEVC hvcC mismatch (ok=%v)", ok)
				}
			} else {
				av1c, ok := findMP4BoxPayload(initBytes, "av1C")
				if !ok || len(av1c) < 3 || (av1c[1]>>5)&0x7 != 0 || av1c[1]&0x1f != 13 || (av1c[2]>>7)&1 != 0 || (av1c[2]>>6)&1 != 1 {
					t.Errorf("prepared 4K AV1 av1C mismatch (ok=%v)", ok)
				}
			}
			// Check stored bytes <= preparedCeiling under 4 bpp/s.
			var storedBytes int64
			for _, name := range []string{"init.mp4", "0.m4s", "1.m4s"} {
				info, err := os.Stat(filepath.Join(whole, name))
				if err != nil {
					t.Fatalf("missing %s: %v", name, err)
				}
				storedBytes += info.Size()
			}
			if ceiling := preparedCeiling(s); storedBytes > ceiling {
				t.Errorf("prepared 4K %s stored bytes %d > preparedCeiling %d", codec, storedBytes, ceiling)
			}
			// Verify 10-bit PQ, static MDCV+CLL parity, and 0 ms restart splice.
			wantSeg1 := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, "1.m4s"))
			gotSeg1 := join(t, filepath.Join(resumed, "init.mp4"), filepath.Join(resumed, "1.m4s"))
			compare(t, "prepared 4K restart seg 1 video",
				times(t, wantSeg1, "v:0", "frame=pts_time"), times(t, gotSeg1, "v:0", "frame=pts_time"), 0.001)
			meta := probeHDRFile(t, wantSeg1)
			if len(meta.Streams) != 1 || len(meta.Frames) == 0 {
				t.Fatalf("unexpected probe: %+v", meta)
			}
			st := meta.Streams[0]
			if st.PixFmt != "yuv420p10le" || st.Width != 3840 || st.Height != 2160 ||
				st.ColorTransfer != playback.PQ || st.ColorPrimaries != "bt2020" || st.ColorSpace != "bt2020nc" || st.ColorRange != "tv" {
				t.Errorf("prepared 4K %s stream = %+v", codec, st)
			}
			sawMDCV, sawCLL := false, false
			for _, sd := range meta.Frames[0].SideDataList {
				switch sd.Type {
				case "Mastering display metadata":
					sawMDCV = true
				case "Content light level metadata":
					sawCLL = true
					if sd.MaxContent != 1000 || sd.MaxAverage != 400 {
						t.Errorf("prepared 4K %s CLL = (%d,%d), want (1000,400)", codec, sd.MaxContent, sd.MaxAverage)
					}
				}
			}
			if !sawMDCV || !sawCLL {
				t.Errorf("prepared 4K %s missing static metadata: MDCV=%v CLL=%v", codec, sawMDCV, sawCLL)
			}
			spliced := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, "0.m4s"), filepath.Join(resumed, "1.m4s"))
			if warnings := bytes.TrimSpace([]byte(run(t, "ffmpeg", "-nostdin", "-v", "warning", "-i", spliced, "-f", "null", "-"))); len(warnings) > 0 {
				t.Errorf("prepared 4K %s spliced decoder warnings:\n%s", codec, warnings)
			}
		})

		t.Run("4k-hlg/"+codec, func(t *testing.T) {
			s := hdrLiveSpec(3840, 2160, 24, "hevc", codec, playback.HLG)
			s.Prepared = true
			s.LengthMs = 4_000
			dir := runLiveHDR(t, hlg4k, s, 0)
			joined := join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, "0.m4s"))
			meta := probeHDRFile(t, joined)
			if len(meta.Streams) != 1 || meta.Streams[0].ColorTransfer != playback.HLG || meta.Streams[0].PixFmt != "yuv420p10le" {
				t.Fatalf("prepared 4K HLG %s stream = %+v", codec, meta.Streams)
			}
			for _, sd := range meta.Frames[0].SideDataList {
				if sd.Type == "Mastering display metadata" || sd.Type == "Content light level metadata" {
					t.Errorf("prepared 4K HLG %s gained static metadata %q", codec, sd.Type)
				}
			}
		})

		for name, src := range map[string]string{"dv81": dv81, "hdr10plus": hdr10Plus} {
			t.Run(name+"/"+codec, func(t *testing.T) {
				s := hdrLiveSpec(640, 360, 24, "hevc", codec, playback.PQ)
				s.Prepared = true
				s.LengthMs = 4_000
				dir := runLiveHDR(t, src, s, 0)
				initBytes := readFile(t, filepath.Join(dir, "init.mp4"))
				if bytes.Contains(initBytes, []byte("dvcC")) || bytes.Contains(initBytes, []byte("dvvC")) {
					t.Errorf("prepared %s %s retained Dolby Vision box", name, codec)
				}
				joined := join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, "0.m4s"))
				meta := probeHDRFile(t, joined)
				for _, sd := range meta.Streams[0].SideDataList {
					if strings.Contains(sd.Type, "DOVI") || strings.Contains(sd.Type, "2094-40") {
						t.Errorf("prepared %s %s stream retained dynamic metadata %q", name, codec, sd.Type)
					}
				}
				for _, sd := range meta.Frames[0].SideDataList {
					if strings.Contains(sd.Type, "DOVI") || strings.Contains(sd.Type, "Dolby Vision") || strings.Contains(sd.Type, "2094-40") {
						t.Errorf("prepared %s %s frame retained dynamic metadata %q", name, codec, sd.Type)
					}
				}
			})
		}

		// High-entropy VBV-saturating stress fixture: prepared rate-ceiling flags
		// must hold total stored bytes <= preparedCeiling + one VBV buffer (+64 KiB
		// container/init allowance), while removing the rate-ceiling flags at the
		// exact same prepared preset/CRF exceeds that bound (proving fail-first).
		t.Run("vbv-ceiling-stress/"+codec, func(t *testing.T) {
			noiseSrc := filepath.Join(t.TempDir(), "prepared_noise_pq.mp4")
			run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
				"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=12,noise=alls=45:allf=t+u",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
				"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
				"-c:v", "libx265", "-preset", "ultrafast", "-crf", "12", "-tag:v", "hvc1",
				"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
				"-c:a", "aac", noiseSrc)

			s := hdrLiveSpec(640, 360, 24, "hevc", codec, playback.PQ)
			s.Prepared = true
			s.LengthMs = 12_000
			dir := runLiveHDR(t, noiseSrc, s, 0)

			var storedBytes int64
			for _, name := range []string{"init.mp4", "0.m4s", "1.m4s", "2.m4s"} {
				info, err := os.Stat(filepath.Join(dir, name))
				if err != nil {
					t.Fatalf("missing %s: %v", name, err)
				}
				storedBytes += info.Size()
			}
			bufBits := 2 * s.VideoBitrate
			if codec == "hevc" {
				if maxCPB := playback.HEVCMaxCPBKbit(s.Level); maxCPB > 0 && bufBits > maxCPB*1000 {
					bufBits = maxCPB * 1000
				}
			}
			bound := preparedCeiling(s) + bufBits/8 + 64*1024
			if storedBytes > bound {
				t.Errorf("prepared %s VBV-saturated stored bytes %d > preparedCeiling+VBV bound %d (ceiling %d)",
					codec, storedBytes, bound, preparedCeiling(s))
			}

			uncapped := filepath.Join(t.TempDir(), "uncapped.mp4")
			var args []string
			if codec == "hevc" {
				args = []string{"-nostdin", "-v", "error", "-y", "-i", noiseSrc,
					"-vf", "format=yuv420p10le", "-c:v", "libx265",
					"-preset", playback.PreparedHEVCPreset, "-crf", playback.PreparedHEVCCRF,
					"-x265-params", "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000:pools=4:log-level=error",
					"-c:a", "aac", "-b:a", "192000", "-f", "mp4", uncapped}
			} else {
				args = []string{"-nostdin", "-v", "error", "-y", "-i", noiseSrc,
					"-vf", "format=yuv420p10le", "-c:v", "libsvtav1",
					"-preset", playback.PreparedAV1Preset, "-crf", playback.PreparedAV1CRF, "-g", "100000",
					"-svtav1-params", "scd=0:lp=2",
					"-c:a", "aac", "-b:a", "192000", "-f", "mp4", uncapped}
			}
			run(t, "ffmpeg", args...)
			info, err := os.Stat(uncapped)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() <= bound {
				t.Errorf("prepared %s uncapped noise bytes %d <= bound %d; stress fixture did not saturate VBV",
					codec, info.Size(), bound)
			}
		})
	}
}

// On a high-entropy 360p noisy stress fixture, every 4 s segment encoded with
// our rate-ceiling flags stays inside the VBV leaky-bucket and CapHolds (+25%)
// bounds, while removing the rate-ceiling flags exceeds those bounds (proving
// the test fails without rate capping).
func TestHDRLiveReencodeRateCeilingBoundsEverySegment(t *testing.T) {
	testenv.FFmpeg(t)
	src := filepath.Join(t.TempDir(), "noise_pq.mp4")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=12,noise=alls=45:allf=t+u",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-crf", "12", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
		"-c:a", "aac", src)

	const vb = int64(640 * 360 * playback.HDRBitsPerPixel) // 921,600 bps
	const ab = int64(192_000)
	const containerAllowance = int64(64 * 1024)
	// VBV leaky bucket: (4s * vb + 2s * vb + 4s * ab) / 8 + containerAllowance.
	vbvBound := (4*vb+2*vb+4*ab)/8 + containerAllowance
	// CapHolds +25%: 4s * (vb + ab) / 8 * 1.25 + containerAllowance.
	capBound := (4*(vb+ab)/8)*125/100 + containerAllowance

	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			s := hdrLiveSpec(640, 360, 24, "hevc", codec, playback.PQ)
			dir := runLiveHDR(t, src, s, 0)
			for n := range 3 {
				info, err := os.Stat(filepath.Join(dir, fmt.Sprintf("%d.m4s", n)))
				if err != nil {
					t.Fatalf("segment %d missing: %v", n, err)
				}
				if info.Size() > vbvBound || info.Size() > capBound {
					t.Errorf("%s capped segment %d = %d B, exceeds bounds (VBV %d B, CapHolds+25%% %d B)",
						codec, n, info.Size(), vbvBound, capBound)
				}
			}

			// Fail-first proof: without rate-ceiling flags, segment 0 exceeds the bound.
			uncapped := t.TempDir()
			var args []string
			if codec == "hevc" {
				args = []string{"-nostdin", "-v", "error", "-y", "-i", src, "-t", "4",
					"-vf", "format=yuv420p10le", "-c:v", "libx265", "-preset", "veryfast", "-crf", "26",
					"-x265-params", "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000:pools=4:log-level=error",
					"-c:a", "aac", "-b:a", "192000", "-f", "mp4", filepath.Join(uncapped, "uncapped.mp4")}
			} else {
				args = []string{"-nostdin", "-v", "error", "-y", "-i", src, "-t", "4",
					"-vf", "format=yuv420p10le", "-c:v", "libsvtav1", "-preset", "9", "-crf", "32", "-g", "100000",
					"-svtav1-params", "scd=0:lp=2",
					"-c:a", "aac", "-b:a", "192000", "-f", "mp4", filepath.Join(uncapped, "uncapped.mp4")}
			}
			run(t, "ffmpeg", args...)
			info, err := os.Stat(filepath.Join(uncapped, "uncapped.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() <= vbvBound {
				t.Errorf("%s uncapped noise segment = %d B <= VBV bound %d B; stress fixture did not exceed cap",
					codec, info.Size(), vbvBound)
			}
		})
	}
}

// Calm-then-burst 10-bit PQ content (grey alternating with heavy temporal
// noise, matching data_cap_integration_test.go's mixedMotion and wantUnderCap)
// must stay under the smallest admitted data cap (4 bpp/s + 192 kbps audio,
// +25% CapHolds headroom) across every segment and every rolling 4 s window at
// both 640x360 (1,392,000 bit/s) and 1920x1080 (10,608,000 bit/s).
func TestHDRLiveReencodeMixedMotionStaysUnderSmallestAdmittedCap(t *testing.T) {
	testenv.FFmpeg(t)
	for _, shape := range []struct {
		name          string
		width, height int
		capBitrate    int64
	}{
		{"640x360", 640, 360, 1_392_000},
		{"1920x1080", 1920, 1080, 10_608_000},
	} {
		src := filepath.Join(t.TempDir(), "mixed_"+shape.name+".mp4")
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("color=c=gray:s=%dx%d:r=24:d=16,noise=alls=60:allf=t:all_seed=17:enable='gte(mod(t,7),4)'", shape.width, shape.height),
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=16",
			"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
			"-c:v", "libx265", "-preset", "ultrafast", "-crf", "16", "-tag:v", "hvc1",
			"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084",
			"-c:a", "aac", src)

		limit := shape.capBitrate * 4 / 8
		for _, codec := range []string{"hevc", "av1"} {
			t.Run(shape.name+"/"+codec, func(t *testing.T) {
				s := hdrLiveSpec(shape.width, shape.height, 24, "hevc", codec, playback.PQ)
				dir := runLiveHDR(t, src, s, 0)
				initBytes := readFile(t, filepath.Join(dir, "init.mp4"))

				type pkt struct {
					at    float64
					bytes int64
				}
				var packets []pkt
				for idx := range 4 {
					seg := readFile(t, filepath.Join(dir, fmt.Sprintf("%d.m4s", idx)))
					delivered := int64(len(seg))
					if idx == 0 {
						delivered += int64(len(initBytes))
					}
					if delivered > limit {
						t.Errorf("%s %s segment %d = %d B, over cap limit %d B (%.1f%%)",
							shape.name, codec, idx, delivered, limit, 100*float64(delivered)/float64(limit))
					}
					joined := join(t, filepath.Join(dir, "init.mp4"), filepath.Join(dir, fmt.Sprintf("%d.m4s", idx)))
					out := run(t, "ffprobe", "-v", "error", "-show_entries", "packet=dts_time,size", "-of", "csv=p=0", joined)
					first := len(packets)
					var payload int64
					for _, line := range strings.Fields(out) {
						atStr, szStr, _ := strings.Cut(line, ",")
						at, errAt := strconv.ParseFloat(atStr, 64)
						sz, errSz := strconv.ParseInt(szStr, 10, 64)
						if errAt != nil || errSz != nil {
							t.Fatalf("ffprobe packet line %q", line)
						}
						packets = append(packets, pkt{at, sz})
						payload += sz
					}
					if first == len(packets) {
						t.Fatalf("segment %d had no packets", idx)
					}
					packets[first].bytes += delivered - payload
				}
				// Sort by DTS and check every rolling 4 s window.
				for i := 1; i < len(packets); i++ {
					for j := i; j > 0 && packets[j].at < packets[j-1].at; j-- {
						packets[j], packets[j-1] = packets[j-1], packets[j]
					}
				}
				var most, window int64
				end := 0
				for start := range packets {
					for end < len(packets) && packets[end].at < packets[start].at+4 {
						window += packets[end].bytes
						end++
					}
					if window > most {
						most = window
					}
					window -= packets[start].bytes
				}
				if most > limit {
					t.Errorf("%s %s worst 4 s window = %d B, over cap limit %d B (%.1f%%)",
						shape.name, codec, most, limit, 100*float64(most)/float64(limit))
				}
			})
		}
	}
}

// Reserve refuses >2176-line HDR live specs with JobNotPriced, refuses jobs
// when no worker runs at the current OutputVersion, and admits/shares 1440p
// and 4K HDR live specs strictly by worker cores and memory budgets, including
// helper chunking and seek-into-helper joining.
func TestHDRLiveReencodeReserveRefusals(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, nil)
	j := r.jobs(t)

	over4K := hdrLiveSpec(7680, 4320, 24, "hevc", "hevc", playback.PQ)
	admit, err := j.Reserve(ctx, Reservation{
		Spec: over4K, Start: 0, Segments: 3, Viewer: Viewer{PlaySessionID: psid(0), UserID: "u1", DeviceID: "d1", Item: over4K.Item}, UserID: "u1",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != playback.JobNotPriced {
		t.Errorf("8K HDR live Reserve reason = %q, want %q", admit.Reason, playback.JobNotPriced)
	}

	// Register a worker from an older output version (OutputVersion-1): a 10-bit HDR live job must be refused NoWorkerOfThisOutputVersion.
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, cores, slots, memory_budget, scratch_budget, output_version, seen_at)
		VALUES ('old-worker', 'worker', '', 8, 8, $1, $2, $3, now())`, int64(8)<<30, int64(8)<<30, playback.OutputVersion-1); err != nil {
		t.Fatal(err)
	}
	hd := hdrLiveSpec(1920, 1080, 24, "hevc", "av1", playback.PQ)
	admit, err = j.Reserve(ctx, Reservation{
		Spec: hd, Start: 0, Segments: 3, Viewer: Viewer{PlaySessionID: psid(0), UserID: "u1", DeviceID: "d1", Item: hd.Item}, UserID: "u1",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != playback.NoWorkerOfThisOutputVersion {
		t.Errorf("HDR live Reserve with only v%d worker = %q, want %q", playback.OutputVersion-1, admit.Reason, playback.NoWorkerOfThisOutputVersion)
	}

	// Default-sized 4-core / 3.2 GiB-budget worker cannot hold 4K AV1 HDR (3.7 GiB, 6.0 cores).
	fourKAV1 := hdrLiveSpec(3840, 2160, 24, "hevc", "av1", playback.PQ)
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, cores, slots, memory_budget, scratch_budget, output_version, seen_at)
		VALUES ('w-4g', 'worker', '', 4, 4, $1, $2, $3, now())`, int64(3296)*playback.MiB, int64(4)<<30, playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	admit, err = j.AdmitAt(ctx, fourKAV1, 0, "u1", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != playback.NoWorkerHasTheMemory {
		t.Errorf("4K AV1 HDR on 3.2 GiB worker = %q, want %q", admit.Reason, playback.NoWorkerHasTheMemory)
	}

	// Raising memory to 6 GiB on a single 4-core worker still refuses 4K AV1 HDR (6.0 > 4.0) with NoWorkerHoldsIt.
	r.exec(t, `UPDATE transcode_nodes SET memory_budget = $1 WHERE id = 'w-4g'`, int64(6)<<30)
	admit, err = j.AdmitAt(ctx, fourKAV1, 0, "u1", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("4K AV1 HDR on single 4-core 6 GiB worker = %q, want %q", admit.Reason, playback.NoWorkerHoldsIt)
	}

	// Adding a second 4-core 6 GiB worker admits 4K AV1 HDR shared (0.65 * 6.0 = 3.9 <= 4.0)
	// while 4K HEVC HDR (16.0 cores -> 10.4 shared) still refuses NoWorkerHoldsIt.
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, cores, slots, memory_budget, scratch_budget, output_version, seen_at)
		VALUES ('w-4g-2', 'worker', '', 4, 4, $1, $2, $3, now())`, int64(6)<<30, int64(4)<<30, playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	admit, err = j.AdmitAt(ctx, fourKAV1, 0, "u1", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != "" || admit.How != "shared" {
		t.Errorf("4K AV1 HDR on pair of 4-core 6 GiB workers = (%q, %q), want shared admission", admit.Reason, admit.How)
	}
	fourKHEVC := hdrLiveSpec(3840, 2160, 24, "hevc", "hevc", playback.PQ)
	admit, err = j.AdmitAt(ctx, fourKHEVC, 0, "u1", "d1")
	if err != nil {
		t.Fatal(err)
	}
	if admit.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("4K HEVC HDR on pair of 4-core 6 GiB workers = %q, want %q", admit.Reason, playback.NoWorkerHoldsIt)
	}

	// Helper chunking & seek-into-helper on 4K AV1 HDR: worker A runs chunk 0,
	// queues helper for chunk 1 [4..8), worker B claims it, and a viewer seeking
	// to segment 6 joins the running helper without starting a duplicate job.
	wa := &Worker{Pool: r.pool, ID: "w-4g", Cores: 4}
	wb := &Worker{Pool: r.pool, ID: "w-4g-2", Cores: 4}
	if !wa.chunked(claimed{Spec: fourKAV1}) {
		t.Fatal("4K AV1 HDR live re-encode must be chunked (!Copy && Recode == \"\")")
	}
	r.watchedBy(t, fourKAV1, "d1")
	own := r.addJob(t, fourKAV1, "running", "w-4g", false, 0)
	if done, err := wa.insertHelper(ctx, claimed{ID: own, Hash: fourKAV1.Hash(), Spec: fourKAV1, OutputVersion: playback.OutputVersion}, 1, 4); err != nil || !done {
		t.Fatalf("4K AV1 HDR insertHelper: done=%v err=%v", done, err)
	}
	helperID, ok := r.claimAs(t, wb)
	if !ok {
		t.Fatal("partner worker did not claim 4K AV1 HDR helper")
	}
	r.exec(t, `UPDATE transcode_jobs SET next_segment = 5 WHERE id = $1`, helperID)
	before := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, fourKAV1.Hash())
	gotID, _, err := j.ensure(ctx, fourKAV1, fourKAV1.Hash(), psid(1), 6, 0)
	if err != nil {
		t.Fatalf("seek into 4K AV1 HDR helper chunk: %v", err)
	}
	if gotID != helperID {
		t.Errorf("seek into helper chunk returned job %d, want helper %d", gotID, helperID)
	}
	if after := r.count(t, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, fourKAV1.Hash()); after != before {
		t.Errorf("seek into helper chunk created %d extra job(s)", after-before)
	}
}

// A worker killed mid-encode of a live-grid 10-bit HDR re-encode is replaced
// by a second worker, and the segments made across the two workers join cleanly
// with identical video/audio timing and 10-bit PQ picture properties.
func TestAKilledWorkerMakingAnHDRLiveReencodeIsReplacedAndTheSegmentsJoin(t *testing.T) {
	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			name := filmOf{name: "live-hdr-failover-" + codec, codec: "hevc", transfer: playback.PQ, tenBit: true, keyframes: []int{0, 4, 8, 12, 16}, rate: "24000/1001"}.make(t)
			input := filepath.Join(film(t), name)
			source := scanned(t, input, "mkv")
			layout := playback.EncodedLayout(source.Ticks())
			count := layout.Count()

			s := hdrLiveSpec(640, 360, 24000.0/1001.0, "hevc", codec, playback.PQ)
			s.LengthMs = source.Ticks() / 10_000
			reference := runLiveHDR(t, input, s, 0)

			segments := t.TempDir()
			r := newRig(t, store.NewPosix(segments))
			stat, err := store.NewPosix(film(t)).Stat(context.Background(), name)
			if err != nil {
				t.Fatal(err)
			}
			var item string
			if err := r.pool.QueryRow(context.Background(), "SELECT id::text FROM media_sources LIMIT 1").Scan(&item); err != nil {
				t.Fatal(err)
			}
			if _, err := r.pool.Exec(context.Background(), `UPDATE media_sources SET store_key = $2, size = $3, object_etag = $4, checked_token = $4 WHERE id = $1`,
				item, name, stat.Size, stat.ETag); err != nil {
				t.Fatal(err)
			}
			if _, err := r.pool.Exec(context.Background(), `UPDATE readings SET token = $2, length_ms = $3 WHERE media_source_id = $1`,
				item, stat.ETag, s.LengthMs); err != nil {
				t.Fatal(err)
			}
			s.Item = r.spec.Item
			s.Source = r.spec.Source
			s.ETag = stat.ETag
			r.spec = s
			r.hash = s.Hash()

			ffmpeg := testenv.FFmpeg(t)
			slowAt(t, "2")
			a := r.workerProcess(t, "worker-a", segments, "JELLYSCALE_TEST_SLOTS=8")
			j := r.jobs(t)
			if _, err := r.fetch(t, j, psid(0), 0); err != nil {
				t.Fatal(err)
			}
			if got := r.owner(t); got != "worker-a" {
				t.Fatalf("job owner = %q, want worker-a", got)
			}
			r.workerProcess(t, "worker-b", segments, "JELLYSCALE_TEST_SLOTS=8")
			owned := r.watchOwners(t)
			for n := 1; n < count; n++ {
				if n == 2 {
					a.Process.Kill() //nolint:errcheck
				}
				if _, err := r.fetch(t, j, psid(0), n); err != nil {
					t.Fatalf("segment %d after kill: %v", n, err)
				}
			}
			var latest string
			r.pool.QueryRow(context.Background(), "SELECT COALESCE(worker, '') FROM transcode_jobs ORDER BY id DESC LIMIT 1").Scan(&latest) //nolint:errcheck
			if latest != "worker-b" {
				t.Errorf("replacement owner = %q, want worker-b", latest)
			}
			owned.check(t)

			stored := t.TempDir()
			for n := range count {
				body, err := os.ReadFile(filepath.Join(segments, SegmentKey(r.hash, n)))
				if err != nil {
					t.Fatalf("segment %d missing: %v", n, err)
				}
				if err := os.WriteFile(filepath.Join(stored, fmt.Sprintf("%d.m4s", n)), body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			init := readFile(t, filepath.Join(segments, SegmentKey(r.hash, -1)))
			initFile := filepath.Join(stored, "init.mp4")
			if err := os.WriteFile(initFile, init, 0o644); err != nil {
				t.Fatal(err)
			}
			whole := join(t, filepath.Join(reference, "init.mp4"), segmentFiles(reference, 0, count)...)
			spliced := join(t, initFile, segmentFiles(stored, 0, count)...)
			compare(t, "video", times(t, whole, "v:0", "frame=pts_time"), times(t, spliced, "v:0", "frame=pts_time"), 0.001)
			last, _ := layout.Segment(count - 1)
			end := tsOffset + float64(last)/ticksPerSecond - 1
			compare(t, "audio", before(times(t, whole, "a:0", "packet=pts_time"), end), before(times(t, spliced, "a:0", "packet=pts_time"), end), 0.0005)
			if warnings := bytes.TrimSpace([]byte(run(t, ffmpeg, "-nostdin", "-v", "warning", "-i", spliced, "-f", "null", "-"))); len(warnings) > 0 {
				t.Errorf("decoder warnings:\n%s", warnings)
			}
			if p := probePicture(t, initFile); p.PixFmt != "yuv420p10le" || p.Transfer != playback.PQ {
				t.Errorf("spliced init = %s, want yuv420p10le %s", p, playback.PQ)
			}
		})
	}
}
