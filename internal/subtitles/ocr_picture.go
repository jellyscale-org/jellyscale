package subtitles

import (
	"cmp"
	"fmt"
	"image/color"
	"slices"
)

const (
	// ocrMargin is the white around the text of a picture, which Tesseract
	// reads better than text cut to the ink.
	ocrMargin = 16
	// ocrGap is the white between the objects of a cue: its lines, or its speakers.
	ocrGap = 12
)

// renderPicture draws the objects of a cue as the PGM that Tesseract is given:
// the objects top to bottom as a viewer reads them, dark on white. ok is false
// for a picture past the limits of a bitmap.
//
// Subtitles are light text, often in an outline darker than the text, over
// clear pixels. A colour is drawn as it looks over black, inverted: light text
// is dark, and clear pixels and a dark outline are white. Dark text in a light
// outline is not read.
func renderPicture(objects []DecodedObject) (pgm []byte, ok bool) {
	objects = slices.Clone(objects)
	slices.SortStableFunc(objects, func(a, b DecodedObject) int {
		return cmp.Or(cmp.Compare(a.Y, b.Y), cmp.Compare(a.X, b.X))
	})
	width, height := 0, ocrMargin
	for _, o := range objects {
		width = max(width, o.Image.Bounds().Dx())
		height += o.Image.Bounds().Dy() + ocrGap
	}
	width, height = width+2*ocrMargin, height-ocrGap+ocrMargin
	if len(objects) == 0 || !validBitmapDims(width, height) {
		return nil, false
	}

	pgm = fmt.Appendf(nil, "P5\n%d %d\n255\n", width, height)
	header := len(pgm)
	pgm = append(pgm, slices.Repeat([]byte{255}, width*height)...)
	y := ocrMargin
	for _, o := range objects {
		var shades [256]byte
		for i, c := range o.Image.Palette[:min(len(o.Image.Palette), len(shades))] {
			shades[i] = shade(c)
		}
		bounds := o.Image.Bounds()
		for row := range bounds.Dy() {
			from := o.Image.PixOffset(bounds.Min.X, bounds.Min.Y+row)
			to := header + (y+row)*width + ocrMargin
			for i, index := range o.Image.Pix[from : from+bounds.Dx()] {
				pgm[to+i] = shades[index]
			}
		}
		y += bounds.Dy() + ocrGap
	}
	return pgm, true
}

// shade is how dark Tesseract is given a colour: 0 for the brightest, 255 for
// what is clear or black.
func shade(c color.Color) byte {
	r, g, b, _ := c.RGBA() // Premultiplied by its alpha, so a clear colour is black.
	return 255 - byte((299*r+587*g+114*b)/1000>>8)
}
