//go:build integration

package transcode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

// A subtitle file beside the film that can't be read for good is hidden until
// it changes, and one that fails for a reason that is not its own is not.

func srtLine(text string) string { return "1\n00:00:01,000 --> 00:00:03,000\n" + text + "\n" }

// besideRig is a rig whose film has one subtitle file beside it, listed as
// library.ListSidecars lists it, at stream 2.
type besideRig struct {
	*rig
	dir     string
	films   store.Store
	assets  store.Store
	waiting *Jobs
}

func newBesideRig(t *testing.T, content string) *besideRig {
	t.Helper()
	testenv.FFmpeg(t)
	r := newRig(t, nil)
	b := &besideRig{rig: r, dir: t.TempDir()}
	b.films = store.NewPosix(b.dir)
	assetDir := t.TempDir()
	b.assets = store.NewPosix(assetDir)
	// The film its row names: a link keeps the version the rig recorded.
	if err := os.Link(filepath.Join(film(t), "film.mkv"), filepath.Join(b.dir, "film.mkv")); err != nil {
		t.Fatal(err)
	}
	r.exec(t, "UPDATE media_sources SET location = $1", "file://"+b.dir)
	r.setMade(t, "file://"+assetDir)
	b.write(t, content)
	b.list(t)
	r.worker(t, nil)
	b.waiting = r.jobs(t)
	return b
}

func (b *besideRig) write(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, "film.en.srt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// list stores the film's tracks as the files beside it are now.
func (b *besideRig) list(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	nearby, _, err := b.films.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var reading media.Reading
	var counter int
	if err := b.pool.QueryRow(ctx, "SELECT tracks, next_index FROM checked_sources").Scan(&reading, &counter); err != nil {
		t.Fatal(err)
	}
	own := []media.MediaStream{{Index: 0, Type: "Video"}, {Index: 1, Type: "Audio"}}
	streams, next, _ := library.ListSidecars(ctx, b.films, store.Object{Key: "film.mkv"}, nearby, own, reading.Streams(), counter, b.log)
	tracks := []media.Track{{Index: 1, Kind: "audio"}}
	for _, s := range streams {
		if s.IsExternal {
			tracks = append(tracks, media.Track{
				Index: s.Index, Kind: "subtitle", Codec: s.Codec, Language: s.Language, Title: s.Title,
				Text: s.IsTextSubtitleStream, Image: s.IsImage(), Beside: true,
				Key: s.Path, Version: s.FileETag, PartnerKey: s.SubPath, PartnerVersion: s.SubETag,
				Fingerprint: s.Fingerprint, Unreadable: s.Unreadable,
			})
		}
	}
	b.updateReadings(t, "tracks = $1", media.Reading{Picture: &media.Picture{Index: 0}, Tracks: tracks})
	b.exec(t, "UPDATE media_sources SET next_index = $1 WHERE id = $2::uuid", next, b.spec.Source)
}

func (b *besideRig) ask(t *testing.T) (subtitles.Track, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return FetchSubtitle(ctx, b.pool, b.waiting.Hub, b.assets, b.spec.Item, b.source(t), 2)
}

func (b *besideRig) hidden(t *testing.T) bool {
	t.Helper()
	return subtitles.Unreadable(b.source(t), 2)
}

// countConversions puts an ffmpeg in front of the real one that notes each
// conversion of a subtitle file, after running before.
func countConversions(t *testing.T, before string) func() int {
	t.Helper()
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	script := "#!/bin/sh\ncase \"$*\" in */input.*) echo run >>" + runs + "; " + before + ";; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		data, _ := os.ReadFile(runs)
		return strings.Count(string(data), "run")
	}
}

// A file that can't be read for good costs one job for as long as it is the
// same file: it is hidden when the job finds out, stays hidden when the film's
// files are listed again, and comes back with its index when it is edited.
func TestABadSubtitleFileCostsOneJobUntilItChanges(t *testing.T) {
	b := newBesideRig(t, "this is not a subtitle file\x00\x01\x02")
	conversions := countConversions(t, ":")
	if b.hidden(t) {
		t.Fatal("a file nobody has read is hidden")
	}
	if _, err := b.ask(t); err == nil {
		t.Fatal("the first ask of a bad file succeeded")
	}
	if !b.hidden(t) || conversions() != 1 || b.subtitleJobRows(t) != 1 {
		t.Fatalf("hidden %v after %d conversions and %d jobs", b.hidden(t), conversions(), b.subtitleJobRows(t))
	}
	for range 2 {
		b.list(t)
		if _, err := b.ask(t); err == nil || !b.hidden(t) {
			t.Fatalf("listed again, the same bad file is asked for again: hidden %v, error %v", b.hidden(t), err)
		}
	}
	if conversions() != 1 || b.subtitleJobRows(t) != 1 {
		t.Errorf("%d conversions and %d jobs for a file that did not change", conversions(), b.subtitleJobRows(t))
	}

	b.write(t, srtLine("fixed"))
	b.list(t)
	if b.hidden(t) {
		t.Fatal("the edited file is still hidden")
	}
	if track, err := b.ask(t); err != nil || !strings.Contains(track.VTT, "fixed") {
		t.Errorf("the edited file: %q %v", track.VTT, err)
	}
}

// A conversion that fails for a reason that is not the file's (the store has
// lost it for a moment, or ffmpeg is killed, as by the OOM killer) leaves the
// track listed, and it is converted at a later ask.
func TestASubtitleFileWhoseConversionFailsForAReasonNotItsOwnStaysListed(t *testing.T) {
	for name, fault := range map[string]struct {
		before string
		lose   bool
	}{
		"the store has lost the file": {before: ":", lose: true},
		"ffmpeg is killed":            {before: "kill -9 $$"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBesideRig(t, srtLine("beside"))
			path := os.Getenv("PATH")
			countConversions(t, fault.before)
			if fault.lose {
				if err := os.Remove(filepath.Join(b.dir, "film.en.srt")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := b.ask(t); err == nil {
				t.Fatal("the ask succeeded despite the fault")
			}
			if b.hidden(t) {
				t.Fatal("a fault that is not the file's hid the track")
			}
			t.Setenv("PATH", path)
			if fault.lose {
				b.write(t, srtLine("beside"))
				b.list(t)
			}
			b.exec(t, "DELETE FROM subtitle_jobs") // Past the failure memory.
			if track, err := b.ask(t); err != nil || !strings.Contains(track.VTT, "beside") {
				t.Errorf("at a later ask: %q %v", track.VTT, err)
			}
		})
	}
}
