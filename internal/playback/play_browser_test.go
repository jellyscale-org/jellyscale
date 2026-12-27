//go:build browser

package playback_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/browsertest"
	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// In the browser's own video element, signed in on the web, a film the browser
// plays is sent as it is and shows a picture, seeks, and its link is refused once
// the playback ends; at the plain address and behind the proxy that ends HTTPS
// and rewrites the host. The time from Play to the first picture is logged for
// each, never judged.
func TestABrowserPlaysAFilmAsItIsInItsOwnVideoElement(t *testing.T) {
	film := browserFilm(t)
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		for _, secure := range []bool{false, true} {
			stack := playStack(t, secure, map[string][]byte{"Bright Tide (2004).mp4": film})
			origin := stack.Front.HTTP
			if secure {
				origin = stack.Front.HTTPS
			}
			person := stack.Viewer("viewer-play")
			pass.Run(t, "play_as_it_is", stack, map[string]any{"provider": stack.Provider.Issuer, "origin": origin},
				map[string]browsertest.Step{
					"login-code": func(*testing.T, json.RawMessage) any { return stack.Provider.LoginCode(person) },
					"first-picture": func(t *testing.T, args json.RawMessage) any {
						t.Logf("%s, %s, %s: Play to the first picture took %s ms", pass.Browser, pass.Form, origin, args)
						return nil
					},
				})
		}
	})
}

// browserFilm is a 6 s MP4 of AV1 and Opus, which both browsers decode with
// nothing from the system.
func browserFilm(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "film.mp4")
	output, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=6", "-f", "lavfi", "-i", "sine=duration=6",
		"-c:v", "libsvtav1", "-c:a", "libopus", "-movflags", "+faststart", out).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, output)
	}
	content, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// playStack is one installation with the films, its api, worker and stream roles,
// and the test page at the front, signing in at the front's plain address or,
// when secure, its HTTPS one.
func playStack(t *testing.T, secure bool, content map[string][]byte) *browsertest.Stack {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	front := browsertest.NewFront(t)
	front.Page("/", playPageHTML)
	stack := &browsertest.Stack{DB: db, Provider: provider, Front: front, Viewers: provider.CreateGroup("viewers")}
	address := front.HTTP
	if secure {
		address = front.HTTPS
	}
	clientID, secret := provider.CreateClient(address+"/api/v1/sign-in/return", stack.Viewers)
	films := t.TempDir()
	for name, film := range content {
		if err := os.WriteFile(filepath.Join(films, name), film, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	lines = servertest.WithSetting(t, lines, "publicAddress", address)
	lines = servertest.WithSetting(t, lines, "identity.issuer", provider.Issuer)
	lines = servertest.WithSetting(t, lines, "identity.clientId", clientID)
	lines = append(lines, "location.films.kind = disk", "location.films.path = "+films,
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made",
		// Worker budgets of their own, so that what a check admits is the same on any host, with a memory limit or none.
		// Cores are pinned for the same reason: an unpinned worker sizes itself from a CPU probe that on a loaded host
		// can fall below the 1.2-core AV1 fallback job, leaving it never admitted.
		"worker.memory = 65536", "worker.scratch = 1048576", "worker.cores = 2")
	config := servertest.ConfigFile(t, lines)
	stack.Config = config
	stack.Env = servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)

	api, apiAddress := servertest.Serve(t, stack.Env, config)
	worker := servertest.Start(t, stack.Env, "worker", "--config", config)
	worker.Await(t, "the worker's ready line", servertest.Text("Ready: jellyscale worker."))
	stream := servertest.Start(t, stack.Env, "stream", "--config", config)
	streamAddress := "http://" + stream.Await(t, "the stream listening line", servertest.ListenedLine)[1]
	stream.Await(t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("api:\n%s\nworker:\n%s\nstream:\n%s", api.Out(), worker.Out(), stream.Out())
		}
	})
	servertest.WaitUntil(t, "the films read", func() bool {
		return servertest.CountRows(t, db.Name, "SELECT count(*) FROM readings WHERE state = 'read'") == len(content)
	})

	router := httptest.NewServer(routeByPrefix(t, apiAddress, streamAddress))
	t.Cleanup(router.Close)
	front.Forward(t, router.URL)
	return stack
}

// routeByPrefix sends /api/stream/ to stream and the rest to api, as the
// operator's ingress does.
func routeByPrefix(t *testing.T, apiAddress, streamAddress string) http.Handler {
	t.Helper()
	api, stream := reverseTo(t, apiAddress), reverseTo(t, streamAddress)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/stream/") {
			stream.ServeHTTP(writer, request)
			return
		}
		api.ServeHTTP(writer, request)
	})
}

func reverseTo(t *testing.T, address string) *httputil.ReverseProxy {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	reverse := httputil.NewSingleHostReverseProxy(target)
	director := reverse.Director
	reverse.Director = func(request *http.Request) {
		director(request)
		request.Host = target.Host
	}
	return reverse
}

// playPageHTML is what Octave Web does to sign in and play a film as it is, and
// no more.
var playPageHTML = fmt.Sprintf(`<!doctype html>
<meta charset="utf-8">
<title>Play</title>
<p id="status">loading</p>
<button id="sign-in" type="button">Sign in</button>
<video id="film" muted playsinline width="320" height="180"></video>
<script>
%s
</script>`, playPageScript)

const playPageScript = `
const status = document.getElementById("status");
const film = document.getElementById("film");

function base64url(bytes) {
  return btoa(String.fromCharCode(...bytes)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

async function signIn() {
  const key = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const state = base64url(crypto.getRandomValues(new Uint8Array(32)));
  const challenge = base64url(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key))));
  sessionStorage.setItem("pendingKey", key);
  sessionStorage.setItem("pendingState", state);
  location.assign("/api/v1/sign-in/web?challenge=" + challenge + "&state=" + state + "&return=%2F");
}

async function finishSignIn() {
  const returned = new URLSearchParams(location.hash.slice(1));
  history.replaceState(null, "", "/");
  if (returned.get("state") !== sessionStorage.getItem("pendingState")) {
    status.textContent = "foreign-return";
    return;
  }
  const key = sessionStorage.getItem("pendingKey");
  const response = await fetch("/api/v1/sign-in/web", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code: returned.get("code"), pageKey: key, name: "Play Check" }),
  });
  if (response.status !== 201) {
    status.textContent = "sign-in-refused-" + response.status;
    return;
  }
  sessionStorage.setItem("pageKey", key);
  status.textContent = "signed-in";
}

// statement says what this browser's own video element plays, from what it says it plays.
function statement() {
  const containers = [["mp4", "video/mp4"], ["webm", "video/webm"], ["mov", "video/quicktime"]]
    .filter(([, type]) => film.canPlayType(type) !== "").map(([name]) => name);
  const plays = (codecs) => film.canPlayType('video/mp4; codecs="' + codecs + '"') === "probably";
  const picture = (codec, profiles, maxLevel) => ({ codec, profiles, maxLevel, maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60,
    interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] });
  return {
    delivery: ["file"],
    file: { containers, choosesAudio: false, subtitlesByContainer: {} },
    video: [plays("av01.0.05M.08") && picture("av1", ["main"], 31), plays("avc1.640028") && picture("h264", ["constrained-baseline", "baseline", "main", "high"], 52)].filter(Boolean),
    audio: [plays("opus") && { codec: "opus", maxChannels: 2 }, plays("mp4a.40.2") && { codec: "aac", maxChannels: 2 }].filter(Boolean),
  };
}

function api(path, method, body) {
  return fetch(path, {
    method,
    headers: { "Content-Type": "application/json", "Jellyscale-Page-Key": sessionStorage.getItem("pageKey") },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

function once(name) {
  return new Promise((resolve, reject) => {
    film.addEventListener(name, resolve, { once: true });
    film.addEventListener("error", () => reject(new Error("the video element failed: " + (film.error && film.error.message))), { once: true });
  });
}

function firstPicture() {
  if (film.requestVideoFrameCallback) {
    return new Promise((resolve) => film.requestVideoFrameCallback(() => resolve()));
  }
  return once("loadeddata");
}

// nextPicture asks for the picture the video element presents next; ask before the seek
// that brings it. picture rejects if the element fails first, and cancel withdraws the ask.
function nextPicture() {
  let ask;
  const picture = new Promise((resolve, reject) => {
    ask = film.requestVideoFrameCallback(() => resolve());
    film.addEventListener("error", () => reject(new Error("the video element failed: " + (film.error && film.error.message))), { once: true });
  });
  return { picture, cancel: () => film.cancelVideoFrameCallback(ask) };
}

// play plays the first film as it is, seeks, ends the playback and returns what it saw.
window.play = async function play() {
  const films = await (await api("/api/v1/films?sort=name", "GET")).json();
  const pressed = performance.now();
  const answer = await api("/api/v1/playbacks", "POST", { titleId: films.films[0].id, device: statement() });
  const playback = await answer.json();
  if (answer.status !== 201) {
    throw new Error("Play answered " + answer.status + " " + JSON.stringify(playback));
  }
  film.src = playback.link;
  const shown = firstPicture();
  await film.play();
  await shown;
  const tookMs = Math.round(performance.now() - pressed);
  film.pause();
  const seeked = once("seeked");
  film.currentTime = 4;
  await seeked;
  const afterSeek = film.currentTime;
  const ended = await api("/api/v1/playbacks/" + playback.id, "DELETE");
  let refused = 0;
  for (let tries = 0; tries < 300 && refused !== 410; tries++) {
    refused = (await fetch(playback.link, { headers: { Range: "bytes=0-0" } })).status;
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  return { how: playback.how.as, delivery: playback.delivery, tookMs, afterSeek, ended: ended.status, refused };
};

// playKinds asks to play each film and plays it to its first picture, and
// returns how each was sent, and whether it played or why not.
window.playKinds = async function playKinds() {
  const films = (await (await api("/api/v1/films?sort=name", "GET")).json()).films;
  const seen = [];
  for (const each of films) {
    const answer = await api("/api/v1/playbacks", "POST", { titleId: each.id, device: statement() });
    const playback = await answer.json();
    if (answer.status !== 201) {
      seen.push({ name: each.name, statement: statement(), refused: playback.reason });
      continue;
    }
    const tried = { name: each.name, link: playback.link, mimeType: playback.mimeType, played: false };
    try {
      film.src = playback.link;
      const shown = firstPicture();
      await film.play();
      await shown;
      film.pause();
      tried.played = true;
    } catch (error) {
      tried.error = String(error);
    }
    await api("/api/v1/playbacks/" + playback.id, "DELETE");
    seen.push(tried);
  }
  return seen;
};

// seekChapter plays each film and seeks the player just before and just after
// where its chapter "Two" begins, and returns the colour seen at each, or why the
// film was refused. A player that counts from zero takes the version's own start
// off the chapter's.
window.seekChapters = async function seekChapters(countsFromZero) {
  const canvas = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
  // A seek's picture can come after "seeked", so ask for it before seeking. A seek
  // that goes nowhere can show none, so only a seek that moves the playhead waits.
  const colourAt = async (seconds) => {
    const from = film.currentTime;
    const seeked = once("seeked");
    const next = nextPicture();
    film.currentTime = seconds;
    await seeked;
    if (Math.abs(film.currentTime - from) > 0.1) {
      await next.picture;
    } else {
      next.cancel();
    }
    canvas.drawImage(film, 0, 0, 4, 4);
    const [red, , blue] = canvas.getImageData(1, 1, 1, 1).data;
    return red > 150 ? "red" : blue > 150 ? "blue" : "neither";
  };
  const films = (await (await api("/api/v1/films?sort=name", "GET")).json()).films;
  const device = statement();
  device.file.containers = ["mp4", "mkv"];
  const seen = [];
  for (const each of films) {
    const details = await (await api("/api/v1/titles/" + each.id, "GET")).json();
    const chapter = details.versions[0].chapters.find((one) => one.name === "Two");
    const answer = await api("/api/v1/playbacks", "POST", { titleId: each.id, device });
    const playback = await answer.json();
    if (answer.status === 422) {
      seen.push({ name: each.name, refused: playback.reason });
      continue;
    }
    if (answer.status !== 201) {
      throw new Error("Play answered " + answer.status + " " + JSON.stringify(playback));
    }
    film.preload = "auto";
    film.src = playback.link;
    // The opening picture can come after "loadeddata"; take it here so no seek mistakes it for its own.
    await Promise.all([once("loadeddata"), firstPicture()]);
    const openedAt = film.currentTime;
    const target = (chapter.startMs - (countsFromZero ? playback.fileStartMs : 0)) / 1000;
    seen.push({ name: each.name, fileStartMs: playback.fileStartMs, chapterMs: chapter.startMs, openedAt,
      before: await colourAt(target - 0.25), after: await colourAt(target + 0.25) });
    await api("/api/v1/playbacks/" + playback.id, "DELETE");
  }
  return seen;
};

document.getElementById("sign-in").addEventListener("click", signIn);
if (location.hash.length > 1) {
  finishSignIn();
} else {
  status.textContent = "signed-out";
}
`
