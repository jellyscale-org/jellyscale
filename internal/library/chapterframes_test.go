package library

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"testing"
	"time"
)

func TestAFrameIsLookedForInsideItsChapter(t *testing.T) {
	const s = time.Second
	for _, test := range []struct {
		name       string
		start, end time.Duration
		want       []time.Duration
	}{
		{"a long chapter", 100 * s, 400 * s, []time.Duration{110 * s, 130 * s, 102 * s}},
		{"half of a short one is the furthest", 100 * s, 112 * s, []time.Duration{106 * s, 102 * s}},
		{"a chapter of three seconds has one place", 0, 3 * s, []time.Duration{1500 * time.Millisecond}},
		{"one that ends where it starts", 100 * s, 100 * s, []time.Duration{100 * s}},
		{"one that starts past the film's end", 100 * s, 60 * s, []time.Duration{100 * s}},
	} {
		if got := chapterSpots(test.start, test.end); !slices.Equal(got, test.want) {
			t.Errorf("%s: looked at %v, want %v", test.name, got, test.want)
		}
	}
}

// A chapter ends where the next one in time starts, whatever order the file
// lists them in, and the last at the film's end.
func TestChaptersEndAtTheNextStartInTime(t *testing.T) {
	const s = time.Second
	got := chapterEnds([]time.Duration{60 * s, 0, 30 * s, 30 * s}, 90*s)
	if want := []time.Duration{90 * s, 30 * s, 60 * s, 60 * s}; !slices.Equal(got, want) {
		t.Errorf("ends %v, want %v", got, want)
	}
	// With no known length the last chapter is long enough for every place.
	got = chapterEnds([]time.Duration{40 * s}, 0)
	if got[0] < 100*s {
		t.Errorf("the last chapter of a film of unknown length ends at %v", got[0])
	}
}

func picture(t *testing.T, luma func(x, y int) uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.SetGray(x, y, color.Gray{Y: luma(x, y)})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestNearlyBlackAndFlatFramesArePoor(t *testing.T) {
	blocks := func(low, high uint8) func(x, y int) uint8 {
		return func(x, _ int) uint8 {
			if x < 32 {
				return low
			}
			return high
		}
	}
	for _, test := range []struct {
		name string
		luma func(x, y int) uint8
		poor bool
	}{
		{"black", func(int, int) uint8 { return 0 }, true},
		{"flat grey", func(int, int) uint8 { return 120 }, true},
		{"nearly white", blocks(220, 255), true},
		{"mostly black with a small light", func(x, y int) uint8 {
			if x < 8 && y < 32 {
				return 200
			}
			return 10
		}, true},
		{"a scene", blocks(40, 180), false},
	} {
		_, poor, err := judgeFrame(picture(t, test.luma))
		if err != nil {
			t.Fatal(err)
		}
		if poor != test.poor {
			t.Errorf("%s: poor is %v", test.name, poor)
		}
	}
	// The most varied of poor frames is the one to keep.
	dim, _, _ := judgeFrame(picture(t, blocks(10, 20)))
	dimmer, _, _ := judgeFrame(picture(t, blocks(10, 12)))
	if dim <= dimmer {
		t.Errorf("spread %v for the more varied frame, %v for the flatter", dim, dimmer)
	}
}
