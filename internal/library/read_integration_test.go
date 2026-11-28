//go:build integration

package library

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// Reading a film reads the keyframe index of an H.264, HEVC or AV1 file in
// Matroska or MP4, and where its video ends. A file with none to read gets an
// empty index, and the log says why, so that it isn't looked for again; a file
// in another codec is never looked at.
func TestReadingAFilmReadsTheKeyframeIndexACopyIsCutOn(t *testing.T) {
	testenv.FFmpeg(t)
	dir := t.TempDir()
	read := func(name string, encoder ...string) (Probe, string) {
		t.Helper()
		file := filepath.Join(dir, name)
		args := append([]string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=2"}, encoder...)
		if out, err := exec.Command("ffmpeg", append(args, file)...).CombinedOutput(); err != nil {
			t.Fatalf("this test needs ffmpeg with the encoders it names: %v: %s", err, out)
		}
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		var logged bytes.Buffer
		probe, err := ReadFilm(context.Background(), store.NewPosix(dir), store.Object{Key: name, Size: info.Size()}, slog.New(slog.NewTextHandler(&logged, nil)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return probe, logged.String()
	}

	// HEVC and AV1 are made with the encoders' defaults, which cut open GOPs.
	for name, encoder := range map[string][]string{
		"h264.mkv": {"-c:v", "libx264", "-preset", "ultrafast"},
		"hevc.mkv": {"-c:v", "libx265", "-preset", "ultrafast"},
		"hevc.mp4": {"-c:v", "libx265", "-preset", "ultrafast"},
		"av1.mkv":  {"-c:v", "libsvtav1", "-preset", "10"},
		"av1.mp4":  {"-c:v", "libsvtav1", "-preset", "10"},
	} {
		probe, _ := read(name, encoder...)
		// The 2 s clip's last frame ends at 2 s.
		if len(probe.Keyframes) == 0 || probe.VideoEnd < 19_000_000 || probe.VideoEnd > 21_000_000 {
			t.Errorf("%s: keyframes %v, the video ends at %d; want an index and an end of about 20000000", name, probe.Keyframes, probe.VideoEnd)
		}
	}

	probe, logged := read("no-cues.mkv", "-c:v", "libx264", "-preset", "ultrafast", "-live", "1")
	if probe.Keyframes == nil || len(probe.Keyframes) != 0 {
		t.Errorf("a file with no Cues: keyframes %v, want an empty index", probe.Keyframes)
	}
	// An operator can see why the film is re-encoded.
	if !strings.Contains(logged, "level=INFO") || !strings.Contains(logged, "no-cues.mkv") || !strings.Contains(logged, "SeekHead names no Cues") {
		t.Errorf("reading did not say why the film has no index:\n%s", logged)
	}

	if probe, _ := read("mpeg4.mkv", "-c:v", "mpeg4"); probe.Keyframes != nil {
		t.Errorf("an MPEG-4 file has keyframes %v, want none looked for", probe.Keyframes)
	}
}
