package spec

import (
	"fmt"
	"math"
	"strconv"
)

// Re-encode video bitrate ceilings in bits per pixel per second: 6 for 8-bit
// H.264 SDR, 4 for 10-bit HEVC and AV1 HDR.
const (
	SDRBitsPerPixel = 6
	HDRBitsPerPixel = 4
)

// BitsPerPixel is the bitrate ceiling per pixel per second for a re-encode of
// codec: HDRBitsPerPixel for HEVC and AV1, SDRBitsPerPixel for H.264.
func BitsPerPixel(codec string) int64 {
	if codec == "hevc" || codec == "av1" {
		return HDRBitsPerPixel
	}
	return SDRBitsPerPixel
}

// Box is one of the sizes a re-encode snaps to.
type Box struct{ Width, Height int }

// Holds says a picture of width×height is inside the box. The zero box is no
// limit and holds every picture.
func (box Box) Holds(width, height int) bool {
	return box == Box{} || width <= box.Width && height <= box.Height
}

// The sizes an H.264 SDR re-encode picks from. Snapping to them keeps the
// number of specs, and so of stored copies, small across devices: a phone and
// a television ask for the same few sizes.
var outputBoxes = []Box{
	{1920, 1080}, {1280, 720}, {960, 540}, {640, 360}, {426, 240},
}

// The sizes a 10-bit HDR re-encode (HEVC or AV1) picks from, largest first.
var hdrOutputBoxes = []Box{
	{3840, 2160}, {2560, 1440}, {1920, 1080}, {1280, 720}, {960, 540}, {640, 360}, {426, 240},
}

// hdrCodecs is the canonical list of 10-bit HDR re-encode codecs, in
// deterministic tie-break order (preferring AV1 before HEVC at equal pixel area).
var hdrCodecs = []string{"av1", "hevc"}

// HDRCodecs returns the supported 10-bit HDR re-encode codecs in canonical
// tie-break order.
func HDRCodecs() []string {
	out := make([]string, len(hdrCodecs))
	copy(out, hdrCodecs)
	return out
}

func boxesFor(codec string) []Box {
	if codec == "hevc" || codec == "av1" {
		return hdrOutputBoxes
	}
	return outputBoxes
}

// BoxesFor are the engine's re-encode boxes for codec, largest first: up to
// 3840×2160 for 10-bit HEVC and AV1 HDR, and up to 1920×1080 for H.264 SDR.
func BoxesFor(codec string) []Box {
	src := boxesFor(codec)
	boxes := make([]Box, len(src))
	copy(boxes, src)
	return boxes
}

// MaxBoxFor is the largest re-encode box dimensions allowed for codec.
func MaxBoxFor(codec string) (int, int) {
	if codec == "hevc" || codec == "av1" {
		return MaxHDRWidth, MaxHDRHeight
	}
	return MaxWidth, MaxHeight
}

// Fitted is the picture an H.264 SDR re-encode makes for a device whose H.264
// entry takes maxWidth×maxHeight: the largest of the engine's SDR boxes that
// fits inside that and 1920×1080, with the film's displayed shape (width ×
// sample aspect ratio by height) fitted inside it, never larger than the film
// itself. Sides are even and pixels square, since x264 with yuv420p needs even
// sides.
func Fitted(width, height int, sampleAspectRatio float64, maxWidth, maxHeight int) (int, int) {
	return FittedFor("h264", width, height, sampleAspectRatio, maxWidth, maxHeight)
}

// FittedFor is Fitted using the re-encode ceiling and box ladder for codec: up
// to 3840×2160 for 10-bit HEVC and AV1 HDR, and up to 1920×1080 for H.264 SDR.
func FittedFor(codec string, width, height int, sampleAspectRatio float64, maxWidth, maxHeight int) (int, int) {
	if width < 2 || height < 2 {
		return 0, 0
	}
	boxWidth, boxHeight := MaxBoxFor(codec)
	if maxWidth > 0 {
		boxWidth = min(boxWidth, maxWidth)
	}
	if maxHeight > 0 {
		boxHeight = min(boxHeight, maxHeight)
	}
	boxWidth, boxHeight = even(boxWidth), even(boxHeight)
	chosenWidth, chosenHeight := boxWidth, boxHeight
	for _, box := range boxesFor(codec) {
		if box.Width <= boxWidth && box.Height <= boxHeight {
			chosenWidth, chosenHeight = box.Width, box.Height
			break
		}
	}
	if sampleAspectRatio <= 0 {
		sampleAspectRatio = 1
	}
	displayedWidth := float64(width) * sampleAspectRatio
	scale := min(float64(chosenWidth)/displayedWidth, float64(chosenHeight)/float64(height))
	// The box is a ceiling, not a target: a film smaller than it is not enlarged.
	scale = min(scale, 1)
	outWidth := even(int(math.Floor(displayedWidth * scale)))
	outHeight := even(int(math.Floor(float64(height) * scale)))
	return max(outWidth, 2), max(outHeight, 2)
}

// even rounds a length down to an even number of pixels, and never below two.
func even(pixels int) int { return max(pixels&^1, 2) }

// FrameRateOf is the picture's frame rate as one frame in, one frame out: an
// interlaced picture whose rate the reading gives in fields is halved, because
// yadif makes one frame for each frame in. Anything else is its rate.
func FrameRateOf(picture Stream) float64 {
	rate := picture.AverageFrameRate
	if picture.IsInterlaced && rate > 30 {
		// A rate this high on an interlaced picture is its field rate: 50
		// fields are 25 frames, 59.94 are 29.97.
		rate /= 2
	}
	return rate
}

// H264Levels is ITU-T H.264 Table A-1 for the levels a re-encode can need:
// frame size in macroblocks, macroblock rate, and the ceiling on bitrate at
// High profile in kbit/s. A level takes an output when all three fit.
var H264Levels = []struct {
	Level       int
	FrameSize   int
	Macroblock  int
	BitrateKbit int
}{
	{10, 99, 1485, 80},
	{11, 396, 3000, 240},
	{12, 396, 6000, 480},
	{13, 396, 11880, 960},
	{20, 396, 11880, 2500},
	{21, 792, 19800, 5000},
	{22, 1620, 40500, 5000},
	{30, 1620, 40500, 14000},
	{31, 3600, 108000, 17500},
	{32, 5120, 216000, 25000},
	{40, 8192, 245760, 25000},
	{41, 8192, 245760, 62500},
	{42, 8704, 522240, 62500},
	{50, 22080, 589824, 135000},
	{51, 36864, 983040, 240000},
	{52, 36864, 2073600, 240000},
}

// LevelFor is the lowest H.264 level whose frame size, macroblock rate and
// High-profile bitrate take the output's size, frame rate and bitrate ceiling,
// and false when none does.
func LevelFor(width, height int, frameRate float64, bitrate int64) (int, bool) {
	if width < 2 || height < 2 || frameRate <= 0 {
		return 0, false
	}
	columns := (width + 15) / 16
	rows := (height + 15) / 16
	frameSize := columns * rows
	macroblockRate := int(math.Ceil(float64(frameSize) * frameRate))
	kilobits := int((bitrate + 999) / 1000)
	for _, level := range H264Levels {
		if frameSize <= level.FrameSize && macroblockRate <= level.Macroblock && kilobits <= level.BitrateKbit {
			return level.Level, true
		}
	}
	return 0, false
}

// LevelCodec is the RFC 6381 name of an H.264 High-profile stream at a level,
// as the master playlist's CODECS gives it.
func LevelCodec(level int) string {
	return "avc1.6400" + twoHex(level)
}

// HEVCLevels is ITU-T H.265 Tables A.8 and A.9 for Main tier up to 4K:
// general_level_idc (30 × level, as ffprobe and hvc1 L<idc> report it), maximum
// picture size in luma samples, maximum sample rate, Main-tier maximum bitrate
// in kbit/s, and Main-tier maximum CPB size in kbit.
var HEVCLevels = []struct {
	Level       int
	MaxPixels   int
	MaxRate     int64
	BitrateKbit int
	MaxCPBKbit  int64
}{
	{30, 36_864, 552_960, 128, 350},
	{60, 122_880, 3_686_400, 1_500, 1_500},
	{63, 245_760, 7_372_800, 3_000, 3_000},
	{90, 552_960, 16_588_800, 6_000, 6_000},
	{93, 983_040, 33_177_600, 10_000, 10_000},
	{120, 2_228_224, 66_846_720, 12_000, 12_000},
	{123, 2_228_224, 133_693_440, 20_000, 20_000},
	{150, 8_912_896, 267_386_880, 25_000, 25_000},
	{153, 8_912_896, 534_773_760, 40_000, 40_000},
	{156, 8_912_896, 1_069_547_520, 60_000, 60_000},
}

// HEVCMaxCPBKbit is the Main-tier MaxCPB in kbit for general_level_idc, or 0
// when level is not in HEVCLevels.
func HEVCMaxCPBKbit(level int) int64 {
	for _, entry := range HEVCLevels {
		if entry.Level == level {
			return entry.MaxCPBKbit
		}
	}
	return 0
}

// HEVCLevelFor is the lowest HEVC Main-tier general_level_idc whose picture
// size, dimensions, sample rate, and bitrate take the output, or false when
// none does.
func HEVCLevelFor(width, height int, frameRate float64, bitrate int64) (int, bool) {
	if width < 2 || height < 2 || frameRate <= 0 {
		return 0, false
	}
	pixels := width * height
	sampleRate := int64(math.Ceil(float64(pixels) * frameRate))
	kilobits := int((bitrate + 999) / 1000)
	for _, level := range HEVCLevels {
		maxDimSq := int64(level.MaxPixels) * 8
		if pixels <= level.MaxPixels &&
			int64(width)*int64(width) <= maxDimSq &&
			int64(height)*int64(height) <= maxDimSq &&
			sampleRate <= level.MaxRate &&
			kilobits <= level.BitrateKbit {
			return level.Level, true
		}
	}
	return 0, false
}

// HEVCLevelCodec is the RFC 6381 name of an HEVC Main 10 Main-tier stream at
// general_level_idc.
func HEVCLevelCodec(level int) string {
	return fmt.Sprintf("hvc1.2.4.L%d.B0", level)
}

// HEVCLevelFlag formats general_level_idc (e.g. 120 for 4.0) as x265's
// level-idc parameter (e.g. "40").
func HEVCLevelFlag(level int) string {
	return strconv.Itoa(level / 3)
}

// AV1Levels is AV1 Annex A for Main profile, Main tier up to 4K: seq_level_idx
// (as ffprobe and av01.0.<NN>M.10 report it), maximum picture size, maximum
// horizontal and vertical dimensions, maximum display sample rate, and
// Main-tier maximum bitrate in kbit/s.
var AV1Levels = []struct {
	Level       int
	MaxPixels   int
	MaxWidth    int
	MaxHeight   int
	MaxRate     int64
	BitrateKbit int
}{
	{0, 147_456, 2048, 1152, 4_423_680, 1_500},
	{1, 278_784, 2816, 1584, 8_363_520, 3_000},
	{4, 665_856, 4352, 2448, 19_975_680, 6_000},
	{5, 1_065_024, 5504, 3096, 31_950_720, 10_000},
	{8, 2_359_296, 6144, 3456, 70_778_880, 12_000},
	{9, 2_359_296, 6144, 3456, 141_557_760, 20_000},
	{12, 8_912_896, 8192, 4352, 267_386_880, 30_000},
	{13, 8_912_896, 8192, 4352, 534_773_760, 40_000},
	{14, 8_912_896, 8192, 4352, 1_069_547_520, 60_000},
}

// AV1LevelFor is the lowest AV1 Main-tier seq_level_idx whose picture size,
// dimensions, display rate, and bitrate take the output, or false when none
// does.
func AV1LevelFor(width, height int, frameRate float64, bitrate int64) (int, bool) {
	if width < 2 || height < 2 || frameRate <= 0 {
		return 0, false
	}
	pixels := width * height
	displayRate := int64(math.Ceil(float64(pixels) * frameRate))
	kilobits := int((bitrate + 999) / 1000)
	for _, level := range AV1Levels {
		if pixels <= level.MaxPixels &&
			width <= level.MaxWidth &&
			height <= level.MaxHeight &&
			displayRate <= level.MaxRate &&
			kilobits <= level.BitrateKbit {
			return level.Level, true
		}
	}
	return 0, false
}

// AV1LevelCodec is the RFC 6381 name of an AV1 Main 10-bit Main-tier stream at
// seq_level_idx.
func AV1LevelCodec(level int) string {
	return fmt.Sprintf("av01.0.%02dM.10", level)
}

// AV1LevelFlag formats seq_level_idx (e.g. 8 for 4.0) as ffmpeg's -level flag
// (e.g. "4.0"). Dotted values fail inside -svtav1-params, so callers pass this
// to -level directly.
func AV1LevelFlag(level int) string {
	return fmt.Sprintf("%d.%d", 2+level/4, level%4)
}

// HDRLevelCodec is the RFC 6381 CODECS entry for a 10-bit Main-tier HDR
// re-encode of codec at level.
func HDRLevelCodec(codec string, level int) string {
	switch codec {
	case "hevc":
		return HEVCLevelCodec(level)
	case "av1":
		return AV1LevelCodec(level)
	}
	return ""
}

// twoHex is a byte as two lowercase hexadecimal digits, for a level's idc.
func twoHex(value int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[(value>>4)&0xf], digits[value&0xf]})
}

// capHeadroomPercent is the share of a viewer's data cap kept free above a re-encode's
// ceiling: the measured worst case for high-detail pictures goes up to 17 % over
// the ceiling in a 4 s window, under x264's two-second rate buffer.
const capHeadroomPercent = 25

// CapBox is the largest of the engine's boxes whose H.264 SDR bitrate ceiling
// (six bits per pixel per second), with audioBitrate beside it and the headroom
// above both, fits under maxBitrate, in bits per second. ok is false when even
// the smallest box doesn't. Snapping to a box keeps a cap from adding specs: a
// capped playback shares segments with a device whose own limit is that box
// and whose sound is converted too.
func CapBox(maxBitrate, audioBitrate int64) (width, height int, ok bool) {
	return CapBoxFor("h264", maxBitrate, audioBitrate)
}

// CapBoxFor is the largest of the engine's boxes for codec whose bitrate ceiling
// (BitsPerPixel), with audioBitrate beside it and the headroom above both, fits
// under maxBitrate, in bits per second.
func CapBoxFor(codec string, maxBitrate, audioBitrate int64) (width, height int, ok bool) {
	bpp := BitsPerPixel(codec)
	maxBitrate = min(maxBitrate, Unlimited) // Keeps the sum below from overflowing.
	for _, box := range boxesFor(codec) {
		ceiling := int64(box.Width) * int64(box.Height) * bpp
		if (ceiling+audioBitrate)*(100+capHeadroomPercent) <= maxBitrate*100 {
			return box.Width, box.Height, true
		}
	}
	return 0, 0, false
}

// CapFloor is the smallest cap CapBox holds, with audioBitrate beside the
// smallest box.
func CapFloor(audioBitrate int64) int64 {
	smallest := outputBoxes[len(outputBoxes)-1]
	need := (int64(smallest.Width)*int64(smallest.Height)*SDRBitsPerPixel + audioBitrate) * (100 + capHeadroomPercent)
	return (need + 99) / 100
}

// CapHolds says a stream of rate bits per second fits under a viewer's cap with
// the headroom CapBox keeps above a re-encode's ceiling: the test a picture
// sent as it is must pass, since no encoder holds it to a ceiling.
func CapHolds(maxBitrate, rate int64) bool {
	maxBitrate = min(maxBitrate, Unlimited) // Keeps the product below from overflowing.
	return rate >= 0 && rate <= maxBitrate && rate*(100+capHeadroomPercent) <= maxBitrate*100
}

// CapCeiling is the bitrate ceiling of the box CapBox snaps the cap to, which
// is all an encode made under the cap is told to stay under. Taking the box's
// and not the cap's own keeps a cap from adding specs.
func CapCeiling(maxBitrate, audioBitrate int64) (int64, bool) {
	width, height, ok := CapBox(maxBitrate, audioBitrate)
	return int64(width) * int64(height) * SDRBitsPerPixel, ok
}
