package subtitles

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"
)

// The colours of a picture: how a subtitle is usually drawn, and what a
// palette may hold besides.
var inks = color.Palette{
	color.NRGBA{}, // 0 clear
	color.NRGBA{R: 255, G: 255, B: 255, A: 255}, // 1 white text
	color.NRGBA{R: 255, G: 255, B: 0, A: 255},   // 2 yellow text
	color.NRGBA{A: 255},                         // 3 a black outline
	color.NRGBA{R: 255, G: 255, B: 255, A: 128}, // 4 soft edge of white text
	color.NRGBA{R: 255, G: 255, B: 255, A: 0},   // 5 white that cannot be seen
	color.NRGBA{R: 128, G: 128, B: 128, A: 255}, // 6 grey text
}

// objectAt is a picture of rows of palette indices, '.' for clear.
func objectAt(x, y int, rows ...string) DecodedObject {
	img := image.NewPaletted(image.Rect(0, 0, len(rows[0]), len(rows)), inks)
	for row, text := range rows {
		for col, r := range text {
			if r != '.' {
				img.SetColorIndex(col, row, uint8(r-'0'))
			}
		}
	}
	return DecodedObject{X: x, Y: y, Image: img}
}

// pgmRows is what Tesseract is given, row by row, after checking its header.
func pgmRows(t *testing.T, pgm []byte, width, height int) [][]byte {
	t.Helper()
	header := fmt.Sprintf("P5\n%d %d\n255\n", width, height)
	if !bytes.HasPrefix(pgm, []byte(header)) || len(pgm) != len(header)+width*height {
		t.Fatalf("picture of %d bytes begins %q, want a %dx%d PGM", len(pgm), pgm[:min(len(pgm), 16)], width, height)
	}
	var rows [][]byte
	for pixels := pgm[len(header):]; len(pixels) > 0; pixels = pixels[width:] {
		rows = append(rows, pixels[:width])
	}
	return rows
}

func TestRenderPictureDrawsLightTextDarkOnWhite(t *testing.T) {
	pgm, ok := renderPicture([]DecodedObject{objectAt(300, 900, "1.2", ".34", "566")})
	if !ok {
		t.Fatal("a small picture was refused")
	}
	rows := pgmRows(t, pgm, 3+2*ocrMargin, 3+2*ocrMargin)
	for y, row := range rows {
		for x, shade := range row {
			inside := x >= ocrMargin && x < ocrMargin+3 && y >= ocrMargin && y < ocrMargin+3
			if !inside && shade != 255 {
				t.Fatalf("pixel (%d,%d) of the margin is %d, want white", x, y, shade)
			}
		}
	}
	want := [][]byte{
		{0, 255, 29},    // white text, clear, yellow text
		{255, 255, 127}, // clear, a black outline, the soft edge of white text
		{255, 127, 127}, // white that cannot be seen, then grey text twice
	}
	for y, line := range want {
		for x, shade := range line {
			if got := rows[ocrMargin+y][ocrMargin+x]; got != shade {
				t.Errorf("pixel (%d,%d) of the text is %d, want %d", x, y, got, shade)
			}
		}
	}
}

func TestRenderPictureStacksObjectsInTheOrderTheyAreRead(t *testing.T) {
	small, large := []string{"11", "11"}, []string{"1111", "1111", "1111"}
	for _, c := range []struct {
		name        string
		first, last DecodedObject // in the order they are read
	}{
		{"the upper line first", objectAt(120, 80, small...), objectAt(700, 900, large...)},
		{"the upper line first, though it is the one further right", objectAt(700, 80, small...), objectAt(120, 900, large...)},
		{"on one line, the left first", objectAt(100, 500, small...), objectAt(900, 500, large...)},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, order := range [][]DecodedObject{{c.first, c.last}, {c.last, c.first}} {
				pgm, ok := renderPicture(order)
				if !ok {
					t.Fatal("a picture of two objects was refused")
				}
				// The wider object sets the width; the gap and the margins make the height.
				rows := pgmRows(t, pgm, 4+2*ocrMargin, 2+ocrGap+3+2*ocrMargin)
				ink := func(y int) string {
					var line strings.Builder
					for _, shade := range rows[y][ocrMargin : ocrMargin+4] {
						line.WriteByte(map[byte]byte{0: '#', 255: '.'}[shade])
					}
					return line.String()
				}
				if got := ink(ocrMargin); got != "##.." {
					t.Fatalf("the top of the picture holds %q, want the first object, at the left", got)
				}
				if got := ink(ocrMargin + 2); got != "...." {
					t.Fatalf("the gap holds %q, want white", got)
				}
				if got := ink(ocrMargin + 2 + ocrGap); got != "####" {
					t.Fatalf("below the gap the picture holds %q, want the last object", got)
				}
			}
		})
	}
}

func TestRenderPictureKeepsToTheLimitsOfABitmap(t *testing.T) {
	wide := func(w, h int) []DecodedObject {
		rows := make([]string, h)
		for i := range rows {
			rows[i] = strings.Repeat("1", w)
		}
		return []DecodedObject{objectAt(0, 0, rows...)}
	}
	// With its margins the picture is at the limits of the area (1920x1080), and one row more is past it.
	if _, ok := renderPicture(wide(1920-2*ocrMargin, 1080-2*ocrMargin)); !ok {
		t.Error("a picture of exactly the largest area was refused")
	}
	if _, ok := renderPicture(wide(1920-2*ocrMargin, 1080-2*ocrMargin+1)); ok {
		t.Error("a picture of more than the largest area was drawn")
	}
	if _, ok := renderPicture(wide(MaxBitmapSide, 1)); ok {
		t.Error("a picture that its margins make wider than a bitmap may be was drawn")
	}
	if _, ok := renderPicture(nil); ok {
		t.Error("a cue of no objects was drawn")
	}
}

func TestRenderPictureDoesNotChangeTheCue(t *testing.T) {
	objects := []DecodedObject{objectAt(700, 900, "1"), objectAt(120, 80, "1")}
	renderPicture(objects)
	if objects[0].Y != 900 || objects[1].Y != 80 {
		t.Fatalf("objects = %+v, want the order the cue has them in", objects)
	}
}
