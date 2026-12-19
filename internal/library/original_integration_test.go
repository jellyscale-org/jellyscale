//go:build integration

package library

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"testing"

	"jellyscale/internal/testenv"
)

// ffprobed is what ffprobe itself says of a file, before anything of ours reads
// it.
func ffprobed(t *testing.T, name string, body []byte) ffprobeOutput {
	t.Helper()
	out, err := testenv.Command(t, "ffprobe", "-v", "error", "-show_streams", "-of", "json", writtenFile(t, name, body)).Output()
	if err != nil {
		t.Fatal(err)
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed
}

// readTracks reads a film whole, as the reader does, and gives its container
// and what it says of each of its tracks.
func readTracks(t *testing.T, extension string, body []byte) (container string, marks []string) {
	t.Helper()
	films, object := onDiskFilm(t, extension, body)
	probe, err := ReadFilm(context.Background(), films, object, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, track := range probe.Tracks {
		marks = append(marks, track.Kind+" "+markOf(track))
	}
	return probe.Container, marks
}

// A film's own marks are read from the file, whole, as the reader reads it: a
// Matroska film says original, dub or nothing of each sound track, and never of
// a subtitle track. A film in any other container says nothing, though ffprobe
// reports a mark for an MP4 whose kind box names a dub, and for a WebM written
// with one.
func TestAFilmsSoundMarksAreReadFromItsMatroskaFileOnly(t *testing.T) {
	testenv.FFmpeg(t)
	cues := writtenFile(t, "cues.srt", []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n"))
	inputs := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "lavfi", "-i", "sine=frequency=660:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2"}
	threeSounds := []string{"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
	silent := slices.Concat(inputs, threeSounds)
	marked := slices.Concat(inputs, []string{"-i", cues}, threeSounds, []string{"-map", "4:s", "-c:s", "srt",
		"-disposition:a:0", "original", "-disposition:a:1", "dub", "-disposition:s:0", "original"})

	t.Run("a Matroska film's own marks", func(t *testing.T) {
		container, marks := readTracks(t, ".mkv", describedFilm(t, ".mkv", marked...))
		if want := []string{"audio original", "audio dub", "audio silent", "subtitle silent"}; container != "mkv" || !slices.Equal(marks, want) {
			t.Errorf("the film is a %s and its tracks are %q, want an mkv with %q", container, marks, want)
		}
	})

	t.Run("a Matroska film with no marks says nothing", func(t *testing.T) {
		container, marks := readTracks(t, ".mkv", describedFilm(t, ".mkv", silent...))
		if want := []string{"audio silent", "audio silent", "audio silent"}; container != "mkv" || !slices.Equal(marks, want) {
			t.Errorf("the film is a %s and its tracks are %q, want an mkv with %q", container, marks, want)
		}
	})

	t.Run("an MP4 that names a dub says nothing", func(t *testing.T) {
		body := describedFilm(t, ".mp4", slices.Concat(silent, []string{"-disposition:a:0", "dub"})...)
		if parsed := ffprobed(t, "film.mp4", body); parsed.Streams[1].Disposition.Dub != 1 {
			t.Fatalf("ffprobe reports the MP4's first sound track as %+v; the fixture is not the case it stands for", parsed.Streams[1].Disposition)
		}
		container, marks := readTracks(t, ".mp4", body)
		if want := []string{"audio silent", "audio silent", "audio silent"}; container != "mp4" || !slices.Equal(marks, want) {
			t.Errorf("the film is a %s and its tracks are %q, want an mp4 with %q", container, marks, want)
		}
	})

	t.Run("a WebM that carries a mark says nothing", func(t *testing.T) {
		av1Opus := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
			"-c:v", "libsvtav1", "-preset", "10", "-c:a", "libopus", "-disposition:a:0", "original"}
		body := webmDocTypeOn(t, describedFilm(t, ".mkv", av1Opus...))
		if parsed := ffprobed(t, "film.webm", body); parsed.Streams[1].Disposition.Original != 1 {
			t.Fatalf("ffprobe reports the WebM's sound track as %+v; the fixture is not the case it stands for", parsed.Streams[1].Disposition)
		}
		container, marks := readTracks(t, ".webm", body)
		if want := []string{"audio silent"}; container != "webm" || !slices.Equal(marks, want) {
			t.Errorf("the film is a %s and its tracks are %q, want a webm with %q", container, marks, want)
		}
	})
}
