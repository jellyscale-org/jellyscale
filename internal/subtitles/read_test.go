package subtitles

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"jellyscale/internal/store"
)

// bodyStore opens every key as the same body.
type bodyStore struct {
	store.Store
	body io.Reader
}

func (s bodyStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(s.body), store.Object{}, nil
}

// A stored track that does not parse is missing, so that extraction replaces it,
// but a store that fails while the track is read says nothing of the object: it is
// the store's error, which no one takes for a track that is not there.
func TestReadTellsAnObjectThatDoesNotParseFromAStoreThatFailsWhileReadingIt(t *testing.T) {
	whole, err := io.ReadAll(Track{VTT: "WEBVTT"}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	half := string(whole[:len(whole)/2])
	reset := errors.New("connection reset by peer")
	for name, test := range map[string]struct {
		body  io.Reader
		found bool
		err   error
	}{
		"stored whole":           {strings.NewReader(string(whole)), true, nil},
		"cut short":              {strings.NewReader(half), false, nil},
		"not an object":          {strings.NewReader("not json"), false, nil},
		"reset while it is read": {io.MultiReader(strings.NewReader(half), iotest.ErrReader(reset)), false, reset},
	} {
		t.Run(name, func(t *testing.T) {
			track, found, err := Read(context.Background(), bodyStore{body: test.body}, "key")
			if found != test.found || !errors.Is(err, test.err) {
				t.Errorf("read found %v with error %v, want found %v with error %v", found, err, test.found, test.err)
			}
			if found && track.VTT != "WEBVTT" {
				t.Errorf("read the text %q, want WEBVTT", track.VTT)
			}
		})
	}
}

// A read the run's own time limit cut off is the limit's doing; one the store had failed before it is the store's.
func TestAReadCutOffByTheTimeLimitIsNotAStoreFailure(t *testing.T) {
	ended, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	for cause, want := range map[error]bool{context.DeadlineExceeded: false, io.ErrUnexpectedEOF: true} {
		watched := &watchedStore{}
		watched.cause.Store(&cause)
		watched.failed.Store(true)
		if got := watched.spoiled(ended); got != want {
			t.Errorf("a read that failed with %q: store failure = %t, want %t", cause, got, want)
		}
	}
}
