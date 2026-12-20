package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

// A live-grid 10-bit HDR re-encode is hash-distinct from the same film's x264
// SDR, tone-mapped, and Recode copy-fallback specs, and distinct across codecs
// and transfers. Its Recode is empty and ToneMap is empty.
func TestHDRLiveReencodeIsHashDistinctAndNonRecode(t *testing.T) {
	base := Spec{Item: "item", Source: "src", ETag: "etag", AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}
	x264SDR := base.Framed(1920, 1080, 40, "hevc")
	x264Tone := base
	x264Tone.ToneMap = PQ
	x264Tone = x264Tone.Framed(1920, 1080, 40, "hevc")

	copied := Spec{Item: "item", Source: "src", ETag: "etag", AudioIndex: 1, AudioBitrate: 192_000, Width: 1920, Height: 1080, Copy: true}
	recodeHEVCPQ := copied.Recoded("hevc", PQ)
	recodeAV1PQ := copied.Recoded("av1", PQ)

	hevcPQ := base.FramedHDR(1920, 1080, 120, "hevc", "hevc", PQ)
	hevcHLG := base.FramedHDR(1920, 1080, 120, "hevc", "hevc", HLG)
	av1PQ := base.FramedHDR(1920, 1080, 8, "hevc", "av1", PQ)
	av1HLG := base.FramedHDR(1920, 1080, 8, "hevc", "av1", HLG)

	for name, s := range map[string]Spec{"hevc PQ": hevcPQ, "hevc HLG": hevcHLG, "av1 PQ": av1PQ, "av1 HLG": av1HLG} {
		if !s.HDRReencode() {
			t.Errorf("%s: HDRReencode() = false", name)
		}
		if s.Recode != "" || s.ToneMap != "" || s.Copy || s.GPUDecode != "" {
			t.Errorf("%s: unexpected flags Recode=%q ToneMap=%q Copy=%v GPUDecode=%q", name, s.Recode, s.ToneMap, s.Copy, s.GPUDecode)
		}
		if s.VideoBitrate != 1920*1080*HDRBitsPerPixel {
			t.Errorf("%s: VideoBitrate = %d, want %d", name, s.VideoBitrate, 1920*1080*HDRBitsPerPixel)
		}
		if !s.Provisional() {
			t.Errorf("%s: Provisional() = false, want true", name)
		}
	}

	all := map[string]Spec{
		"x264 SDR":       x264SDR,
		"x264 tone-map":  x264Tone,
		"recode hevc PQ": recodeHEVCPQ,
		"recode av1 PQ":  recodeAV1PQ,
		"hdr hevc PQ":    hevcPQ,
		"hdr hevc HLG":   hevcHLG,
		"hdr av1 PQ":     av1PQ,
		"hdr av1 HLG":    av1HLG,
	}
	seen := map[string]string{}
	for name, s := range all {
		h := s.Hash()
		if prev, dup := seen[h]; dup {
			t.Errorf("%s shares hash %s with %s", name, h, prev)
		}
		seen[h] = name
	}

	// AV1 level 2.0 (seq_level_idx 0) still differs from level 2.1 (1).
	av1L20 := base.FramedHDR(426, 238, 0, "hevc", "av1", PQ)
	av1L21 := base.FramedHDR(426, 238, 1, "hevc", "av1", PQ)
	if av1L20.Hash() == av1L21.Hash() {
		t.Error("AV1 level 2.0 (0) and level 2.1 (1) share a hash")
	}
}

// OutputVersion is at least 18 so workers from earlier releases never claim
// prepared 10-bit HDR re-encode jobs without per-encoder prepared settings.
func TestOutputVersionIsRaisedForHDRReencode(t *testing.T) {
	if OutputVersion < 18 {
		t.Errorf("OutputVersion = %d, want >= 18", OutputVersion)
	}
}

// HDRCodecs returns the canonical live-grid HDR codec list in deterministic
// tie-break order without exposing internal slice storage.
func TestHDRCodecsReturnsCanonicalOrderCopy(t *testing.T) {
	got := HDRCodecs()
	if len(got) != 2 || got[0] != "av1" || got[1] != "hevc" {
		t.Fatalf("HDRCodecs() = %v, want [av1 hevc]", got)
	}
	got[0] = "mutated"
	if again := HDRCodecs(); again[0] != "av1" {
		t.Fatalf("mutating HDRCodecs() result corrupted package state: %v", again)
	}
}

// HEVC and AV1 Main-tier level tables cover 240p through 4K cleanly and keep
// 1080p24/30 at 4 bpp/s in Level 4.0 and 4K24/30/60 at 4 bpp/s in Level 5.1.
func TestHEVCAndAV1MainTierLevelTables(t *testing.T) {
	for _, tc := range []struct {
		name       string
		w, h       int
		fps        float64
		bitrate    int64
		wantHEVC   int
		wantAV1    int
		wantMaxCPB int64
		hevcCodec  string
		av1Codec   string
		hevcFlag   string
		av1Flag    string
	}{
		{"240p24", 426, 238, 24, 426 * 238 * 4, 60, 0, 1_500, "hvc1.2.4.L60.B0", "av01.0.00M.10", "20", "2.0"},
		{"360p24", 640, 360, 24, 640 * 360 * 4, 63, 1, 3_000, "hvc1.2.4.L63.B0", "av01.0.01M.10", "21", "2.1"},
		{"720p30", 1280, 720, 30, 1280 * 720 * 4, 93, 5, 10_000, "hvc1.2.4.L93.B0", "av01.0.05M.10", "31", "3.1"},
		{"1080p24", 1920, 1080, 24, 1920 * 1080 * 4, 120, 8, 12_000, "hvc1.2.4.L120.B0", "av01.0.08M.10", "40", "4.0"},
		{"1080p30", 1920, 1080, 30, 1920 * 1080 * 4, 120, 8, 12_000, "hvc1.2.4.L120.B0", "av01.0.08M.10", "40", "4.0"},
		{"1080p60", 1920, 1080, 60, 1920 * 1080 * 4, 123, 9, 20_000, "hvc1.2.4.L123.B0", "av01.0.09M.10", "41", "4.1"},
		{"4K24 at 4 bpp", 3840, 2160, 24, 3840 * 2160 * 4, 153, 13, 40_000, "hvc1.2.4.L153.B0", "av01.0.13M.10", "51", "5.1"},
		{"4K60 at 4 bpp", 3840, 2160, 60, 3840 * 2160 * 4, 153, 13, 40_000, "hvc1.2.4.L153.B0", "av01.0.13M.10", "51", "5.1"},
		{"4K24 at 25 Mbps", 3840, 2160, 24, 25_000_000, 150, 12, 25_000, "hvc1.2.4.L150.B0", "av01.0.12M.10", "50", "5.0"},
		{"4K60 at 49.77 Mbps", 3840, 2160, 60, 49_766_400, 156, 14, 60_000, "hvc1.2.4.L156.B0", "av01.0.14M.10", "52", "5.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hevc, ok := HEVCLevelFor(tc.w, tc.h, tc.fps, tc.bitrate)
			if !ok || hevc != tc.wantHEVC {
				t.Errorf("HEVCLevelFor = %d (%v), want %d", hevc, ok, tc.wantHEVC)
			}
			if got := HEVCMaxCPBKbit(hevc); got != tc.wantMaxCPB {
				t.Errorf("HEVCMaxCPBKbit(%d) = %d, want %d", hevc, got, tc.wantMaxCPB)
			}
			if got := HEVCLevelCodec(hevc); got != tc.hevcCodec {
				t.Errorf("HEVCLevelCodec = %q, want %q", got, tc.hevcCodec)
			}
			if got := HEVCLevelFlag(hevc); got != tc.hevcFlag {
				t.Errorf("HEVCLevelFlag = %q, want %q", got, tc.hevcFlag)
			}

			av1, ok := AV1LevelFor(tc.w, tc.h, tc.fps, tc.bitrate)
			if !ok || av1 != tc.wantAV1 {
				t.Errorf("AV1LevelFor = %d (%v), want %d", av1, ok, tc.wantAV1)
			}
			if got := AV1LevelCodec(av1); got != tc.av1Codec {
				t.Errorf("AV1LevelCodec = %q, want %q", got, tc.av1Codec)
			}
			if got := AV1LevelFlag(av1); got != tc.av1Flag {
				t.Errorf("AV1LevelFlag = %q, want %q", got, tc.av1Flag)
			}
		})
	}
}

// StreamInf writes the Main-tier 10-bit CODECS string and VIDEO-RANGE=PQ|HLG
// with no SUPPLEMENTAL-CODECS for live-grid HDR re-encodes.
func TestStreamInfEmitsHDRCodecAndRangeWithoutSupplemental(t *testing.T) {
	source := costSource(2160, true)
	source.Streams[0].AverageFrameRate = 24
	source.Streams[0].VideoRangeType = "DOVIWithHDR10"

	for _, tc := range []struct {
		name      string
		codec     string
		level     int
		transfer  string
		wantCodec string
		wantRange string
	}{
		{"hevc PQ 1080p", "hevc", 120, PQ, `CODECS="hvc1.2.4.L120.B0,mp4a.40.2"`, "VIDEO-RANGE=PQ"},
		{"hevc HLG 1080p", "hevc", 123, HLG, `CODECS="hvc1.2.4.L123.B0,mp4a.40.2"`, "VIDEO-RANGE=HLG"},
		{"av1 PQ 1080p", "av1", 8, PQ, `CODECS="av01.0.08M.10,mp4a.40.2"`, "VIDEO-RANGE=PQ"},
		{"av1 PQ 240p level 0", "av1", 0, PQ, `CODECS="av01.0.00M.10,mp4a.40.2"`, "VIDEO-RANGE=PQ"},
		{"av1 HLG 1080p", "av1", 9, HLG, `CODECS="av01.0.09M.10,mp4a.40.2"`, "VIDEO-RANGE=HLG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, AudioBitrate: 192_000}.
				FramedHDR(1920, 1080, tc.level, "hevc", tc.codec, tc.transfer)
			inf := StreamInf(s, source)
			if !strings.Contains(inf, tc.wantCodec) {
				t.Errorf("StreamInf = %s, want %s", inf, tc.wantCodec)
			}
			if !strings.Contains(inf, tc.wantRange) {
				t.Errorf("StreamInf = %s, want %s", inf, tc.wantRange)
			}
			if strings.Contains(inf, "SUPPLEMENTAL-CODECS") {
				t.Errorf("StreamInf unexpectedly carries SUPPLEMENTAL-CODECS: %s", inf)
			}
		})
	}
}

// Live-grid 10-bit HDR re-encodes carry calibrated provisional costs, bounded
// memory classes up to 2176 lines (including 1440p and 4K scope geometries),
// and refuse pricing above 3840x2176 or for unpriced shapes.
func TestHDRLiveReencodeCostAndPrice(t *testing.T) {
	for _, tc := range []struct {
		name       string
		codec      string
		transfer   string
		srcHeight  int
		outWidth   int
		outHeight  int
		wantCost   float64
		wantMemory int64
	}{
		{"hevc PQ 1080p->1080p", "hevc", PQ, 1080, 1920, 1080, 4.2, 1 * GiB},
		{"hevc HLG 1080p->1080p", "hevc", HLG, 1080, 1920, 1080, 4.2, 1 * GiB},
		{"hevc PQ 4K->1080p", "hevc", PQ, 2160, 1920, 1080, 4.5, 19 * GiB / 10},
		{"hevc HLG 4K->1080p", "hevc", HLG, 2160, 1920, 1080, 4.5, 19 * GiB / 10},
		{"hevc PQ 4K->1440p", "hevc", PQ, 2160, 2560, 1440, 8.2, 23 * GiB / 10},
		{"hevc HLG 4K->1440p", "hevc", HLG, 2160, 2560, 1440, 8.2, 23 * GiB / 10},
		{"hevc PQ 4K scope->1440p box", "hevc", PQ, 1606, 2560, 1070, 8.2, 23 * GiB / 10},
		{"hevc PQ 4K->4K", "hevc", PQ, 2160, 3840, 2160, 16.0, 36 * GiB / 10},
		{"hevc HLG 4K->4K", "hevc", HLG, 2160, 3840, 2160, 16.0, 36 * GiB / 10},
		{"hevc PQ 4K scope->4K", "hevc", PQ, 1606, 3840, 1606, 16.0, 36 * GiB / 10},
		{"av1 PQ 1080p->1080p", "av1", PQ, 1080, 1920, 1080, 1.8, 11 * GiB / 10},
		{"av1 HLG 1080p->1080p", "av1", HLG, 1080, 1920, 1080, 1.8, 11 * GiB / 10},
		{"av1 PQ 4K->1080p", "av1", PQ, 2160, 1920, 1080, 2.6, 19 * GiB / 10},
		{"av1 HLG 4K->1080p", "av1", HLG, 2160, 1920, 1080, 2.6, 19 * GiB / 10},
		{"av1 PQ 4K->1440p", "av1", PQ, 2160, 2560, 1440, 4.4, 23 * GiB / 10},
		{"av1 HLG 4K->1440p", "av1", HLG, 2160, 2560, 1440, 4.4, 23 * GiB / 10},
		{"av1 PQ 4K scope->1440p box", "av1", PQ, 1606, 2560, 1070, 4.4, 23 * GiB / 10},
		{"av1 PQ 4K->4K", "av1", PQ, 2160, 3840, 2160, 6.0, 37 * GiB / 10},
		{"av1 HLG 4K->4K", "av1", HLG, 2160, 3840, 2160, 6.0, 37 * GiB / 10},
		{"av1 PQ 4K scope->4K", "av1", PQ, 1606, 3840, 1606, 6.0, 37 * GiB / 10},
		// Boundary rows pinning both width and height || guards in hdrBand.
		{"av1 PQ ultrawide 3840x1391->4K band", "av1", PQ, 1391, 3840, 1391, 6.0, 37 * GiB / 10},
		{"hevc PQ ultrawide 3840x1391->4K band", "hevc", PQ, 1391, 3840, 1391, 16.0, 36 * GiB / 10},
		{"av1 PQ 4:3 1920x1440->1440p band", "av1", PQ, 1440, 1920, 1440, 4.4, 23 * GiB / 10},
		{"hevc PQ 4:3 1920x1440->1440p band", "hevc", PQ, 1440, 1920, 1440, 8.2, 23 * GiB / 10},
		{"av1 PQ 2561x1440->4K band", "av1", PQ, 1440, 2561, 1440, 6.0, 37 * GiB / 10},
		{"av1 PQ 2560x1441->4K band", "av1", PQ, 1441, 2560, 1441, 6.0, 37 * GiB / 10},
		{"av1 PQ 1920x1088->HD band", "av1", PQ, 1088, 1920, 1088, 1.8, 11 * GiB / 10},
		{"av1 PQ 1920x1089->1440p band", "av1", PQ, 1089, 1920, 1089, 4.4, 23 * GiB / 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Spec{SourceHeight: tc.srcHeight, AudioBitrate: 192_000}.
				FramedHDR(tc.outWidth, tc.outHeight, 120, "hevc", tc.codec, tc.transfer)
			if !near(s.Cost(), tc.wantCost) {
				t.Errorf("Cost() = %v, want %v", s.Cost(), tc.wantCost)
			}
			// Must be at least the same codec's copy-fallback row at the same source.
			fb := Spec{Width: 1920, Height: tc.srcHeight, Copy: true}.Recoded(tc.codec, tc.transfer)
			if s.Cost() < fb.Cost()-1e-9 {
				t.Errorf("Cost() %v < fallback Cost() %v", s.Cost(), fb.Cost())
			}
			if !near(s.GPUCost(DecodeHEVC10), s.Cost()) || !near(s.RestartGPUCost(DecodeHEVC10), s.Cost()) {
				t.Errorf("HDR live re-encode received unmeasured GPU discount: GPUCost=%v RestartGPUCost=%v Cost=%v",
					s.GPUCost(DecodeHEVC10), s.RestartGPUCost(DecodeHEVC10), s.Cost())
			}
			mem, scratch, err := s.Price()
			if err != nil {
				t.Fatalf("Price() error = %v", err)
			}
			if mem != tc.wantMemory {
				t.Errorf("memory = %d MiB, want %d MiB", mem/MiB, tc.wantMemory/MiB)
			}
			wantScratch := (s.VideoBitrate + s.AudioBitrate) / 8 * scratchSeconds
			if scratch != wantScratch {
				t.Errorf("scratch = %d, want %d", scratch, wantScratch)
			}
			// Survives JSON round-trip.
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var back Spec
			if err := json.Unmarshal(raw, &back); err != nil {
				t.Fatal(err)
			}
			m2, sc2, err := back.Price()
			if err != nil || m2 != mem || sc2 != scratch || !near(back.Cost(), s.Cost()) || back.Hash() != s.Hash() {
				t.Errorf("JSON round-trip mismatch: cost=%v mem=%d scratch=%d err=%v", back.Cost(), m2, sc2, err)
			}
		})
	}

	// Prepared 10-bit HDR re-encodes apply the 1.25 prepared cost factor, carry
	// steady-state >=22%-margin memory classes, stay hash-distinct from live HDR
	// and prepared SDR, and survive JSON round-trip.
	for _, tc := range []struct {
		name       string
		codec      string
		transfer   string
		srcHeight  int
		outWidth   int
		outHeight  int
		wantCost   float64
		wantMemory int64
	}{
		{"prepared hevc PQ 1080p->1080p", "hevc", PQ, 1080, 1920, 1080, 5.25, 11 * GiB / 10},
		{"prepared hevc PQ 4K->1080p", "hevc", PQ, 2160, 1920, 1080, 5.625, 19 * GiB / 10},
		{"prepared hevc PQ 4K->1440p", "hevc", PQ, 2160, 2560, 1440, 10.25, 23 * GiB / 10},
		{"prepared hevc PQ 4K->4K", "hevc", PQ, 2160, 3840, 2160, 20.0, 36 * GiB / 10},
		{"prepared hevc HLG 4K->4K", "hevc", HLG, 2160, 3840, 2160, 20.0, 36 * GiB / 10},
		{"prepared av1 PQ 1080p->1080p", "av1", PQ, 1080, 1920, 1080, 2.25, 18 * GiB / 10},
		{"prepared av1 PQ 4K->1080p", "av1", PQ, 2160, 1920, 1080, 3.25, 26 * GiB / 10},
		{"prepared av1 PQ 4K->1440p", "av1", PQ, 2160, 2560, 1440, 5.5, 32 * GiB / 10},
		{"prepared av1 PQ 4K->4K", "av1", PQ, 2160, 3840, 2160, 7.5, 5 * GiB},
		{"prepared av1 HLG 4K->4K", "av1", HLG, 2160, 3840, 2160, 7.5, 5 * GiB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := Spec{SourceHeight: tc.srcHeight, AudioBitrate: 192_000}.
				FramedHDR(tc.outWidth, tc.outHeight, 120, "hevc", tc.codec, tc.transfer)
			prep := live
			prep.Prepared = true
			if prep.Hash() == live.Hash() {
				t.Error("prepared HDR shares hash with live HDR")
			}
			if !near(prep.Cost(), tc.wantCost) {
				t.Errorf("Cost() = %v, want %v", prep.Cost(), tc.wantCost)
			}
			mem, scratch, err := prep.Price()
			if err != nil {
				t.Fatalf("Price() error = %v", err)
			}
			if mem != tc.wantMemory {
				t.Errorf("memory = %d MiB, want %d MiB", mem/MiB, tc.wantMemory/MiB)
			}
			wantScratch := (prep.VideoBitrate + prep.AudioBitrate) / 8 * scratchSeconds
			if scratch != wantScratch {
				t.Errorf("scratch = %d, want %d", scratch, wantScratch)
			}
		})
	}

	// Outputs above 3840x2176 and unpriced shapes fail Price() so Reserve refuses JobNotPriced.
	for _, tc := range []struct {
		name string
		spec Spec
	}{
		{"hevc 8K", Spec{SourceHeight: 4320, AudioBitrate: 192_000}.FramedHDR(7680, 4320, 156, "hevc", "hevc", PQ)},
		{"av1 8K", Spec{SourceHeight: 4320, AudioBitrate: 192_000}.FramedHDR(7680, 4320, 14, "hevc", "av1", PQ)},
		{"hevc above 2176 lines", Spec{SourceHeight: 2200, AudioBitrate: 192_000}.FramedHDR(3840, 2178, 153, "hevc", "hevc", PQ)},
		{"av1 above 3840 width", Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(4096, 2160, 13, "hevc", "av1", PQ)},
		{"prepared HDR 8K", func() Spec {
			s := Spec{SourceHeight: 4320, AudioBitrate: 192_000}.FramedHDR(7680, 4320, 14, "hevc", "av1", PQ)
			s.Prepared = true
			return s
		}()},
		{"zero height", Spec{SourceHeight: 2160, AudioBitrate: 192_000, VideoBitrate: 8_000_000, VideoCodec: "hevc", HDR: PQ}},
		{"video codec without HDR", Spec{Width: 1920, Height: 1080, VideoBitrate: 8_000_000, VideoCodec: "hevc"}},
		{"unknown video codec", Spec{SourceHeight: 1080, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "vp9", PQ)},
		{"unknown HDR transfer", Spec{SourceHeight: 1080, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "hevc", "bt709")},
	} {
		t.Run("unpriced/"+tc.name, func(t *testing.T) {
			if _, _, err := tc.spec.Price(); err == nil {
				t.Errorf("%s: Price() succeeded, want error", tc.name)
			}
		})
	}
}
