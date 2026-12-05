//go:build browser

package playback_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"jellyscale/internal/testenv/browsertest"
)

// In the browser's own video element, a WebM film, named as Matroska, plays
// through its link, sent as WebM. A QuickTime film of H.264 and AAC is offered
// as MP4's kin to a browser that lists MP4; whether the element plays it is
// logged, not judged (docs/players.md).
func TestABrowserPlaysAWebMAndIsOfferedAQuickTimeFilmAsWhatTheyAre(t *testing.T) {
	films := map[string][]byte{
		"Web Tide (2004).mkv":   kindFilm(t, ".webm", "-c:v", "libsvtav1", "-c:a", "libopus"),
		"Quick Tide (2004).mp4": kindFilm(t, ".mov", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac"),
	}
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := playStack(t, false, films)
		person := stack.Viewer("viewer-kinds")
		pass.Run(t, "play_kinds", stack, map[string]any{"provider": stack.Provider.Issuer, "origin": stack.Front.HTTP},
			map[string]browsertest.Step{
				"login-code": func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
				"seen": func(t *testing.T, args json.RawMessage) any {
					t.Logf("%s, %s: %s", pass.Browser, pass.Form, args)
					return nil
				},
			})
	})
}

// kindFilm is a 6 s film of the codecs args name, in the container its extension
// names.
func kindFilm(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "film"+extension)
	full := append([]string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=6", "-f", "lavfi", "-i", "sine=duration=6"}, args...)
	if output, err := exec.Command("ffmpeg", append(full, out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, output)
	}
	content, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return content
}
