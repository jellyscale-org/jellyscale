package pictures

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"testing"
)

func TestBudgetAdmitsWhatFitsAndNeverWhatCannot(t *testing.T) {
	budget := NewBudget(100)
	if _, err := budget.Take(context.Background(), 101); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("more than the whole budget: %v, want ErrTooLarge", err)
	}
	first, err := budget.Take(context.Background(), 60)
	if err != nil {
		t.Fatal(err)
	}
	given, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := budget.Take(given, 60); !errors.Is(err, context.Canceled) {
		t.Fatalf("while another holds the memory: %v, want to wait", err)
	}
	first()
	second, err := budget.Take(context.Background(), 60)
	if err != nil {
		t.Fatalf("after the first let go: %v", err)
	}
	second()
}

// What decides is read from the header: how the picture is coded, not how big
// its file is.
func TestNeedFollowsHowThePictureIsCoded(t *testing.T) {
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	progressive := bytes.Replace(photo.Bytes(), []byte{0xff, 0xc0}, []byte{0xff, 0xc2}, 1)
	png := func(depth, interlace byte) []byte {
		head := make([]byte, 33)
		head[24], head[25], head[28] = depth, 2, interlace
		return head
	}
	source, sized := image.Pt(4000, 4000), image.Pt(300, 300)
	need := func(format string, data []byte, turned bool) int64 {
		return Need(format, data, source, sized, turned)
	}
	baseline := need("jpeg", photo.Bytes(), false)
	for _, more := range []struct {
		what    string
		is, was int64
	}{
		{"a progressive JPEG than a baseline one", need("jpeg", progressive, false), baseline},
		{"a turned JPEG than an upright one", need("jpeg", photo.Bytes(), true), baseline},
		{"a 16-bit PNG than an 8-bit one", need("png", png(16, 0), false), need("png", png(8, 0), false)},
		{"an interlaced PNG than a plain one", need("png", png(8, 1), false), need("png", png(8, 0), false)},
	} {
		if more.is <= more.was {
			t.Errorf("%s needs %d, want more than %d", more.what, more.is, more.was)
		}
	}
	// 4:2:0 holds half the samples of the picture's three planes.
	if got, want := baseline, int64(4000*4000*3/2+300*300*outputBytes); got != want {
		t.Errorf("a baseline 4:2:0 JPEG needs %d, want %d", got, want)
	}
}
