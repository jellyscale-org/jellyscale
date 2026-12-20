package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// subtitleFixtures is the plain-file bundle an app builds image-subtitle delivery
// against before any server serves it.
const subtitleFixtures = "v1/fixtures/subtitles"

func fixtureFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(subtitleFixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// readFixture decodes a fixture strictly: a field the type does not name is a typo.
func readFixture(t *testing.T, name string, into any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(fixtureFile(t, name)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

type size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type bitmapObject struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
	Off    int `json:"off"`
	Len    int `json:"len"`
}

type bitmapCue struct {
	StartMs int64          `json:"startMs"`
	EndMs   int64          `json:"endMs"`
	Window  int            `json:"window"`
	Forced  bool           `json:"forced"`
	Objects []bitmapObject `json:"objects"`
}

type bitmapManifest struct {
	Canvas       size        `json:"canvas"`
	WindowMs     int64       `json:"windowMs"`
	WindowCount  int         `json:"windowCount"`
	Complete     bool        `json:"complete"`
	ReadyWindows []int       `json:"readyWindows"`
	Forced       bool        `json:"forced"`
	Cues         []bitmapCue `json:"cues"`
}

// expectedCues is what an app must see from a set's packs: each object's pixels,
// the cues shown at chosen times, and how the canvas scales to a picture.
type expectedCues struct {
	Objects []struct {
		Cue          int    `json:"cue"`
		Object       int    `json:"object"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		OpaquePixels int    `json:"opaquePixels"`
		PixelsSha256 string `json:"pixelsSha256"`
	} `json:"objects"`
	Probes []struct {
		Why        string `json:"why"`
		CueClockMs int64  `json:"cueClockMs"`
		Shows      []int  `json:"shows"`
	} `json:"probes"`
	Scaling []struct {
		Picture size    `json:"picture"`
		SX      float64 `json:"sx"`
		SY      float64 `json:"sy"`
	} `json:"scaling"`
}

func windowPack(t *testing.T, set string, window int) []byte {
	t.Helper()
	return fixtureFile(t, fmt.Sprintf("bitmap/%s/windows/%d.pack", set, window))
}

// Every object a manifest names is a whole PNG in its window's pack, objects lie
// one after another with nothing between, and each decodes to the pixels the
// set's expected-cues.json holds.
func TestBitmapPacksDecodeToTheirCues(t *testing.T) {
	for _, set := range []string{"hd", "sd", "gap", "tv-small-memory"} {
		t.Run(set, func(t *testing.T) {
			var manifest bitmapManifest
			readFixture(t, "bitmap/"+set+"/manifest.json", &manifest)
			var expected expectedCues
			readFixture(t, "bitmap/"+set+"/expected-cues.json", &expected)

			every := make([]int, manifest.WindowCount)
			packs := make([][]byte, manifest.WindowCount)
			laidOut := make([]int, manifest.WindowCount)
			for window := range packs {
				every[window] = window
				packs[window] = windowPack(t, set, window)
			}
			if !manifest.Complete || !slices.Equal(manifest.ReadyWindows, every) {
				t.Errorf("complete = %v, readyWindows = %v; a complete manifest has every window ready", manifest.Complete, manifest.ReadyWindows)
			}

			seen := 0
			for index, cue := range manifest.Cues {
				if cue.Window != int(cue.StartMs/manifest.WindowMs) || cue.StartMs >= cue.EndMs {
					t.Errorf("cue %d (%d–%d ms) is in window %d", index, cue.StartMs, cue.EndMs, cue.Window)
				}
				if index > 0 && cue.StartMs < manifest.Cues[index-1].StartMs {
					t.Errorf("cue %d starts before cue %d", index, index-1)
				}
				for position, object := range cue.Objects {
					if object.X < 0 || object.Y < 0 || object.X+object.Width > manifest.Canvas.Width || object.Y+object.Height > manifest.Canvas.Height {
						t.Errorf("cue %d object %d lies outside the %dx%d canvas", index, position, manifest.Canvas.Width, manifest.Canvas.Height)
					}
					if object.Off != laidOut[cue.Window] {
						t.Errorf("cue %d object %d starts at %d; the previous object of window %d ends at %d", index, position, object.Off, cue.Window, laidOut[cue.Window])
					}
					laidOut[cue.Window] += object.Len
					pack := packs[cue.Window]
					if object.Off < 0 || object.Len <= 0 || object.Off+object.Len > len(pack) {
						t.Fatalf("cue %d object %d reads %d+%d of a %d-byte pack", index, position, object.Off, object.Len, len(pack))
					}
					config, err := png.DecodeConfig(bytes.NewReader(pack[object.Off : object.Off+object.Len]))
					if err != nil {
						t.Fatalf("cue %d object %d: %v", index, position, err)
					}
					if _, indexed := config.ColorModel.(color.Palette); !indexed || config.Width != object.Width || config.Height != object.Height {
						t.Errorf("cue %d object %d is %dx%d (indexed %v), the manifest says %dx%d indexed", index, position, config.Width, config.Height, indexed, object.Width, object.Height)
					}
					if seen >= len(expected.Objects) {
						t.Fatalf("expected-cues.json has %d objects, the manifest more", len(expected.Objects))
					}
					want := expected.Objects[seen]
					seen++
					hash, opaque, partial := pixelsOf(t, pack[object.Off:object.Off+object.Len])
					if want.Cue != index || want.Object != position || want.Width != object.Width || want.Height != object.Height || want.PixelsSha256 != hash || want.OpaquePixels != opaque {
						t.Errorf("cue %d object %d decodes to %s with %d opaque pixels; expected-cues.json has %+v", index, position, hash, opaque, want)
					}
					if partial != 0 {
						t.Errorf("cue %d object %d has %d partly transparent pixels: the cue sets hold none, png/ holds the soft edges", index, position, partial)
					}
				}
			}
			if seen != len(expected.Objects) {
				t.Errorf("the manifest has %d objects, expected-cues.json %d", seen, len(expected.Objects))
			}
			for window, pack := range packs {
				if laidOut[window] != len(pack) {
					t.Errorf("window %d pack is %d bytes, its objects fill %d", window, len(pack), laidOut[window])
				}
			}

			// The probes are what an app checks its clock lookup against.
			for _, probe := range expected.Probes {
				var shows []int
				for index, cue := range manifest.Cues {
					if cue.StartMs <= probe.CueClockMs && probe.CueClockMs < cue.EndMs && len(cue.Objects) > 0 {
						shows = append(shows, index)
					}
				}
				if !slices.Equal(shows, probe.Shows) {
					t.Errorf("%s: at %d ms the manifest shows cues %v, the probe says %v", probe.Why, probe.CueClockMs, shows, probe.Shows)
				}
			}
			for _, scale := range expected.Scaling {
				sx := float64(scale.Picture.Width) / float64(manifest.Canvas.Width)
				sy := float64(scale.Picture.Height) / float64(manifest.Canvas.Height)
				if math.Abs(sx-scale.SX) > 1e-6 || math.Abs(sy-scale.SY) > 1e-6 {
					t.Errorf("a %dx%d picture scales the canvas by %.6f, %.6f; the fixture says %.6f, %.6f", scale.Picture.Width, scale.Picture.Height, sx, sy, scale.SX, scale.SY)
				}
			}
		})
	}
}

// pixelsOf hashes a PNG's pixels as a client draws them: not premultiplied, four
// bytes a pixel, row by row from the top, a fully transparent pixel as 0,0,0,0
// because decoders disagree about its colour. A platform that premultiplies
// converts back first; the partly transparent pixels in these fixtures are pure
// black or pure white, which come back exactly whatever the rounding.
func pixelsOf(t *testing.T, data []byte) (hash string, opaque, partial int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	bounds := img.Bounds()
	flat := make([]byte, 0, bounds.Dx()*bounds.Dy()*4)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			pixel := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			switch pixel.A {
			case 0:
				pixel = color.NRGBA{}
			case 255:
				opaque++
			default:
				partial++
			}
			flat = append(flat, pixel.R, pixel.G, pixel.B, pixel.A)
		}
	}
	sum := sha256.Sum256(flat)
	return hex.EncodeToString(sum[:]), opaque, partial
}

// An app's own PNG decoder meets both shapes real extraction can produce: an
// 8-bit indexed picture whose transparency is a tRNS chunk, and RGBA. They draw
// the same picture, soft edges included, and png/expected.json holds the pixels
// an app must get from either.
func TestStandalonePNGsAreTheColourTypesTheyName(t *testing.T) {
	var expected struct {
		Width         int    `json:"width"`
		Height        int    `json:"height"`
		OpaquePixels  int    `json:"opaquePixels"`
		PartialPixels int    `json:"partialPixels"`
		PixelsSha256  string `json:"pixelsSha256"`
	}
	readFixture(t, "png/expected.json", &expected)
	for _, want := range []struct {
		file       string
		colourType byte
		kinds      []string
	}{
		{"png/indexed-8bit.png", 3, []string{"IHDR", "PLTE", "tRNS", "IDAT", "IEND"}},
		{"png/rgba-8bit.png", 6, []string{"IHDR", "IDAT", "IEND"}},
	} {
		data := fixtureFile(t, want.file)
		if data[24] != 8 || data[25] != want.colourType {
			t.Errorf("%s has bit depth %d and colour type %d, want 8 and %d", want.file, data[24], data[25], want.colourType)
		}
		var kinds []string
		var alphas []byte
		for _, chunk := range chunksOf(t, data) {
			kinds = append(kinds, chunk.kind)
			if chunk.kind == "tRNS" {
				alphas = chunk.data
			}
		}
		if !slices.Equal(kinds, want.kinds) {
			t.Errorf("%s has chunks %v, want %v", want.file, kinds, want.kinds)
		}
		if want.colourType == 3 && !slices.ContainsFunc(alphas, func(a byte) bool { return a > 0 && a < 255 }) {
			t.Errorf("%s: tRNS %v has no entry between fully transparent and opaque", want.file, alphas)
		}
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("%s: %v", want.file, err)
		}
		hash, opaque, partial := pixelsOf(t, data)
		if config.Width != expected.Width || config.Height != expected.Height || opaque != expected.OpaquePixels || partial != expected.PartialPixels || hash != expected.PixelsSha256 {
			t.Errorf("%s is %dx%d with %d opaque and %d partly transparent pixels, %s; png/expected.json has %+v", want.file, config.Width, config.Height, opaque, partial, hash, expected)
		}
		if partial == 0 {
			t.Errorf("%s has no partly transparent pixel", want.file)
		}
	}
}

type pngChunk struct {
	kind string
	data []byte
}

func chunksOf(t *testing.T, data []byte) (chunks []pngChunk) {
	t.Helper()
	for rest := data[8:]; len(rest) > 0; {
		if len(rest) < 12 || 12+int(binary.BigEndian.Uint32(rest)) > len(rest) {
			t.Fatal("a PNG chunk runs past the end of the file")
		}
		length := int(binary.BigEndian.Uint32(rest))
		chunks = append(chunks, pngChunk{string(rest[4:8]), rest[8 : 8+length]})
		rest = rest[12+length:]
	}
	return chunks
}

// A TV keeps at most a few packs and decodes one cue at a time. The set made for
// it has more windows than that, and windows whose pictures are small to send but
// large to hold, so an app that decodes a whole window to cache it runs out.
func TestSmallMemoryFixtureOutgrowsAWindowCache(t *testing.T) {
	var manifest bitmapManifest
	readFixture(t, "bitmap/tv-small-memory/manifest.json", &manifest)
	var expected expectedCues
	readFixture(t, "bitmap/tv-small-memory/expected-cues.json", &expected)
	if manifest.WindowCount <= 3 {
		t.Errorf("%d windows; a cache of three packs would hold them all", manifest.WindowCount)
	}
	decoded := make([]int, manifest.WindowCount)
	for _, cue := range manifest.Cues {
		for _, object := range cue.Objects {
			decoded[cue.Window] += object.Width * object.Height * 4
		}
	}
	for window, held := range decoded {
		sent := len(windowPack(t, "tv-small-memory", window))
		if held < 32<<20 || sent > 256<<10 {
			t.Errorf("window %d is %d bytes sent and %d decoded, want at most 256 KiB and at least 32 MiB", window, sent, held)
		}
	}
	// The pictures are a little text over a wide, empty picture: mostly transparent,
	// as the case's note says. TestBitmapPacksDecodeToTheirCues holds the counts
	// to the decoded pixels.
	dense := 0
	for _, object := range expected.Objects {
		if object.OpaquePixels*10 > object.Width*object.Height {
			dense++
		}
	}
	if dense > 0 {
		t.Errorf("%d of %d pictures are more than a tenth opaque", dense, len(expected.Objects))
	}
}

// A manifest read while a window is still being read lists the cues of the
// windows that are ready: window 0 alone, the same cues the complete manifest
// lists for it, under the same header.
func TestProgressiveManifestsAreTheFirstWindowOfTheCompleteOne(t *testing.T) {
	for _, set := range []string{"hd", "sd"} {
		t.Run(set, func(t *testing.T) {
			var complete, progressive bitmapManifest
			readFixture(t, "bitmap/"+set+"/manifest.json", &complete)
			readFixture(t, "bitmap/"+set+"/manifest-progressive.json", &progressive)
			var firstWindow []bitmapCue
			for _, cue := range complete.Cues {
				if cue.Window == 0 {
					firstWindow = append(firstWindow, cue)
				}
			}
			if progressive.Complete || !slices.Equal(progressive.ReadyWindows, []int{0}) {
				t.Errorf("complete = %v, readyWindows = %v; a manifest with only window 0 read is not complete and lists [0]", progressive.Complete, progressive.ReadyWindows)
			}
			if progressive.Canvas != complete.Canvas || progressive.WindowMs != complete.WindowMs || progressive.WindowCount != complete.WindowCount || progressive.Forced != complete.Forced {
				t.Errorf("the header is %+v %d %d %v; manifest.json has %+v %d %d %v", progressive.Canvas, progressive.WindowMs, progressive.WindowCount, progressive.Forced, complete.Canvas, complete.WindowMs, complete.WindowCount, complete.Forced)
			}
			if !reflect.DeepEqual(progressive.Cues, firstWindow) {
				t.Errorf("the %d cues listed are not the %d of window 0 in manifest.json", len(progressive.Cues), len(firstWindow))
			}
		})
	}
}
