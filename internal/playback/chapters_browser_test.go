//go:build browser

package playback_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"jellyscale/internal/testenv/browsertest"
)

// In the browser's own video element, a seek to a chapter's
// start, as the title's details give it, lands where that chapter begins: the
// picture just before is the chapter before, and just after is the chapter. For
// films whose own clock starts at zero and at 2 s, MP4 and WebM. Chromium counts
// the file's own clock and Firefox counts from zero (docs/players.md). Firefox is
// refused the MP4 whose clock starts late, which Chromium plays.
func TestSeekingToAChaptersStartLandsWhereTheChapterBegins(t *testing.T) {
	films := map[string][]byte{
		"Even Tide (2004).webm": chaptered(t, ".webm", 0),
		"Late Tide (2004).webm": chaptered(t, ".webm", 2),
		// With the movie's timescale at 1000 Firefox is least out of step, and is
		// still refused.
		"Slow Tide (2004).mp4": chaptered(t, ".mp4", 2, "-movie_timescale", "1000"),
	}
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := playStack(t, false, films)
		origin := stack.Front.HTTP
		person := stack.Viewer("viewer-chapters")
		refused := []string{}
		if pass.Browser == "firefox" {
			refused = []string{"Slow Tide"}
		}
		pass.Run(t, "seek_to_chapters", stack,
			map[string]any{"provider": stack.Provider.Issuer, "origin": origin,
				"countsFromZero": pass.Browser == "firefox", "refused": refused},
			map[string]browsertest.Step{
				"login-code": func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
				"seen": func(t *testing.T, args json.RawMessage) any {
					t.Logf("%s, %s: %s", pass.Browser, pass.Form, args)
					return nil
				},
			})
	})
}

// chaptered is a film of AV1 and Opus, 3 s of red then 3 s of blue, whose own
// clock starts at startS seconds, with a chapter "Two" where the blue begins.
func chaptered(t *testing.T, extension string, startS int, args ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	chapters := filepath.Join(dir, "chapters.txt")
	start := startS * 1000
	text := fmt.Sprintf(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=One\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=Two\n",
		start, start+3000, start+3000, start+6000)
	if err := os.WriteFile(chapters, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "film"+extension)
	full := []string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=3",
		"-f", "lavfi", "-i", "color=c=blue:size=320x180:rate=24:duration=3",
		"-f", "lavfi", "-i", "sine=duration=6", "-f", "ffmetadata", "-i", chapters,
		"-filter_complex", "[0][1]concat=n=2[v]", "-map", "[v]", "-map", "2:a", "-map_chapters", "3",
		"-c:v", "libsvtav1", "-c:a", "libopus", "-output_ts_offset", fmt.Sprint(startS)}
	if output, err := exec.Command("ffmpeg", append(append(full, args...), out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, output)
	}
	content, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return content
}
