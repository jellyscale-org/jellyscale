//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/media"
)

// open is the WebVTT of the rig's subtitle file, which an api replica opens for the
// link of a playback that selects it. The film is not where the rig's files are, so
// whatever is made of the file is made from the file alone.
func (b *besideRig) open(t *testing.T) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b.waiting.Segments, b.waiting.SegmentsURI = b.assets, b.sources.Made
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
