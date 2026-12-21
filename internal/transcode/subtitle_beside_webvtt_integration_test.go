//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// open is the WebVTT of the rig's subtitle file, which an api replica opens for the
// link of a playback that selects it. The film is not where the rig's files are, so
// whatever is made of the file is made from the file alone.
func (b *besideRig) open(t *testing.T) (string, error) {
	t.Helper()
	return b.openFrom(t, b.assets)
}

// openFrom is open for an api replica whose asset store is assets.
func (b *besideRig) openFrom(t *testing.T, assets store.Store) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b.waiting.Segments, b.waiting.SegmentsURI = assets, b.sources.Made
	source := b.source(t)
	body, err := b.waiting.OpenWebVTT(ctx, ctx, b.spec.Item, source.ID, source.ETag, 2)
	if err != nil {
		return "", err
	}
	defer body.Close()
	text, err := io.ReadAll(body)
	return string(text), err
}

// A subtitle file beside the film is sent as WebVTT, made from the file and not
// from the film: one conversion and one job however often it is opened, and the
// same text from what was stored.
func TestASubtitleFileBesideTheFilmIsOpenedAsWebVTTFromTheFileAlone(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	conversions := countConversions(t, ":")
	first, err := b.open(t)
	if err != nil || !strings.HasPrefix(first, "WEBVTT") || !strings.Contains(first, "beside") {
		t.Fatalf("the subtitle file: %q %v", first, err)
	}
	if again, err := b.open(t); err != nil || again != first {
		t.Errorf("opened again: %q %v, want the text first sent, %q", again, err, first)
	}
	if conversions() != 1 || b.subtitleJobRows(t) != 1 {
		t.Errorf("%d conversions and %d jobs for a file opened twice, want one of each", conversions(), b.subtitleJobRows(t))
	}
}

// What was stored of a subtitle file is not sent once the file is no longer
// beside the film, which is a viewer who picked it and then lost it.
func TestAStoredWebVTTOfASubtitleFileIsNotOpenedOnceTheFileIsGone(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	if _, err := b.open(t); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.dir, "film.en.srt")); err != nil {
		t.Fatal(err)
	}
	b.list(t)
	if text, err := b.open(t); !errors.Is(err, ErrUnreadable) {
		t.Errorf("the subtitle of a file that is gone: %q %v, want it unreadable", text, err)
	}
}

// A subtitle file that can't be read for good is found out by the viewer who
// picks it, once: it is hidden, and no one's ask makes another job. A conversion
// that fails for a reason that is not the file's leaves it listed, and a later ask
// is served.
func TestAWebVTTOfASubtitleFileThatFailsIsHiddenOnlyWhenTheFileIsToBlame(t *testing.T) {
	t.Run("the file is bad", func(t *testing.T) {
		b := newBesideRig(t, "this is not a subtitle file\x00\x01\x02")
		conversions := countConversions(t, ":")
		for range 2 {
			if text, err := b.open(t); !errors.Is(err, ErrUnreadable) {
				t.Fatalf("the subtitle of a bad file: %q %v, want it unreadable", text, err)
			}
		}
		if !b.hidden(t) || conversions() != 1 || b.subtitleJobRows(t) != 1 {
			t.Errorf("hidden %v after %d conversions and %d jobs, want hidden after one of each", b.hidden(t), conversions(), b.subtitleJobRows(t))
		}
	})
	t.Run("ffmpeg is killed", func(t *testing.T) {
		b := newBesideRig(t, srtLine("beside"))
		path := os.Getenv("PATH")
		countConversions(t, "kill -9 $$")
		if text, err := b.open(t); err == nil || errors.Is(err, ErrUnreadable) {
			t.Fatalf("the subtitle with ffmpeg killed: %q %v, want an error that is not the file's", text, err)
		}
		if b.hidden(t) {
			t.Fatal("a fault that is not the file's hid the track")
		}
		t.Setenv("PATH", path)
		b.forgetFailures(t)
		if text, err := b.open(t); err != nil || !strings.Contains(text, "beside") {
			t.Errorf("at a later ask: %q %v", text, err)
		}
	})
}

// A picture subtitle file is not converted as text, whatever asks: a worker that
// tried would find it unreadable and hide a good file.
func TestAPictureSubtitleFileBesideTheFilmIsNotOpenedAsWebVTT(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	conversions := countConversions(t, ":")
	b.updateReadings(t, "tracks = $1", media.Reading{Picture: &media.Picture{Index: 0}, Tracks: []media.Track{
		{Index: 1, Kind: "audio"},
		{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Beside: true, Key: "film.en.sup", Fingerprint: "picture"},
	}})
	if text, err := b.open(t); !errors.Is(err, ErrUnreadable) {
		t.Errorf("the WebVTT of a picture file: %q %v, want it unreadable", text, err)
	}
	if conversions() != 0 || b.subtitleJobRows(t) != 0 || b.hidden(t) {
		t.Errorf("%d conversions and %d jobs for a picture file, hidden %v, want none, and listed", conversions(), b.subtitleJobRows(t), b.hidden(t))
	}
}

// openedKeys notes the key of each object opened of its store.
type openedKeys struct {
	store.Store
	mu   sync.Mutex
	keys []string
}

func (s *openedKeys) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	s.mu.Lock()
	s.keys = append(s.keys, key)
	s.mu.Unlock()
	return s.Store.Open(ctx, key, from, version)
}

// resetAt is a store whose connection drops while the object at key is read: the
// open succeeds, and the body ends in a reset after its first bytes.
type resetAt struct {
	store.Store
	key string
}

type resetBody struct {
	io.ReadCloser
	sent bool
}

func (b *resetBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	}
	b.sent = true
	return b.ReadCloser.Read(p[:min(len(p), 8)])
}

func (s resetAt) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := s.Store.Open(ctx, key, from, version)
	if err != nil || key != s.key {
		return body, object, err
	}
	return &resetBody{ReadCloser: body}, object, nil
}

// vttAndBundle are the keys a conversion of the rig's subtitle file stores: the
// WebVTT, and the object of every format that the burn-in of a film reads.
func (b *besideRig) vttAndBundle(t *testing.T) (vtt, bundle string) {
	t.Helper()
	source := b.source(t)
	return subtitles.WebVTTKey(source, 2), subtitles.Key(source, 2)
}

// remove deletes objects from the rig's asset store.
func (b *besideRig) remove(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if err := b.assets.Delete(context.Background(), key); err != nil {
			t.Fatal(err)
		}
	}
}

// A subtitle file whose WebVTT is stored is sent from that object, as a track inside
// the film is: the object that holds every format, which an api replica would load
// whole into memory to send one, is not opened.
func TestAStoredWebVTTOfASubtitleFileBesideTheFilmIsSentWithoutLoadingTheOtherFormats(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	first, err := b.open(t)
	if err != nil {
		t.Fatal(err)
	}
	opened := &openedKeys{Store: b.assets}
	if again, err := b.openFrom(t, opened); err != nil || again != first {
		t.Fatalf("opened again: %q %v, want the text first sent, %q", again, err, first)
	}
	if vtt, _ := b.vttAndBundle(t); !slices.Equal(opened.keys, []string{vtt}) {
		t.Errorf("the objects opened to send it are %q, want only %q", opened.keys, vtt)
	}
}

// A conversion made by a worker from before the WebVTT was stored left the object of
// every format alone, and a subtitle file with only that is sent from it, with no job.
func TestASubtitleFileBesideTheFilmWhoseOnlyResultIsTheObjectOfEveryFormatIsSent(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	conversions := countConversions(t, ":")
	first, err := b.open(t)
	if err != nil {
		t.Fatal(err)
	}
	vtt, _ := b.vttAndBundle(t)
	b.remove(t, vtt)
	if again, err := b.open(t); err != nil || again != first {
		t.Errorf("opened with only the object of every format: %q %v, want %q", again, err, first)
	}
	if conversions() != 1 || b.subtitleJobRows(t) != 1 {
		t.Errorf("%d conversions and %d jobs, want the one of the first open", conversions(), b.subtitleJobRows(t))
	}
}

// A store that drops its connection while a result is read says nothing of the
// file: the viewer is not told to choose another track, the track stays listed, and
// a later ask is served.
func TestASubtitleFileBesideTheFilmIsNotGivenUpOnWhenTheStoreResetsWhileItsResultIsRead(t *testing.T) {
	b := newBesideRig(t, srtLine("beside"))
	first, err := b.open(t)
	if err != nil {
		t.Fatal(err)
	}
	vtt, bundle := b.vttAndBundle(t)
	b.remove(t, vtt)
	if text, err := b.openFrom(t, resetAt{b.assets, bundle}); err == nil || errors.Is(err, ErrUnreadable) {
		t.Fatalf("the subtitle with the store reset while it was read: %q %v, want an error that is not the file's", text, err)
	}
	if b.hidden(t) {
		t.Fatal("a fault that is not the file's hid the track")
	}
	if again, err := b.open(t); err != nil || again != first {
		t.Errorf("at a later ask: %q %v, want %q", again, err, first)
	}
}

// A result that is gone from the store, or is only a bundle cut short, while the job
// that made it is still remembered as done, is not the file's fault: the viewer is
// told to ask again and not to choose another track. The job runs again once it is old
// enough, which restores what was lost, and the next ask is served.
func TestASubtitleFileBesideTheFilmWhoseResultWasLostIsAskedForAgainAndRestored(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, b *besideRig, vtt, bundle string){
		"both objects are gone": func(t *testing.T, b *besideRig, vtt, bundle string) { b.remove(t, vtt, bundle) },
		"a bundle cut short and no WebVTT": func(t *testing.T, b *besideRig, vtt, bundle string) {
			b.remove(t, vtt)
			if err := b.assets.Put(context.Background(), bundle, strings.NewReader(`{"VTT":"WEBVTT\n\n00:00`)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBesideRig(t, srtLine("beside"))
			conversions := countConversions(t, ":")
			first, err := b.open(t)
			if err != nil {
				t.Fatal(err)
			}
			vtt, bundle := b.vttAndBundle(t)
			damage(t, b, vtt, bundle)
			// Ended in the future is ended within the failure memory, whatever the time the test takes.
			b.exec(t, "UPDATE subtitle_jobs SET ended_at = now() + interval '1 hour'")
			if text, err := b.open(t); !errors.Is(err, ErrJobFailed) || errors.Is(err, ErrUnreadable) {
				t.Fatalf("the subtitle with its result lost: %q %v, want it to be asked for again", text, err)
			}
			if b.hidden(t) || conversions() != 1 {
				t.Fatalf("hidden %v after %d conversions, want listed and the one of the first open", b.hidden(t), conversions())
			}
			b.exec(t, "UPDATE subtitle_jobs SET ended_at = now() - interval '1 hour'")
			if again, err := b.open(t); err != nil || again != first {
				t.Errorf("once the job is old enough: %q %v, want %q", again, err, first)
			}
			if conversions() != 2 {
				t.Errorf("%d conversions, want the first open's and the one that restored the result", conversions())
			}
		})
	}
}
