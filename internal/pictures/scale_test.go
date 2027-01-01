package pictures

import (
	"image"
	"image/color"
	"math/rand/v2"
	"testing"

	"golang.org/x/image/draw"
)

// Noise shows a pixel read from the wrong place, which a flat or smooth source hides.
func TestScaleDrawsWhatScaleInOnePieceDraws(t *testing.T) {
	noise := rand.New(rand.NewPCG(1, 2))
	fill := func(planes ...[]byte) {
		for _, plane := range planes {
			for i := range plane {
				plane[i] = byte(noise.Uint32())
			}
		}
	}
	bounds := image.Rect(0, 0, 97, 61)
	halved := image.NewYCbCr(bounds, image.YCbCrSubsampleRatio420)
	whole := image.NewYCbCr(bounds, image.YCbCrSubsampleRatio444)
	cutout := image.NewNRGBA(bounds)
	grey := image.NewGray(bounds)
	fill(halved.Y, halved.Cb, halved.Cr, whole.Y, whole.Cb, whole.Cr, cutout.Pix, grey.Pix)
	premultiplied := image.NewRGBA(bounds)
	draw.Draw(premultiplied, bounds, cutout, image.Point{}, draw.Src)

	sources := map[string]image.Image{
		"4:2:0":         halved,
		"4:4:4":         whole,
		"with alpha":    cutout,
		"premultiplied": premultiplied,
		"grey":          grey,
		"off origin":    halved.SubImage(image.Rect(3, 5, 90, 52)),
	}
	for name, src := range sources {
		// Smaller, narrower but taller, and larger than one row per core.
		for _, size := range []image.Point{{40, 25}, {13, 50}, {96, 1}} {
			want := image.NewRGBA(image.Rectangle{Max: size})
			draw.CatmullRom.Scale(want, want.Bounds(), src, src.Bounds(), draw.Over, nil)
			got := image.NewRGBA(image.Rectangle{Max: size})
			Scale(got, src)
			for i := range want.Pix {
				// The two add the same weights in a different order, so may round apart.
				if diff := int(got.Pix[i]) - int(want.Pix[i]); diff < -1 || diff > 1 {
					t.Errorf("%s to %v: byte %d is %d, want %d", name, size, i, got.Pix[i], want.Pix[i])
					break
				}
			}
		}
	}
}

type unreadable struct{ image.Image }

func (unreadable) At(int, int) color.Color { panic("unreadable picture") }

// The stream answers a picture that panics while drawing; a panic left on
// another goroutine would end the process instead.
func TestScalePanicsWhereItWasCalled(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("the panic did not reach the caller")
		}
	}()
	Scale(image.NewRGBA(image.Rect(0, 0, 8, 8)), unreadable{image.NewGray(image.Rect(0, 0, 16, 16))})
}
