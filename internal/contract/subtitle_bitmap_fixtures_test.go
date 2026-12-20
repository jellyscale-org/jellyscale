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
	for _, set := range []string{"hd", "sd", "tv-small-memory"} {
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
					hash, opaque := pixelsOf(t, pack[object.Off:object.Off+object.Len])
					if want.Cue != index || want.Object != position || want.Width != object.Width || want.Height != object.Height || want.PixelsSha256 != hash || want.OpaquePixels != opaque {
						t.Errorf("cue %d object %d decodes to %s with %d opaque pixels; expected-cues.json has %+v", index, position, hash, opaque, want)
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

// pixelsOf hashes a PNG's pixels as a client draws them: not premultiplied, a
// fully transparent pixel as 0,0,0,0 because decoders disagree about its colour.
// A pixel between the two would be rounded differently by each platform, so the
// fixtures hold none.
func pixelsOf(t *testing.T, data []byte) (hash string, opaque int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	bounds := img.Bounds()
	flat := make([]byte, 0, bounds.Dx()*bounds.Dy()*4)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			switch a {
			case 0:
				flat = append(flat, 0, 0, 0, 0)
			case 0xffff:
				flat = append(flat, byte(r>>8), byte(g>>8), byte(b>>8), 255)
				opaque++
			default:
				t.Fatalf("pixel %d,%d has alpha %d of 65535: the fixtures hold only transparent and opaque pixels", x, y, a)
			}
		}
	}
	sum := sha256.Sum256(flat)
	return hex.EncodeToString(sum[:]), opaque
}

// An app's own PNG decoder meets both shapes real extraction can produce: an
// 8-bit indexed picture whose transparency is a tRNS chunk, and RGBA. They draw
// the same picture.
func TestStandalonePNGsAreTheColourTypesTheyName(t *testing.T) {
	hashes := map[string]string{}
	for _, want := range []struct {
		file       string
		colourType byte
		chunks     []string
	}{
		{"png/indexed-8bit.png", 3, []string{"IHDR", "PLTE", "tRNS", "IDAT", "IEND"}},
		{"png/rgba-8bit.png", 6, []string{"IHDR", "IDAT", "IEND"}},
	} {
		data := fixtureFile(t, want.file)
		if data[24] != 8 || data[25] != want.colourType {
			t.Errorf("%s has bit depth %d and colour type %d, want 8 and %d", want.file, data[24], data[25], want.colourType)
		}
		if chunks := chunkTypes(t, data); !slices.Equal(chunks, want.chunks) {
			t.Errorf("%s has chunks %v, want %v", want.file, chunks, want.chunks)
		}
		hashes[want.file], _ = pixelsOf(t, data)
	}
	if hashes["png/indexed-8bit.png"] != hashes["png/rgba-8bit.png"] {
		t.Error("the indexed and the RGBA picture are not the same picture")
	}
}

func chunkTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	for rest := data[8:]; len(rest) > 0; {
		if len(rest) < 12 || 12+int(binary.BigEndian.Uint32(rest)) > len(rest) {
			t.Fatal("a PNG chunk runs past the end of the file")
		}
		types = append(types, string(rest[4:8]))
		rest = rest[12+int(binary.BigEndian.Uint32(rest)):]
	}
	return types
}

// A TV keeps at most a few packs and decodes one cue at a time. The set made for
// it has more windows than that, and windows whose pictures are small to send but
// large to hold, so an app that decodes a whole window to cache it runs out.
func TestSmallMemoryFixtureOutgrowsAWindowCache(t *testing.T) {
	var manifest bitmapManifest
	readFixture(t, "bitmap/tv-small-memory/manifest.json", &manifest)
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
}
