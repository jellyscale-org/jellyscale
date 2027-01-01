//go:build browser

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"jellyscale/internal/testenv/browsertest"
)

// A move may answer separate picture and sound with one combined stream. The pilot's player was playing, and keeps
// playing past what it had buffered.
func TestThePilotsPlayerKeepsPlayingWhenAMoveCombinesPictureAndSound(t *testing.T) {
	media := separateAndCombinedFixture(t)
	hls, err := os.ReadFile("../../test/browser/node_modules/hls.js/dist/hls.min.js")
	if err != nil {
		t.Fatalf("hls.js, which test/browser.sh installs: %v", err)
	}
	stack := browsertest.StartStack(t)
	stack.Front.Page("/", `<!doctype html><meta charset="utf-8"><body><video muted playsinline></video>
<script>`+string(hls)+`</script><script>`+recoverPageScript+`</script><script>
const film = document.querySelector("video");
window.seen = { moves: 0, errors: [] };
playHls(film, "/main.m3u8", (data) => { if (data.fatal) seen.errors.push(data.details); }, () => { seen.moves++; });
film.play().catch((error) => seen.errors.push(String(error)));
</script>`)
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		server, move := movingPlayback(t, media)
		stack.Front.Forward(t, server.URL)
		pass.Run(t, "pilot_move", stack, map[string]any{"origin": stack.Front.HTTP}, map[string]browsertest.Step{
			"move": func(*testing.T, json.RawMessage) any { move(); return nil },
		})
	})
}

// movingPlayback serves a playback on separate picture and sound that holds everything past its third segment until
// move. From then on the old streams answer 409 stream-moved and main.m3u8 lists one combined stream.
func movingPlayback(t *testing.T, media string) (*httptest.Server, func()) {
	t.Helper()
	moved := make(chan struct{})
	move := sync.OnceFunc(func() { close(moved) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "main.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			select {
			case <-moved:
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=500000,CODECS=\"avc1.42c00c,mp4a.40.2\"\np/index.m3u8\n")
			default:
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Sound\",DEFAULT=YES,URI=\"a/index.m3u8\"\n"+
					"#EXT-X-STREAM-INF:BANDWIDTH=500000,CODECS=\"avc1.42c00c,mp4a.40.2\",AUDIO=\"a\"\nv/index.m3u8\n")
			}
			return
		}
		stream, name, _ := strings.Cut(path, "/")
		if stream == "v" || stream == "a" {
			if segment, err := strconv.Atoi(strings.TrimSuffix(name, ".m4s")); err == nil && segment >= 3 {
				select {
				case <-moved:
				case <-r.Context().Done():
					return
				}
			}
			select {
			case <-moved:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"reason":"stream-moved"}`)
				return
			default:
			}
		}
		http.ServeFile(w, r, filepath.Join(media, filepath.Clean("/"+path)))
	}))
	// Free the held segments before Close waits for them.
	t.Cleanup(func() { move(); server.Close() })
	return server, move
}

// separateAndCombinedFixture is 12 s of film in 2 s fMP4 segments three ways: picture (v), sound (a) and both (p).
func separateAndCombinedFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc=size=320x180:rate=24:duration=12", "-f", "lavfi", "-i", "sine=duration=12"}
	for stream, maps := range map[string][]string{"v": {"0:v"}, "a": {"1:a"}, "p": {"0:v", "1:a"}} {
		if err := os.Mkdir(filepath.Join(dir, stream), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, each := range maps {
			args = append(args, "-map", each)
		}
		args = append(args, "-c:v", "libx264", "-profile:v", "baseline", "-pix_fmt", "yuv420p", "-g", "48", "-sc_threshold", "0",
			"-c:a", "aac", "-ac", "2", "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod", "-hls_segment_type", "fmp4",
			"-hls_segment_filename", filepath.Join(dir, stream, "%d.m4s"), filepath.Join(dir, stream, "index.m3u8"))
	}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatal(fmt.Errorf("ffmpeg: %w: %s", err, out))
	}
	return dir
}
