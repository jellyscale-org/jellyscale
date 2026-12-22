package subtitles

import (
	"errors"
	"image"
	"image/color"
	"log/slog"
	"math"
	"strconv"

	"jellyscale/internal/media"
)

const (
	// BitmapWindowMs is the duration of one bitmap subtitle cue window (5 minutes).
	BitmapWindowMs int64 = 300_000

	// MaxBitmapSide and MaxBitmapArea bound any single decoded subtitle object to
	// protect workers against malformed pixel-bomb streams.
	MaxBitmapSide = 4096
	MaxBitmapArea = 2_073_600 // 1920 * 1080

	// MaxWindowDecodedBytes and MaxTrackDecodedBytes budget estimated retained
	// output. A 1080p PGS sample (FFmpeg BluRay/title03_track2.sup) charged
	// 6.12 MiB at most across 24 five-minute windows and 119.1 MiB in total.
	// Allow about 10x that window for denser compositions. A worker's subtitle
	// slot (ImageTrackOptions.SlotBytes, 100 MiB) also holds the window's
	// retained packets and the decoder's 16 MiB reserve, so a stored track's
	// packets leave less than MaxWindowDecodedBytes (see DecodeWindow).
	// This is not a heap ceiling. Whole-track decoding needs separate capacity
	// and must not be scheduled in a single slot.
	MaxWindowDecodedBytes = 64 << 20
	MaxTrackDecodedBytes  = 128 << 20

	// defaultMaxCueDurationMs caps an unterminated trailing cue when the film's
	// length is unknown and no clearing display set follows.
	defaultMaxCueDurationMs int64 = 5_000

	// minIndexed8PaletteSize ensures Go's image/png encoder writes 8-bit indexed
	// PNGs (color type 3, bit depth 8) rather than 1/2/4-bit packed formats.
	minIndexed8PaletteSize = 17
)

// BitmapCanvas is the coordinate space (in pixels) that a track's subtitle
// objects are positioned on, as declared by the subtitle track itself.
type BitmapCanvas struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// DecodedObject is one positioned, bounds-clamped, tight-cropped paletted bitmap
// inside a cue. Palette entries use straight (non-premultiplied) color.NRGBA.
// Both native bitmap delivery (PNG window packs) and OCR (PGM conversion)
// consume this type directly.
type DecodedObject struct {
	X, Y  int
	Image *image.Paletted
}

// DecodedCue is one decoded image subtitle cue on the cue clock (0 = fileStartMs).
// It shows for cueClockMs in [StartMs, EndMs).
type DecodedCue struct {
	StartMs int64
	EndMs   int64
	Forced  bool
	Objects []DecodedObject
}

// DecodedWindow is the decoded output of one window (or full track) of an image
// subtitle stream.
type DecodedWindow struct {
	Canvas BitmapCanvas
	// CanvasKnown is set when Canvas came from stream metadata or a packet
	// header (DDS, PCS, VobSub idx size), not a codec default.
	CanvasKnown bool
	Forced      bool
	Cues        []DecodedCue
}

// BitmapManifest is the JSON manifest written to BitmapManifestKey and served
// to bitmap-cues clients.
type BitmapManifest struct {
	Canvas       BitmapCanvas `json:"canvas"`
	WindowMs     int64        `json:"windowMs"`
	WindowCount  int          `json:"windowCount"`
	Complete     bool         `json:"complete"`
	ReadyWindows []int        `json:"readyWindows"`
	Forced       bool         `json:"forced"`
	Cues         []BitmapCue  `json:"cues"`
}

// BitmapCue is one entry in BitmapManifest.Cues.
type BitmapCue struct {
	StartMs int64          `json:"startMs"`
	EndMs   int64          `json:"endMs"`
	Window  int            `json:"window"`
	Forced  bool           `json:"forced"`
	Objects []BitmapObject `json:"objects"`
}

// BitmapObject locates one PNG inside its cue's window pack and positions it on
// the track's canvas.
type BitmapObject struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
	Off    int `json:"off"`
	Len    int `json:"len"`
}

func bitmapBaseKey(src media.Source, index int) string {
	file, _ := External(src, index)
	name := strconv.Itoa(index)
	if file.Fingerprint != "" {
		name += "-" + file.Fingerprint
	}
	return "subtitles/" + src.ID + "/" + hashOf(src.ETag) + "/" + name
}

// BitmapManifestKey names the bitmap cue manifest for subtitle stream index.
func BitmapManifestKey(src media.Source, index int) string {
	return bitmapBaseKey(src, index) + ".bitmap.json"
}

// BitmapWindowKey names the PNG pack for window of subtitle stream index.
func BitmapWindowKey(src media.Source, index, window int) string {
	return bitmapBaseKey(src, index) + ".win." + strconv.Itoa(window) + ".pack"
}

// BitmapWindowPrefix is the key prefix shared by all window packs of subtitle
// stream index, used by the asset sweep to retain live packs in O(1).
func BitmapWindowPrefix(src media.Source, index int) string {
	return bitmapBaseKey(src, index) + ".win."
}

// validBitmapDims checks pixel-bomb bounds before allocating pixel buffers.
func validBitmapDims(w, h int) bool {
	return w > 0 && h > 0 && w <= MaxBitmapSide && h <= MaxBitmapSide && int64(w)*int64(h) <= MaxBitmapArea
}

// ErrDecodedBudgetExceeded means the entire decode was discarded because
// its decoded objects would exceed the per-call limit.
var ErrDecodedBudgetExceeded = errors.New("decoded subtitle objects exceed byte budget")

type decodeBudget struct {
	remaining int
	dropped   int
	logger    *slog.Logger
}

func (b *decodeBudget) warnDrops(codec string) {
	if b.dropped == 0 {
		return
	}
	log := b.logger
	if log == nil {
		log = slog.Default()
	}
	log.Warn("subtitle decoder dropped objects outside size or live state limits", "codec", codec, "dropped", b.dropped)
}

// cropTransparent clamps an object to canvas (when canvas dimensions are > 0),
// trims fully transparent borders, and compacts its palette into a canonical
// 8-bit indexed color.NRGBA palette. Returns a nil image if no visible pixel remains.
func (b *decodeBudget) cropTransparent(x, y int, src *image.Paletted, canvas BitmapCanvas) (DecodedObject, error) {
	if src == nil || len(src.Palette) == 0 {
		return DecodedObject{}, nil
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return DecodedObject{}, nil
	}

	// Clamp source region to canvas bounds when canvas is known.
	minX, minY, maxX, maxY := 0, 0, w, h
	if canvas.Width > 0 && canvas.Height > 0 {
		if x < 0 {
			minX = -x
		}
		if y < 0 {
			minY = -y
		}
		if x+maxX > canvas.Width {
			maxX = canvas.Width - x
		}
		if y+maxY > canvas.Height {
			maxY = canvas.Height - y
		}
		if minX >= maxX || minY >= maxY {
			return DecodedObject{}, nil
		}
	}

	var pal [256]color.NRGBA
	var visible [256]bool
	nPal := min(len(src.Palette), 256)
	for i := range nPal {
		c := color.NRGBAModel.Convert(src.Palette[i]).(color.NRGBA)
		if c.A == 0 {
			c = color.NRGBA{}
		} else {
			visible[i] = true
		}
		pal[i] = c
	}

	top, bottom, left, right := maxY, -1, maxX, -1
	for row := minY; row < maxY; row++ {
		off := row * src.Stride
		for col := minX; col < maxX; col++ {
			if visible[src.Pix[off+col]] {
				if row < top {
					top = row
				}
				if row > bottom {
					bottom = row
				}
				if col < left {
					left = col
				}
				if col > right {
					right = col
				}
			}
		}
	}
	if bottom < top || right < left {
		return DecodedObject{}, nil
	}

	cw, ch := right-left+1, bottom-top+1
	// Collect distinct colors used in the cropped rectangle, placing any
	// transparent pixel at index 0, then semi-transparent, then opaque colors
	// so PNG tRNS chunks stay minimal.
	var used [256]bool
	hasTransparent := false
	for row := top; row <= bottom; row++ {
		off := row * src.Stride
		for col := left; col <= right; col++ {
			idx := src.Pix[off+col]
			if !visible[idx] {
				hasTransparent = true
			} else {
				used[idx] = true
			}
		}
	}

	// Charge each emission, including palette-only updates. On 64-bit Go,
	// a palette retains interface slots and boxed colours. Allow 24 bytes
	// per entry and 128 for the image and object headers. Allocate the
	// exact palette capacity so append growth cannot retain spare entries.
	entries := 0
	for _, present := range used {
		if present {
			entries++
		}
	}
	if hasTransparent {
		entries++
	}
	entries = max(entries, minIndexed8PaletteSize)
	cost := cw*ch + 24*entries + 128
	if cost > b.remaining {
		return DecodedObject{}, ErrDecodedBudgetExceeded
	}
	b.remaining -= cost

	var remap [256]uint8
	outPal := make(color.Palette, 0, entries)
	if hasTransparent {
		outPal = append(outPal, color.NRGBA{})
	}
	// Map transparent source indices to 0 when present.
	for i := range nPal {
		if !visible[i] {
			remap[i] = 0
		}
	}
	// Semi-transparent colors next (keep tRNS compact).
	for i := range nPal {
		if used[i] && pal[i].A < 255 {
			remap[i] = uint8(len(outPal))
			outPal = append(outPal, pal[i])
		}
	}
	// Opaque colors last.
	for i := range nPal {
		if used[i] && pal[i].A == 255 {
			remap[i] = uint8(len(outPal))
			outPal = append(outPal, pal[i])
		}
	}
	// Pad palette to at least 17 entries with opaque black so Go's image/png
	// encoder always emits 8-bit indexed PNGs (color type 3, bit depth 8)
	// without growing the tRNS chunk.
	for len(outPal) < minIndexed8PaletteSize {
		outPal = append(outPal, color.NRGBA{A: 255})
	}

	dst := image.NewPaletted(image.Rect(0, 0, cw, ch), outPal)
	for row := range ch {
		srcOff := (top+row)*src.Stride + left
		dstOff := row * dst.Stride
		for col := range cw {
			dst.Pix[dstOff+col] = remap[src.Pix[srcOff+col]]
		}
	}
	return DecodedObject{
		X:     x + left,
		Y:     y + top,
		Image: dst,
	}, nil
}

// ycbcrToNRGBA converts limited-range YCbCr (BT.709 for HD, BT.601 for SD) +
// alpha to straight color.NRGBA.
func ycbcrToNRGBA(yVal, crVal, cbVal, alpha uint8, hd bool) color.NRGBA {
	if alpha == 0 {
		return color.NRGBA{}
	}
	y := 1.16438356 * (float64(yVal) - 16.0)
	cr := float64(crVal) - 128.0
	cb := float64(cbVal) - 128.0
	var r, g, b float64
	if hd {
		r = y + 1.79274107*cr
		g = y - 0.21324861*cb - 0.53290933*cr
		b = y + 2.11240179*cb
	} else {
		r = y + 1.59602678*cr
		g = y - 0.39176229*cb - 0.81296765*cr
		b = y + 2.01723214*cb
	}
	return color.NRGBA{R: clampByte(r), G: clampByte(g), B: clampByte(b), A: alpha}
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

// normalizeCues shifts file-clock cues onto the cue clock (0 = fileStartMs),
// drops zero/negative-duration cues, and filters to [winStartMs, winEndMs) when
// winEndMs > 0.
func normalizeCues(cues []DecodedCue, fileStartMs, winStartMs, winEndMs int64) []DecodedCue {
	if len(cues) == 0 {
		return nil
	}
	out := make([]DecodedCue, 0, len(cues))
	for _, c := range cues {
		start := c.StartMs - fileStartMs
		end := c.EndMs - fileStartMs
		if end <= 0 {
			continue
		}
		if start < 0 {
			start = 0
		}
		if end <= start {
			continue
		}
		if start < winStartMs {
			continue
		}
		if winEndMs > 0 && start >= winEndMs {
			continue
		}
		c.StartMs, c.EndMs = start, end
		out = append(out, c)
	}
	return out
}
