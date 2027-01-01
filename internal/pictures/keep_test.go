package pictures

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

// kept is every file in made under the picture's folder, each with its width.
func kept(t *testing.T, made store.Store, of collection.PictureFile) map[string]int {
	t.Helper()
	objects, _, err := made.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, object := range objects {
		name, ok := strings.CutPrefix(object.Key, of.CopyFolder()+"/")
		if !ok {
			t.Fatalf("%s is not in the picture's folder", object.Key)
		}
		body, _, err := made.Open(context.Background(), object.Key, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil {
			t.Fatal(err)
		}
		picture, err := decode(context.Background(), data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		found[name] = picture.Bounds().Dx()
		format := Format(data)
		if _, named, sized := strings.Cut(name, "."); sized && named != format {
			t.Errorf("%s holds %s", name, format)
		}
	}
	return found
}

func checkKept(t *testing.T, got, want map[string]int) {
	t.Helper()
	names := func(files map[string]int) []string {
		var out []string
		for name := range files {
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	if !slices.Equal(names(got), names(want)) {
		t.Fatalf("kept %v, want %v", names(got), names(want))
	}
	for name, width := range want {
		if got[name] != width {
			t.Errorf("%s is %d wide, want %d", name, got[name], width)
		}
	}
}

var beside = collection.PictureFile{Location: "films", Key: "A/poster.jpg", Version: "v1"}

func jpegBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewNRGBA(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestKeepMakesEachSmallerSizeInBothFormats(t *testing.T) {
	made := store.NewPosix(t.TempDir())
	if err := Keep(context.Background(), made, beside, jpegBytes(t, 800, 1200)); err != nil {
		t.Fatal(err)
	}
	checkKept(t, kept(t, made, beside), map[string]int{
		"original": 800, "300.jpeg": 300, "300.webp": 300, "600.jpeg": 600, "600.webp": 600,
	})
}

func TestKeepNeverEnlarges(t *testing.T) {
	made := store.NewPosix(t.TempDir())
	if err := Keep(context.Background(), made, beside, jpegBytes(t, 300, 450)); err != nil {
		t.Fatal(err)
	}
	checkKept(t, kept(t, made, beside), map[string]int{"original": 300})
}

func TestKeepMakesNoSecondCopyOfAPictureInTheMadeLocation(t *testing.T) {
	made := store.NewPosix(t.TempDir())
	provider := collection.PictureFile{Location: "made", Key: "metadata/posters/x/y", Version: "v1", Immutable: true}
	if err := Keep(context.Background(), made, provider, jpegBytes(t, 400, 600)); err != nil {
		t.Fatal(err)
	}
	checkKept(t, kept(t, made, provider), map[string]int{"300.jpeg": 300, "300.webp": 300})
}

// A picture half copied in has a good header and no good body.
func TestKeepKeepsNothingOfAPictureThatDoesNotDecode(t *testing.T) {
	var whole bytes.Buffer
	if err := png.Encode(&whole, image.NewNRGBA(image.Rect(0, 0, 200, 300))); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"half a picture": whole.Bytes()[:whole.Len()/2],
		"no picture":     []byte("<html>"),
		"nothing":        nil,
	} {
		made := store.NewPosix(t.TempDir())
		if err := Keep(context.Background(), made, beside, data); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
		checkKept(t, kept(t, made, beside), map[string]int{})
	}
}
