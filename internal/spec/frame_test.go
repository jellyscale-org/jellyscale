package spec

import (
	"math"
	"testing"
)

// A re-encode fits the film's displayed shape into the largest engine box inside the device's, and never enlarges it.
func TestTheReencodedPictureFitsTheFilmsShapeIntoTheDevicesBox(t *testing.T) {
	for _, c := range []struct {
		name                  string
		width, height         int
		sar                   float64
		maxWidth, maxHeight   int
		wantWidth, wantHeight int
	}{
		{"a scope film in 1080 lines", 3840, 1606, 1, 3840, 2160, 1920, 802},
		{"a device capped at 720 lines", 1920, 1080, 1, 1280, 720, 1280, 720},
		{"a film already at the cap", 1440, 1080, 1, 3840, 2160, 1440, 1080},
		{"an anamorphic 16:9 film", 720, 576, 64.0 / 45.0, 1920, 1080, 1024, 576},
		{"a film smaller than the box is not enlarged", 640, 360, 0, 1920, 1080, 640, 360},
		{"an odd side is rounded down", 1279, 719, 1, 1920, 1080, 1278, 718},
	} {
		t.Run(c.name, func(t *testing.T) {
			width, height := Fitted(c.width, c.height, c.sar, c.maxWidth, c.maxHeight)
			if width != c.wantWidth || height != c.wantHeight {
				t.Errorf("%dx%d sar %v in %dx%d: got %dx%d, want %dx%d", c.width, c.height, c.sar,
					c.maxWidth, c.maxHeight, width, height, c.wantWidth, c.wantHeight)
			}
		})
	}
}

// A picture with no sides can't be fitted.
func TestAPictureWithNoSidesIsNotFitted(t *testing.T) {
	if width, height := Fitted(0, 1080, 1, 1920, 1080); width != 0 || height != 0 {
		t.Errorf("a film with no width fitted to %dx%d", width, height)
	}
}

// The level is the lowest whose frame size, macroblock rate and High-profile bitrate take the output.
func TestTheH264LevelIsTheLowestThatTakesTheOutput(t *testing.T) {
	for _, c := range []struct {
		name          string
		width, height int
		frameRate     float64
		bitrate       int64
		want          int
	}{
		{"1280x720 at 30", 1280, 720, 30, 1280 * 720 * 6, 31},
		{"1280x720 at 60", 1280, 720, 60, 1280 * 720 * 6, 32},
		{"1920x1080 at 30", 1920, 1080, 30, 1920 * 1080 * 6, 40},
		{"1920x802 at 30", 1920, 802, 30, 1920 * 802 * 6, 40},
		{"1920x1080 at 60", 1920, 1080, 60, 1920 * 1080 * 6, 42},
		{"a rate that outgrows level 5.1", 3840, 2160, 60, 3840 * 2160 * 6, 52},
	} {
		t.Run(c.name, func(t *testing.T) {
			level, ok := LevelFor(c.width, c.height, c.frameRate, c.bitrate)
			if !ok || level != c.want {
				t.Errorf("%dx%d at %v fps, %d bits: got level %d (%t), want %d", c.width, c.height, c.frameRate, c.bitrate, level, ok, c.want)
			}
		})
	}
}

// The CODECS string names H.264 High at the level's idc.
func TestTheLevelNamesTheCodec(t *testing.T) {
	if got, want := LevelCodec(40), "avc1.640028"; got != want {
		t.Errorf("level 4.0 is %q, want %q", got, want)
	}
	if got, want := LevelCodec(31), "avc1.64001f"; got != want {
		t.Errorf("level 3.1 is %q, want %q", got, want)
	}
}

// An interlaced picture whose rate the reading gives in fields is judged by its frames.
func TestAnInterlacedFieldRateIsHalved(t *testing.T) {
	interlaced := Stream{AverageFrameRate: 59.94, IsInterlaced: true}
	if got := FrameRateOf(interlaced); got != 29.97 {
		t.Errorf("interlaced 59.94 fields: %v fps, want 29.97", got)
	}
	progressive := Stream{AverageFrameRate: 59.94}
	if got := FrameRateOf(progressive); got != 59.94 {
		t.Errorf("progressive 59.94 frames: %v fps, want 59.94", got)
	}
}

// A re-encode made for a device is priced from its own film: measured H.264 and HEVC prices, and unmeasured codecs high.
func TestAReencodeIsPricedFromItsFilm(t *testing.T) {
	for _, c := range []struct {
		name string
		spec Spec
		want float64
	}{
		{"a 1080p SDR H.264 film", Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080}, 1.4},
		{"a 4K SDR H.264 film", Spec{SourceCodec: "h264", SourceHeight: 2160, Height: 1080}, 1.6},
		{"a 1080p HDR HEVC film", Spec{SourceCodec: "hevc", SourceHeight: 1080, Height: 1080, ToneMap: PQ}, 2.0},
		{"a 4K HDR HEVC film", Spec{SourceCodec: "hevc", SourceHeight: 2160, Height: 1080, ToneMap: PQ}, 3.6},
		{"an unmeasured 1080p codec", Spec{SourceCodec: "mpeg2video", SourceHeight: 1080, Height: 1080}, 3.2},
		{"an unmeasured 4K codec", Spec{SourceCodec: "vc1", SourceHeight: 2160, Height: 1080}, 4.8},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.spec.Cost(); got != c.want {
				t.Errorf("price %v cores, want %v", got, c.want)
			}
		})
	}
}

// Only a measured picture codec teaches a worker what it holds.
func TestAnUnmeasuredPictureCodecIsProvisional(t *testing.T) {
	for codec, provisional := range map[string]bool{"h264": false, "hevc": false, "mpeg2video": true, "vc1": true, "av1": true, "": false} {
		if got := (Spec{SourceCodec: codec}).Provisional(); got != provisional {
			t.Errorf("%q: provisional %t, want %t", codec, got, provisional)
		}
	}
}

// A small output below 1080 lines takes a level below 3.0, which the table must name: a device whose H.264 entry caps
// the level at 2.2 can play it, and a level the table lacks would refuse the picture. Mutant: the table starting at 3.0.
func TestASmallOutputTakesAnH264LevelBelowThree(t *testing.T) {
	for _, c := range []struct {
		name                   string
		width, height, bitrate int
		frameRate              float64
		level                  int
	}{
		{"a 320x240 picture at 24 fps", 320, 240, 480_000, 24, 13},
		{"a 426x240 picture at 24 fps", 426, 240, 620_000, 24, 21},
		{"a 640x360 picture at 30 fps", 640, 360, 1_400_000, 30, 22},
		{"a 1280x720 picture at 30 fps", 1280, 720, 5_600_000, 30, 31},
	} {
		t.Run(c.name, func(t *testing.T) {
			level, ok := LevelFor(c.width, c.height, c.frameRate, int64(c.bitrate))
			if !ok || level != c.level {
				t.Errorf("level %d, %t; want %d", level, ok, c.level)
			}
		})
	}
}

// A viewer's cap snaps to the largest box whose ceiling, with the sound and a quarter's headroom, fits at or under it.
func TestAViewersCapSnapsToTheLargestBoxThatFitsWithHeadroom(t *testing.T) {
	const aac = 192_000
	for _, c := range []struct {
		name                  string
		maxBitrate, audio     int64
		wantWidth, wantHeight int
		wantOK                bool
	}{
		// (1920×1080×6 + 192000) × 1.25 = 15 792 000.
		{"exactly the 1080 threshold", 15_792_000, aac, 1920, 1080, true},
		{"a bit under the 1080 threshold", 15_791_999, aac, 1280, 720, true},
		{"far above every box", 100_000_000, aac, 1920, 1080, true},
		{"the largest value a client can send", math.MaxInt64, aac, 1920, 1080, true},
		// (1280×720×6 + 192000) × 1.25 = 7 152 000.
		{"exactly the 720 threshold", 7_152_000, aac, 1280, 720, true},
		{"a bit under the 720 threshold", 7_151_999, aac, 960, 540, true},
		// (960×540×6 + 192000) × 1.25 = 4 128 000.
		{"a bit under the 540 threshold", 4_127_999, aac, 640, 360, true},
		// (640×360×6 + 192000) × 1.25 = 1 968 000.
		{"a bit under the 360 threshold", 1_967_999, aac, 426, 240, true},
		// (426×240×6 + 192000) × 1.25 = 1 006 800.
		{"exactly the 240 threshold", 1_006_800, aac, 426, 240, true},
		{"under the smallest box", 1_006_799, aac, 0, 0, false},
		{"under the sound alone", 200_000, aac, 0, 0, false},
		{"heavier sound costs a box", 7_152_000, 640_000, 960, 540, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			width, height, ok := CapBox(c.maxBitrate, c.audio)
			if width != c.wantWidth || height != c.wantHeight || ok != c.wantOK {
				t.Errorf("cap %d with sound %d: got %dx%d %v, want %dx%d %v", c.maxBitrate, c.audio,
					width, height, ok, c.wantWidth, c.wantHeight, c.wantOK)
			}
		})
	}
}

// The floor is the smallest cap a box holds: one less holds none.
func TestTheCapFloorIsTheSmallestCapABoxHolds(t *testing.T) {
	for _, audio := range []int64{192_000, 640_001} {
		floor := CapFloor(audio)
		if _, _, ok := CapBox(floor, audio); !ok {
			t.Errorf("sound %d: the floor %d holds no box", audio, floor)
		}
		if _, _, ok := CapBox(floor-1, audio); ok {
			t.Errorf("sound %d: one under the floor %d holds a box", audio, floor)
		}
	}
	if floor := CapFloor(192_000); floor != 1_006_800 {
		t.Errorf("the floor with 192 kbit/s AAC is %d, want 1006800", floor)
	}
}

// A stream holds a viewer's cap when its rate, with the quarter's headroom a re-encode keeps above its ceiling, is at or
// under it. Mutants: no headroom (a rate of 8 000 001 passing a cap of 10 000 000), a rate counted over a cap that is
// clamped or negative, or an overflow turning a huge rate into a small one.
func TestARateHoldsACapWithAQuartersHeadroom(t *testing.T) {
	for _, c := range []struct {
		name             string
		maxBitrate, rate int64
		want             bool
	}{
		// 8 000 000 × 1.25 = 10 000 000.
		{"exactly the headroom", 10_000_000, 8_000_000, true},
		{"a bit over the headroom", 10_000_000, 8_000_001, false},
		{"the cap itself", 10_000_000, 10_000_000, false},
		{"far under", 10_000_000, 1_000_000, true},
		{"a rate of nothing", 10_000_000, 0, true},
		{"a rate below nothing", 10_000_000, -1, false},
		{"the largest value a client can send", math.MaxInt64, 1_000_000_000, true},
		{"a rate the clamped cap cannot hold", math.MaxInt64, Unlimited, false},
		{"a rate whose headroom would overflow", 10_000_000, math.MaxInt64 / 100, false},
		{"the largest rate", math.MaxInt64, math.MaxInt64, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := CapHolds(c.maxBitrate, c.rate); got != c.want {
				t.Errorf("cap %d, rate %d: holds %t, want %t", c.maxBitrate, c.rate, got, c.want)
			}
		})
	}
}

// The ceiling a capped encode is told to stay under is the ceiling of the box the cap snaps to, so a cap adds no specs
// beyond the box's own.
func TestACapsCeilingIsItsBoxsCeiling(t *testing.T) {
	const aac = 192_000
	for _, c := range []struct {
		name              string
		maxBitrate, audio int64
		want              int64
		wantOK            bool
	}{
		{"the 1080 threshold", 15_792_000, aac, 1920 * 1080 * 6, true},
		{"a bit under it", 15_791_999, aac, 1280 * 720 * 6, true},
		{"far above every box", 100_000_000, aac, 1920 * 1080 * 6, true},
		{"the 360 threshold", 1_968_000, aac, 640 * 360 * 6, true},
		{"the floor", 1_006_800, aac, 426 * 240 * 6, true},
		{"one under the floor", 1_006_799, aac, 0, false},
		{"heavier sound costs a box", 7_152_000, 640_000, 960 * 540 * 6, true},
		{"sound the smallest box cannot hold", 1_500_000, 640_000, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := CapCeiling(c.maxBitrate, c.audio)
			if got != c.want || ok != c.wantOK {
				t.Errorf("cap %d with sound %d: ceiling %d %t, want %d %t", c.maxBitrate, c.audio, got, ok, c.want, c.wantOK)
			}
		})
	}
}

// CapBoxFor uses 4 bits/pixel/sec and boxes up to 3840×2160 for 10-bit HEVC and
// AV1 HDR re-encodes, while H.264 SDR stays at 6 bits/pixel/sec up to 1920×1080.
func TestCapBoxForUsesCodecBitsPerPixel(t *testing.T) {
	const aac = 192_000
	for _, codec := range []string{"hevc", "av1"} {
		for _, c := range []struct {
			name                  string
			maxBitrate            int64
			wantWidth, wantHeight int
			wantOK                bool
		}{
			// (3840×2160×4 + 192000) × 1.25 = 41 712 000.
			{"4K HDR threshold", 41_712_000, 3840, 2160, true},
			{"under 4K HDR threshold", 41_711_999, 2560, 1440, true},
			// (2560×1440×4 + 192000) × 1.25 = 18 672 000.
			{"1440p HDR threshold", 18_672_000, 2560, 1440, true},
			{"under 1440p HDR threshold", 18_671_999, 1920, 1080, true},
			// (1920×1080×4 + 192000) × 1.25 = 10 608 000.
			{"1080p HDR threshold", 10_608_000, 1920, 1080, true},
			{"under 1080p HDR threshold", 10_607_999, 1280, 720, true},
			// (1280×720×4 + 192000) × 1.25 = 4 848 000.
			{"720p HDR threshold", 4_848_000, 1280, 720, true},
			{"under 720p HDR threshold", 4_847_999, 960, 540, true},
			// (960×540×4 + 192000) × 1.25 = 2 832 000.
			{"540p HDR threshold", 2_832_000, 960, 540, true},
			{"under 540p HDR threshold", 2_831_999, 640, 360, true},
			// (640×360×4 + 192000) × 1.25 = 1 392 000.
			{"360p HDR threshold", 1_392_000, 640, 360, true},
			{"under 360p HDR threshold", 1_391_999, 426, 240, true},
			// (426×240×4 + 192000) × 1.25 = 751 200.
			{"240p HDR threshold", 751_200, 426, 240, true},
			{"under 240p HDR threshold", 751_199, 0, 0, false},
		} {
			t.Run(codec+"/"+c.name, func(t *testing.T) {
				width, height, ok := CapBoxFor(codec, c.maxBitrate, aac)
				if width != c.wantWidth || height != c.wantHeight || ok != c.wantOK {
					t.Errorf("CapBoxFor(%q, %d) = %dx%d %v, want %dx%d %v", codec, c.maxBitrate, width, height, ok, c.wantWidth, c.wantHeight, c.wantOK)
				}
			})
		}
	}
	if w, h, ok := CapBoxFor("h264", 100_000_000, aac); !ok || w != 1920 || h != 1080 {
		t.Errorf("CapBoxFor(h264, 100M) = %dx%d %v, want 1920x1080 true", w, h, ok)
	}
}

// FittedFor allows 1440p and 4K boxes (up to 3840×2160) for 10-bit HEVC and AV1
// HDR while never enlarging a smaller source and keeping H.264 SDR at <=1080p.
func TestFittedForAllowsAbove1080pForHDROnly(t *testing.T) {
	for _, c := range []struct {
		name                  string
		codec                 string
		width, height         int
		sar                   float64
		maxWidth, maxHeight   int
		wantWidth, wantHeight int
	}{
		{"4K HDR on 4K device", "av1", 3840, 2160, 1, 3840, 2160, 3840, 2160},
		{"4K scope HDR keeps exact shape without letterboxing", "hevc", 3840, 1600, 1, 3840, 2160, 3840, 1600},
		{"4K scope HDR in 1440p box", "av1", 3840, 1606, 1, 2560, 1440, 2560, 1070},
		{"4K HDR on 1440p device", "hevc", 3840, 2160, 1, 2560, 1440, 2560, 1440},
		{"4K HDR on intermediate 3000x2000 device snaps to 1440p", "av1", 3840, 2160, 1, 3000, 2000, 2560, 1440},
		{"1080p HDR never upscaled on 4K device", "av1", 1920, 1080, 1, 3840, 2160, 1920, 1080},
		{"1440p HDR never upscaled on 4K device", "hevc", 2560, 1440, 1, 3840, 2160, 2560, 1440},
		{"8K HDR capped at 3840x2160", "av1", 7680, 4320, 1, 7680, 4320, 3840, 2160},
		{"4K H.264 SDR stays capped at 1080p", "h264", 3840, 2160, 1, 3840, 2160, 1920, 1080},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, h := FittedFor(c.codec, c.width, c.height, c.sar, c.maxWidth, c.maxHeight)
			if w != c.wantWidth || h != c.wantHeight {
				t.Errorf("FittedFor(%q, %dx%d in %dx%d) = %dx%d, want %dx%d",
					c.codec, c.width, c.height, c.maxWidth, c.maxHeight, w, h, c.wantWidth, c.wantHeight)
			}
		})
	}
}
