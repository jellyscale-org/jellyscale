//go:build integration

package subtitles

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"io"
	"strings"
	"testing"

	typeface "golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// inkOf draws lines of text, one above the other, as the picture of a cue: 1 where
// a letter covers more than half of a pixel.
func inkOf(t *testing.T, lines ...string) (ink []byte, width, height int) {
	t.Helper()
	parsed, err := opentype.Parse(goregular.TTF)
	if err != nil {
		t.Fatal(err)
	}
	face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: 40, DPI: 72, Hinting: typeface.HintingFull})
	if err != nil {
		t.Fatal(err)
	}
	defer face.Close()
	lineHeight, ascent := face.Metrics().Height.Ceil(), face.Metrics().Ascent.Ceil()
	for _, line := range lines {
		width = max(width, typeface.MeasureString(face, line).Ceil())
	}
	width, height = width+8, lineHeight*len(lines)+8
	canvas := image.NewGray(image.Rect(0, 0, width, height))
	drawer := &typeface.Drawer{Dst: canvas, Src: image.White, Face: face}
	for i, line := range lines {
		drawer.Dot = fixed.P(4, 4+i*lineHeight+ascent)
		drawer.DrawString(line)
	}
	ink = make([]byte, width*height)
	for i, shade := range canvas.Pix {
		if shade > 127 {
			ink[i] = 1
		}
	}
	return ink, width, height
}

// The text of a PGS track is what the Tesseract of the image reads in the pictures
// the decoder gives it: its binary, its language pack, and the way a run of it is
// made, which no stand-in shows. The lines are clean, large, and common; this says
// the pieces fit, and nothing of how well a film's own pictures are read.
func TestTesseractReadsTheLinesOfAPGSTrack(t *testing.T) {
	cues := [][]string{
		{"I thought you were in Paris."},
		{"We have to leave right now.", "Get the car, please."},
		{"Where did you put the keys?"},
	}
	var drawn []testenv.Cue
	var want strings.Builder
	want.WriteString("WEBVTT\n\n")
	for i, lines := range cues {
		ink, width, height := inkOf(t, lines...)
		start := 2 + 4*i
		drawn = append(drawn, testenv.Cue{Start: float64(start), End: float64(start + 3), X: 200, Y: 700, W: width, H: height, Ink: ink})
		fmt.Fprintf(&want, "00:00:%02d.000 --> 00:00:%02d.000\n%s\n\n", start, start+3, strings.Join(lines, "\n"))
	}
	src := media.Source{ID: "film", Key: "film.mkv", ETag: "v1",
		Streams: []media.MediaStream{{Index: 2, Type: "Subtitle", Codec: media.CodecPGS, Language: "eng"}}}
	assets := store.NewPosix(t.TempDir())
	d := &derivation{src: src, assets: assets, reader: Tesseract{}, index: 2}
	if err := d.reader.Check("eng"); err != nil {
		t.Fatal(err)
	}
	err := d.derive(t.Context(), "eng", func(_ context.Context, feed feedSet) error {
		return readSup(bytes.NewReader(testenv.PGS(1920, 1080, drawn...)), feed)
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _, err := assets.Open(t.Context(), DerivedKey(src, 2), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	text, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(text) != want.String() {
		t.Errorf("read\n%s\nwant\n%s", text, want.String())
	}
}
