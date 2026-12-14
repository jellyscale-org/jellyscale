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
	"jellyscale/internal/testenv/servertest"
)

// In hls.js, a converted film whose keyframe index proves wrong mid-film plays on
// past the change to an encode of the same codec, and then seeks ahead and back
// across the change, with no error the player can't get past. What the player
// saw is logged.
func TestHlsJsPlaysOnPastAFallbackAndSeeksAcrossIt(t *testing.T) {
	film := fallbackBrowserFilm(t)
	player, err := os.ReadFile("../../test/browser/node_modules/hls.js/dist/hls.min.js")
	if err != nil {
		t.Fatalf("hls.js, which test/browser.sh installs: %v", err)
	}
	page := fmt.Sprintf(`<!doctype html>
<meta charset="utf-8">
<title>Play</title>
<p id="status">loading</p>
<button id="sign-in" type="button">Sign in</button>
<video id="film" muted playsinline width="320" height="180"></video>
<script>%s</script>
<script>%s</script>
<script>%s</script>`, player, playPageScript, fallbackPageScript)
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := playStack(t, false, map[string][]byte{"Wrong Tide (2004).mkv": film})
		// A capacity failure would otherwise reach here as a player timeout: say plainly that no fallback job was admitted.
		t.Cleanup(func() {
			if n := servertest.CountRows(t, stack.DB.Name, `SELECT count(*) FROM transcode_jobs WHERE spec->>'Recode' = 'av1'`); n == 0 {
				t.Error("the AV1 fallback job was never admitted: check the worker's cores (an unpinned CPU probe can fall below its price)")
			}
		})
		stack.Front.Page("/", page)
		// The seventh keyframe, at 12 s, is said to be at 13 s, which the file doesn't have.
		servertest.RunSQL(t, stack.DB.Name, `UPDATE readings SET keyframes[7] = keyframes[7] + 10000000 WHERE cardinality(keyframes) = 12`)
		person := stack.Viewer("viewer-fallback")
		pass.Run(t, "play_through_fallback", stack, map[string]any{"provider": stack.Provider.Issuer, "origin": stack.Front.HTTP},
			map[string]browsertest.Step{
				"login-code": func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
				"seen": func(t *testing.T, args json.RawMessage) any {
					t.Logf("%s, %s: %s", pass.Browser, pass.Form, args)
					return nil
				},
			})
		if n := servertest.CountRows(t, stack.DB.Name, `SELECT count(*) FROM readings WHERE cardinality(keyframes) = 0 AND cardinality(dropped_keyframes) = 12`); n != 1 {
			t.Error("the index was not found wrong: the stream never changed to the encode")
		}
	})
}

// fallbackBrowserFilm is 24 s of AV1 and Opus in Matroska, a keyframe every 2 s, which both browsers decode with
// nothing from the system and neither plays as a file.
func fallbackBrowserFilm(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "film.mkv")
	output, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=24",
		"-c:v", "libsvtav1", "-preset", "10", "-g", "48", "-c:a", "libopus", "-ac", "2", out).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, output)
	}
	content, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// fallbackPageScript plays the first film over HLS in hls.js: through the change at 8 s to 14 s, then a seek ahead
// to 20 s, and one back to 6 s, before the change, played on to 10 s, after it.
const fallbackPageScript = `
window.playFallback = async function playFallback() {
  const films = await (await api("/api/v1/films?sort=name", "GET")).json();
  const device = statement();
  device.delivery = ["file", "hls"];
  const answer = await api("/api/v1/playbacks", "POST", { titleId: films.films[0].id, device });
  const playback = await answer.json();
  if (answer.status !== 201) {
    throw new Error("Play answered " + answer.status + " " + JSON.stringify(playback));
  }
  const errors = [];
  const hls = new Hls();
  hls.on(Hls.Events.ERROR, (event, data) => errors.push({ type: data.type, details: data.details, fatal: data.fatal, at: film.currentTime }));
  hls.loadSource(playback.link);
  hls.attachMedia(film);
  const reach = (seconds) => new Promise((resolve, reject) => {
    const check = () => {
      if (film.error || errors.some((each) => each.fatal)) {
        clearInterval(timer);
        reject(new Error("the player failed at " + film.currentTime + " s: " + JSON.stringify(errors) + " " + (film.error && film.error.message)));
      } else if (film.currentTime >= seconds) {
        clearInterval(timer);
        resolve();
      }
    };
    const timer = setInterval(check, 100);
  });
  const seek = async (seconds) => {
    const seeked = once("seeked");
    film.currentTime = seconds;
    await seeked;
  };
  await film.play();
  const steps = [];
  const note = (what) => {
    const quality = film.getVideoPlaybackQuality();
    steps.push({ what, at: film.currentTime, frames: quality.totalVideoFrames, dropped: quality.droppedVideoFrames });
  };
  await reach(14);
  note("played through the change");
  await seek(20);
  await reach(21);
  note("seeked ahead to 20 s");
  await seek(6);
  await reach(10);
  note("seeked back to 6 s and played through the change again");
  const codecs = hls.levels.map((level) => level.videoCodec + "," + level.audioCodec);
  hls.destroy();
  await api("/api/v1/playbacks/" + playback.id, "DELETE");
  return { player: "hls.js " + Hls.version, how: playback.how.as, delivery: playback.delivery, codecs, steps, errors };
};
`
