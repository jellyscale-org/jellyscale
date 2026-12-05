//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A film whose own clock starts at 2 s shows how long it is, and the end a
// player is given, fileStartMs and lengthMs, is where its last packet ends.
// Matroska writers differ: ffmpeg's header holds where the film ends, mkvmerge's
// how long it is. testdata's file was written by mkvmerge 99.0, from 6 s of
// ffmpeg's colour and tone: `--no-global-tags --sync 0:2000 --sync 1:2000`.
func TestAFilmWhoseClockStartsLateShowsItsTrueLengthAndEnd(t *testing.T) {
	merged, err := os.ReadFile("testdata/mkvmerge-starts-at-2s.mkv")
	if err != nil {
		t.Fatal(err)
	}
	offset := func(extension string) []byte {
		return made(t, extension, "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-output_ts_offset", "2")
	}
	films := map[string][]byte{
		"Ffmpeg Tide (2004).mkv":   offset(".mkv"),
		"Mkvmerge Tide (2004).mkv": merged,
		"Boxed Tide (2004).mp4":    offset(".mp4"),
	}
	deploy := started(t, films)

	for file, content := range films {
		name, _, _ := strings.Cut(file, " (")
		titleID := deploy.filmID(name)
		start, end := startOf(t, content), endOf(t, content)
		// The sound's priming and last frame move either by less than this; the
		// start of the clock, 2 s, by far more.
		near := func(what string, got, want int64) {
			if got < want-200 || got > want+200 {
				t.Errorf("%s, %s: %d ms, want about %d", name, what, got, want)
			}
		}
		near("lengthMs in the title's details", deploy.onlyVersion(titleID).LengthMs, end-start)
		var playing struct{ LengthMs, FileStartMs, StartMs int64 }
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "startMs": 60_000, "device": phone()}),
			http.StatusCreated, &playing)
		near("lengthMs from Play", playing.LengthMs, end-start)
		near("the end a player is given", playing.FileStartMs+playing.LengthMs, end)
		near("a start asked past the end", playing.StartMs, end)
	}
}

// endOf is where the file's last packet ends on its own clock.
func endOf(t *testing.T, content []byte) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	end := 0.0
	for _, line := range strings.Fields(string(out)) {
		fields := strings.Split(line, ",")
		if len(fields) < 2 {
			continue
		}
		shown, shownErr := strconv.ParseFloat(fields[0], 64)
		length, lengthErr := strconv.ParseFloat(fields[1], 64)
		if shownErr == nil && lengthErr == nil {
			end = max(end, shown+length)
		}
	}
	if end == 0 {
		t.Fatal("ffprobe listed no packet with a time")
	}
	return int64(end * 1000)
}
