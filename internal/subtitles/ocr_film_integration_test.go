//go:build integration

package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// The derivation against films ffmpeg wrote, which the cue points of the film
// read by ranges, or the whole film through ffmpeg, give the text of.

// Three cues as wide as the text the stub reader gives them says, from different
// seconds and heights.
var derivedCues = []testenv.Cue{
	{Start: 6, End: 10, X: 660, Y: 100, W: 300, H: 60},
	{Start: 14, End: 18, X: 660, Y: 500, W: 340, H: 60},
	{Start: 22, End: 30, X: 660, Y: 860, W: 380, H: 60},
}

const derivedText = `WEBVTT

00:00:06.000 --> 00:00:10.000
line 300

00:00:14.000 --> 00:00:18.000
line 340

00:00:22.000 --> 00:00:30.000
line 380

`

var (
	filmCacheOnce sync.Once
	filmCacheDir  string
)

// filmCache is where the films are kept for the tests of the binary, which
// TestMain removes.
func filmCache(t *testing.T) string {
	t.Helper()
	filmCacheOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ocr-films-")
		if err != nil {
			t.Fatal(err)
		}
		filmCacheDir = dir
	})
	return filmCacheDir
}

// ocrFilm is a film of 40 seconds with the cues as its PGS track, written by
// ffmpeg with the arguments of its output, and what a worker would be given of
// it. Its audio is noise, so that the film is a few megabytes and reading all of
// it is not reading the track by its cue points.
type ocrFilm struct {
	films  *countingFilmStore
	src    media.Source
	cues   library.ImageCues
	size   int64
	index  int
	dir    string
	assets store.Store
}

func newOCRFilm(t *testing.T, cues []testenv.Cue, extension string, output ...string) ocrFilm {
	t.Helper()
	testenv.FFmpeg(t)
	dir := t.TempDir()
	keyParts := append([]string{"ocr-film-v1", fmt.Sprint(cues)}, output...)
	testenv.CachedFile(t, filmCache(t), keyParts, extension, filepath.Join(dir, "film"+extension), func(out string) error {
		sup := filepath.Join(filepath.Dir(out), "track.sup")
		if err := os.WriteFile(sup, testenv.PGS(1920, 1080, cues...), 0o644); err != nil {
			return err
		}
		args := []string{"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=40",
			"-f", "lavfi", "-i", "anoisesrc=d=40:c=white:r=48000:a=0.5",
			"-i", sup, "-map", "0:v", "-map", "1:a", "-map", "2:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-c:a", "flac", "-c:s", "copy",
			"-metadata:s:s:0", "language=eng"}
		args = append(append(args, output...), out)
		if output, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("ffmpeg %v: %w: %s", args, err, output)
		}
		return nil
	})
	return describeFilm(t, dir, "film"+extension)
}

// describeFilm reads the film at name in dir as the library does: the probe's
// container, start and tracks, and the cue points of the Matroska index.
func describeFilm(t *testing.T, dir, name string) ocrFilm {
	t.Helper()
	ctx := context.Background()
	films := &countingFilmStore{Store: store.NewPosix(dir)}
	object, err := films.Stat(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	f := ocrFilm{films: films, size: object.Size, dir: dir, assets: store.NewPosix(t.TempDir()), index: -1}
	for _, track := range probe.Tracks {
		if track.Codec == media.CodecPGS {
			f.index = track.Index
		}
	}
	if f.index < 0 {
		t.Fatalf("the film has no PGS track: %+v", probe.Tracks)
	}
	f.src = media.Source{ID: "film", Key: name, ETag: object.ETag, Size: object.Size, Container: probe.Container,
		Streams: (media.Reading{Tracks: probe.Tracks}).Streams()}
	if probe.StartMs != nil {
		f.src.StartMs = *probe.StartMs
	}
	if probe.Container == "mkv" {
		if f.cues, err = library.ReadImageCuesVersion(ctx, films, name, object.Size, object.ETag); err != nil && !errors.Is(err, library.ErrNoIndex) {
			t.Fatal(err)
		}
	}
	return f
}

// derive runs the derivation as a worker does, with a reader that names a text
// after the width of its cue's picture, and returns what it did and what it stored.
func (f ocrFilm) derive(t *testing.T) (stats DerivedStats, text string, stored bool, err error) {
	t.Helper()
	stats, err = DeriveText(context.Background(), f.src, f.films, f.assets, f.cues, stubReader{}, f.index, 0, slog.New(slog.DiscardHandler))
	body, _, openErr := f.assets.Open(context.Background(), DerivedKey(f.src, f.index), 0, "")
	if errors.Is(openErr, store.ErrNotFound) {
		return stats, "", false, err
	}
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer body.Close()
	data, readErr := io.ReadAll(body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return stats, string(data), true, err
}

// A film with the Cues of its index has its track read by those: some kilobytes
// of its head and Cues and of each cue's packets, not the megabytes it holds.
func TestDeriveTextReadsAFilmByTheCuePointsOfItsTrack(t *testing.T) {
	f := newOCRFilm(t, derivedCues, ".mkv")
	stats, text, stored, err := f.derive(t)
	if err != nil {
		t.Fatal(err)
	}
	if !stored || text != derivedText {
		t.Errorf("stored %v: %q, want %q", stored, text, derivedText)
	}
	if stats.Path != PathRanged || stats.Cause != "" || stats.Cues != len(derivedCues) || stats.Written != len(derivedCues) {
		t.Errorf("stats = %+v", stats)
	}
	if stats.FilmBytes == 0 || stats.FilmBytes > f.size/10 || stats.FilmBytes > f.films.bytesRead.Load() {
		t.Errorf("read %d bytes of the film for the track, %d of the %d it holds", stats.FilmBytes, f.films.bytesRead.Load(), f.size)
	}
	// Every display set of the track is the packet of one cue point.
	if stats.CuePoints == 0 || stats.CuePoints != stats.DisplaySets {
		t.Errorf("%d cue points led to %d display sets", stats.CuePoints, stats.DisplaySets)
	}
}

// A film with no cue points that lead to the track is read whole, once, by ffmpeg,
// and gives the same text: a Matroska without Cues (a live one writes none), and
// a film whose reading says another container, though it has Cues. No container
// ffmpeg can write holds a PGS track that it reads back (MPEG-TS gets a data stream,
// and a bare .sup is not one the confined ffmpeg reads), so the second is a Matroska
// that the reading of the film calls MPEG-TS.
func TestDeriveTextReadsTheWholeFilmWhenItHasNoCuePointsOfTheTrack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		film  func(*testing.T) ocrFilm
		cause string
	}{
		{"no Cues", func(t *testing.T) ocrFilm { return newOCRFilm(t, derivedCues, ".mkv", "-live", "1") }, "no-cues"},
		{"not Matroska", func(t *testing.T) ocrFilm {
			f := newOCRFilm(t, derivedCues, ".mkv")
			f.src.Container = "mpegts"
			return f
		}, "not-matroska"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.film(t)
			stats, text, stored, err := f.derive(t)
			if err != nil {
				t.Fatal(err)
			}
			if !stored || text != derivedText {
				t.Errorf("stored %v: %q, want %q", stored, text, derivedText)
			}
			if stats.Path != PathFallback || stats.Cause != tc.cause {
				t.Errorf("read by %s for %q, want %s for %s", stats.Path, stats.Cause, PathFallback, tc.cause)
			}
			if stats.FilmBytes < f.size/2 || stats.FilmReads == 0 {
				t.Errorf("read %d bytes in %d reads of the %d of the film", stats.FilmBytes, stats.FilmReads, f.size)
			}
		})
	}
}

// A film's clock need not start at zero: this one starts at two seconds, and the
// cues of its track are at the times a viewer's clock gives them, by either way
// of reading it.
func TestDeriveTextGivesTheCuesTheTimesOfAFilmThatStartsLate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output []string
		path   string
	}{
		{"by cue points", []string{"-output_ts_offset", "2"}, PathRanged},
		{"by the whole film", []string{"-output_ts_offset", "2", "-live", "1"}, PathFallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOCRFilm(t, derivedCues, ".mkv", tc.output...)
			if f.src.StartMs != 2000 {
				t.Fatalf("the film starts at %d ms, want 2000", f.src.StartMs)
			}
			stats, text, _, err := f.derive(t)
			if err != nil {
				t.Fatal(err)
			}
			if text != derivedText || stats.Path != tc.path {
				t.Errorf("read by %s: %q, want by %s %q", stats.Path, text, tc.path, derivedText)
			}
		})
	}
}

// A film cut short is refused for good and stores nothing, though ffmpeg would read
// what is left of it without a word: the Segment of its head says it holds more
// than the file does. A film whose Cues are cut off is not read whole in its place.
func TestDeriveTextRefusesAFilmCutShortAndStoresNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output []string
		path   string
	}{
		{"with the Cues at its end", nil, PathFallback},
		{"with the Cues at its start", []string{"-reserve_index_space", strconv.Itoa(64 << 10)}, PathRanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			whole := newOCRFilm(t, derivedCues, ".mkv", tc.output...)
			body, err := os.ReadFile(filepath.Join(whole.dir, "film.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "film.mkv"), body[:len(body)*6/10], 0o644); err != nil {
				t.Fatal(err)
			}
			f := describeFilm(t, dir, "film.mkv")
			stats, _, stored, err := f.derive(t)
			if !errors.Is(err, ErrBadFile) {
				t.Fatalf("got %v, want a refusal (ErrBadFile)", err)
			}
			if stored {
				t.Error("a film that is cut short has a text stored")
			}
			if stats.Path != tc.path {
				t.Errorf("read by %s, want %s", stats.Path, tc.path)
			}
			// Nothing of the track was read, and ffmpeg did not run.
			if stats.DisplaySets != 0 || (stats.Path == PathFallback && (stats.FilmBytes != 0 || stats.FilmReads != 0)) {
				t.Errorf("stats = %+v", stats)
			}
		})
	}
}
