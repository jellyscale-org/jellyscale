package transcode

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/library"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// endingStore opens every key and gives a body that ends early, as a store does whose
// connection drops in the middle of an object.
type endingStore struct{ store.Store }

type endingBody struct{ sent bool }

func (b *endingBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, io.ErrUnexpectedEOF
	}
	b.sent = true
	return copy(p, "half of it"), nil
}

func (endingStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(&endingBody{}), store.Object{}, nil
}

// A copy out of a store has two ends too. A read of the store that ends early
// (io.ErrUnexpectedEOF) is the store's failure and names it; the local file that could
// not be written is not the store's.
func TestAStoreReadThatEndsEarlyNamesTheStoreAndALocalWriteThatFailsDoesNot(t *testing.T) {
	ctx := context.Background()
	copies := map[string]func(dir string) error{
		"the image subtitle file": func(dir string) error {
			_, err := fetchImageFile(ctx, endingStore{}, mediaStore, dir, playback.Stream{Path: "film.sup"})
			return err
		},
		"a font": func(dir string) error {
			return copyFont(ctx, endingStore{}, "sum", filepath.Join(dir, "font"), mediaStore)
		},
	}
	for name, copyTo := range copies {
		t.Run(name+", the store's read ends early", func(t *testing.T) {
			state, reason := endState(ctx, copyTo(t.TempDir()))
			if state != "failed" || !strings.Contains(reason, mediaStore) {
				t.Errorf("ended %s %q, want failed with %s", state, reason, mediaStore)
			}
		})
		t.Run(name+", the local file cannot be made", func(t *testing.T) {
			state, reason := endState(ctx, copyTo(filepath.Join(t.TempDir(), "no such directory")))
			if state != "failed" || strings.Contains(reason, mediaStore) {
				t.Errorf("ended %s %q, want failed without %s, which did not fail", state, reason, mediaStore)
			}
		})
	}
}

type changingBodyStore struct{ store.Store }

type changingBody struct{}

func (*changingBody) Read([]byte) (int, error) { return 0, store.ErrChanged }

func (changingBodyStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(&changingBody{}), store.Object{}, nil
}

// A beside image subtitle file that changes mid-read wraps its error as a
// BesideReadError so only the beside file is unchecked, not the film.
func TestABesideImageSubtitleChangingMidReadNamesOnlyTheBesideFile(t *testing.T) {
	_, err := fetchImageFile(context.Background(), changingBodyStore{}, mediaStore, t.TempDir(),
		playback.Stream{Path: "film.sup", FileETag: "v1"})
	if !errors.Is(err, store.ErrChanged) {
		t.Fatalf("error = %v; want store.ErrChanged", err)
	}
	var beside *library.BesideReadError
	if !errors.As(err, &beside) {
		t.Fatalf("error = %v; want *library.BesideReadError", err)
	}
	if beside.Path != "film.sup" || beside.Version != "v1" {
		t.Errorf("BesideReadError = %+v; want Path=film.sup Version=v1", beside)
	}
}
