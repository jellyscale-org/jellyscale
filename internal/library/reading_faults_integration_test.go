//go:build integration

package library

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// madeObject makes a film with ffmpeg, in a store of its own.
func madeObject(t *testing.T, name string, args ...string) (store.Store, store.Object) {
	t.Helper()
	folder := t.TempDir()
	full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
	if out, err := testenv.Command(t, "ffmpeg", append(full, filepath.Join(folder, name))...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	films := store.NewPosix(folder)
	object, err := films.Stat(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return films, object
}

func shortFilm(t *testing.T, name string, more ...string) (store.Store, store.Object) {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3", "-c:v", "libx264", "-preset", "ultrafast", "-g", "24"}
	return madeObject(t, name, append(args, more...)...)
}

func quietRead(films store.Store, object store.Object) (Probe, error) {
	return ReadFilm(context.Background(), films, object, slog.New(slog.DiscardHandler))
}

// refusingStore refuses every request after the first allowed ones, and counts
// those that ask for no version.
type refusingStore struct {
	store.Store
	allowed         int64
	asked, unpinned atomic.Int64
}

func (films *refusingStore) refuses(version string) bool {
	if version == "" {
		films.unpinned.Add(1)
	}
	return films.asked.Add(1) > films.allowed
}

func (films *refusingStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	if films.refuses(version) {
		return nil, store.Object{}, store.ErrRefused
	}
	return films.Store.Open(ctx, key, from, version)
}

func (films *refusingStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	if films.refuses(version) {
		return nil, store.ErrRefused
	}
	return films.Store.ReadRange(ctx, key, from, length, version)
}

// Whichever request the store gives up on, nothing partly read comes back, and
// every request asks for the one version being read.
func TestAStoreThatRefusesAnyRequestNeverGivesAPartReading(t *testing.T) {
	for _, name := range []string{"film.mkv", "film.mp4"} {
		t.Run(name, func(t *testing.T) {
			films, object := shortFilm(t, name)
			whole, err := quietRead(films, object)
			if err != nil || len(whole.Keyframes) == 0 {
				t.Fatalf("the film reads as %v with %d keyframes", err, len(whole.Keyframes))
			}
			for allowed := int64(0); ; allowed++ {
				refusing := &refusingStore{Store: films, allowed: allowed}
				probe, err := quietRead(refusing, object)
				if unpinned := refusing.unpinned.Load(); unpinned != 0 {
					t.Fatalf("%d requests asked for no version", unpinned)
				}
				if refusing.asked.Load() <= allowed {
					break
				}
				if !errors.Is(err, store.ErrRefused) {
					t.Errorf("refused after %d requests, the reading gave %v with %d keyframes; want the refusal",
						allowed, err, len(probe.Keyframes))
				}
			}
		})
	}
}

// slowStore gives a film in small pieces, as a weak link does.
type slowStore struct {
	store.Store
	reads *atomic.Int64
}

type slowBody struct {
	io.ReadCloser
	reads *atomic.Int64
}

func (body slowBody) Read(into []byte) (int, error) {
	time.Sleep(100 * time.Millisecond)
	body.reads.Add(1)
	return body.ReadCloser.Read(into[:min(len(into), 8<<10)])
}

func (films slowStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := films.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return slowBody{body, films.reads}, object, nil
}

// The stall bound is shortened, which could hide nothing here: the pieces come
// many times within it, and the whole film takes longer than it.
func TestASlowStoreIsNotTakenForAToolThatStopped(t *testing.T) {
	was := readingStall
	readingStall = 2 * time.Second
	t.Cleanup(func() { readingStall = was })
	films, object := shortFilm(t, "film.mkv", "-qp", "0")
	if object.Size < 300<<10 {
		t.Fatalf("the film is %d bytes: too small to take longer than the stall bound", object.Size)
	}
	reads := &atomic.Int64{}
	if _, err := quietRead(slowStore{Store: films, reads: reads}, object); err != nil {
		t.Errorf("a film read slowly failed: %v", err)
	}
	// Each piece sleeps 100 ms, so 25 pieces guarantee the read outlasted the 2 s stall bound.
	if got := reads.Load(); got < 25 {
		t.Fatalf("the tool made only %d slow reads (under the 2 s stall bound); the check did not exercise stall progress", got)
	}
}

func TestAnIndexPastItsLimitLeavesTheRestOfTheFilmRead(t *testing.T) {
	was := maxKeyframes
	maxKeyframes = 1
	t.Cleanup(func() { maxKeyframes = was })
	films, object := shortFilm(t, "film.mkv")
	probe, err := quietRead(films, object)
	if err != nil || !probe.KeyframesOverLimit || probe.Keyframes == nil || len(probe.Keyframes) != 0 {
		t.Fatalf("%v, over the limit %v, keyframes %v; want a reading with the index left out", err, probe.KeyframesOverLimit, probe.Keyframes)
	}
	if probe.Picture.Codec != "h264" || probe.Chapters == nil || !slices.Equal(probe.Limits, []string{"keyframes"}) {
		t.Errorf("picture %q, chapters %v, limits %v; want the rest read and the limit named", probe.Picture.Codec, probe.Chapters, probe.Limits)
	}
}

// countedStore counts the bytes taken from a store.
type countedStore struct {
	store.Store
	bytes *atomic.Int64
}

func (films countedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := films.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return servedBody{body, films.bytes, maxToolBytes}, object, nil
}

// The picture's last group of frames is one second of a 40 second film, and the
// one before it is most of the film: only the last is to be read.
func TestTheVideoEndIsReadFromTheLastKeyframeAndNotTheOneBefore(t *testing.T) {
	films, object := madeObject(t, "film.mkv", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=40,noise=alls=40:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "18", "-g", "100000", "-sc_threshold", "0",
		"-force_key_frames", "expr:eq(n,0)+eq(n,120)+eq(n,936)")
	var read atomic.Int64
	probe, err := quietRead(countedStore{films, &read}, object)
	if err != nil || len(probe.Keyframes) != 3 {
		t.Fatalf("%v with keyframes %v; want three", err, probe.Keyframes)
	}
	if end := probe.VideoEnd; end < 399_000_000 || end > 401_000_000 {
		t.Errorf("the video ends at %d ticks; want 40 s", end)
	}
	if read.Load() > object.Size/2 {
		t.Errorf("reading took %d bytes of a film of %d; want less than the long group of frames before the last", read.Load(), object.Size)
	}
}
