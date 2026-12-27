// The reference player: a Playwright page in a real browser, wrapping the
// stand-in player the browser tier drives — the browser's own video element
// measured to its first presented frame, with hls.js where the server sends
// HLS — behind a local front that serves the page and forwards /api to the
// target, as a proxy would. It plays with a device credential handed to the
// page for that one play; the credential is never written to a result, a log
// or a reason. Where Octave Web later marks its own Play press and first
// frame, the page leaves the same two marks and reads nothing from them.
package probeclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// playJob is one measured start: the title, the device credential to play
// with, and how long the start may take before it counts as failed.
type PlayJob struct {
	ID        string `json:"id"`
	TitleID   string `json:"titleId"`
	Token     string `json:"token"`
	TimeoutMs int64  `json:"timeoutMs"`
	// Delivery, when set, is the only delivery the player offers the
	// server (["hls"] asks to be sent HLS); empty offers file and hls.
	Delivery []string `json:"delivery,omitempty"`
}

// playOutcome is one start's answer. A failure's reason is a code, never a
// link, a credential or a title, so outcomes are safe to publish. PositionMs
// is where the media element actually presented its first frame, on the
// version's clock — measured from the element after seeking the way the
// contract tells a client to seek, never restated from the Play answer.
type PlayOutcome struct {
	ID         string `json:"id"`
	OK         bool   `json:"ok"`
	Ms         int64  `json:"ms"`
	StartMs    int64  `json:"startMs"`
	PositionMs int64  `json:"positionMs"`
	Delivery   string `json:"delivery"`
	How        string `json:"how"`
	Reason     string `json:"reason"`
}

// player runs measured starts in a browser against one target.
type Player struct {
	Target     string
	BrowserDir string // test/browser in a checkout: its node_modules hold playwright-core and hls.js.
	HLSPath    string
	Timeout    time.Duration
	// Version is the contract version the target publishes, substituted
	// into the page's API paths; "v1" when unset.
	Version string
}

func (ref *Player) version() string {
	if ref.Version == "" {
		return "v1"
	}
	return ref.Version
}

// LinkSecret is a media link's secret in a path, as no log or error may
// carry it.
var LinkSecret = regexp.MustCompile(`/api/stream/v1/playbacks/[A-Za-z0-9_-]{43}/`)

// checkBrowserTools says early, before any sign-in waits on a person, whether
// the browser tier's tools are here to drive the reference player.
func (ref *Player) CheckBrowserTools(ctx context.Context) error {
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("this needs node on PATH (the browser tier's driver runs in it): %w", err)
	}
	if _, err := os.Stat(filepath.Join(ref.BrowserDir, "node_modules", "playwright-core")); err != nil {
		return fmt.Errorf("the browser tools are not installed in %s: run `npm ci` there, then `npx playwright-core install chromium-headless-shell` (see docs/operating/pilot.md)", ref.BrowserDir)
	}
	if _, err := os.Stat(ref.HLSPath); err != nil {
		return fmt.Errorf("hls.js is not at %s: run `npm ci` in %s (see docs/operating/pilot.md)", ref.HLSPath, ref.BrowserDir)
	}
	return nil
}

// playPage is the stand-in player with the pilot's one measured play added.
// The script is the browser tier's, trimmed to what a measurement needs, and
// it speaks only in reason codes.
const playPageScript = `
const film = document.getElementById("film");

function statement(job) {
  const containers = [["mp4", "video/mp4"], ["webm", "video/webm"], ["mov", "video/quicktime"]]
    .filter(([, type]) => film.canPlayType(type) !== "").map(([name]) => name);
  const plays = (codecs) => film.canPlayType('video/mp4; codecs="' + codecs + '"') === "probably";
  const picture = (codec, profiles, maxLevel) => ({ codec, profiles, maxLevel, maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60,
    interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] });
  return {
    delivery: (job && job.delivery) || ["file", "hls"],
    file: { containers, choosesAudio: false, subtitlesByContainer: {} },
    subtitles: { externalText: ["webvtt"] },
    video: [plays("avc1.640028") && picture("h264", ["constrained-baseline", "baseline", "main", "high"], 52)].filter(Boolean),
    audio: [plays("mp4a.40.2") && { codec: "aac", maxChannels: 2 }].filter(Boolean),
  };
}

function firstPicture() {
  if (film.requestVideoFrameCallback) {
    return new Promise((resolve) => film.requestVideoFrameCallback(() => resolve()));
  }
  return new Promise((resolve) => film.addEventListener("loadeddata", resolve, { once: true }));
}

function mark(name) {
  if (window.performance && performance.mark) {
    try { performance.mark(name); } catch (error) { /* a future client's marks are a hook, never a need */ }
  }
}

// pilotPlay plays one title with the job's credential and returns the time
// from the Play request to the first presented frame, or why not. It leaves
// a playback's own marks — octave:play-pressed before Play is asked and
// octave:first-frame at the first picture — for the day a real client makes
// them (Octave Web's timing marks); it reads nothing back from them.
window.pilotPlay = async function pilotPlay(job) {
  const api = (path, method, body) => fetch(path, {
    method,
    headers: { "Content-Type": "application/json", "Authorization": "Bearer " + job.token },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let hls = null;
  let started = null;
  try {
    mark("octave:play-pressed");
    const pressed = performance.now();
    const answer = await api("/api/v1/playbacks", "POST", { titleId: job.titleId, device: statement(job) });
    const playback = await answer.json();
    if (answer.status !== 201) {
      return { ok: false, reason: "play-refused-" + (playback.reason || ("status-" + answer.status)) };
    }
    started = playback;
    const isHls = playback.delivery === "hls" || (playback.mimeType || "").includes("mpegurl");
    if (isHls) {
      if (!window.Hls) return { ok: false, reason: "hls-unavailable" };
      hls = new Hls();
      hls.loadSource(playback.link);
      hls.attachMedia(film);
    } else {
      film.src = playback.link;
    }
    // Seek the way the contract tells a client to: a file is sought to
    // startMs on the file's clock (the version clock starts at fileStartMs);
    // an HLS stream's player position 0 is streamStartMs on the version
    // clock, so its seek is at startMs - streamStartMs. A client that
    // ignored the saved place would present at its clock's beginning here,
    // and the measurement below would say so.
    await new Promise((resolve) => film.addEventListener("loadedmetadata", resolve, { once: true }));
    const seekSeconds = isHls
      ? Math.max(0, ((playback.startMs || 0) - (playback.streamStartMs || 0)) / 1000)
      : Math.max(0, ((playback.startMs || 0) - (playback.fileStartMs || 0)) / 1000);
    if (seekSeconds > 0) {
      const seeked = new Promise((resolve) => film.addEventListener("seeked", resolve, { once: true }));
      film.currentTime = seekSeconds;
      await seeked;
    }
    const shown = firstPicture();
    await film.play();
    await shown;
    mark("octave:first-frame");
    const ms = Math.round(performance.now() - pressed);
    // The presented position, read off the element and put on the version's
    // clock: file delivery counts from fileStartMs; HLS counts from
    // streamStartMs (version clock = player position + streamStartMs).
    const playerMs = Math.round(film.currentTime * 1000);
    const positionMs = isHls ? (playback.streamStartMs || 0) + playerMs : (playback.fileStartMs || 0) + playerMs;
    film.pause();
    if (hls) hls.destroy();
    await api("/api/v1/playbacks/" + playback.id, "DELETE");
    started = null;
    return { ok: true, ms, startMs: playback.startMs || 0, positionMs, delivery: playback.delivery || "", how: (playback.how && playback.how.as) || "" };
  } catch (error) {
    if (hls) hls.destroy();
    if (started) await api("/api/v1/playbacks/" + started.id, "DELETE").catch(() => {});
    return { ok: false, reason: "player-error" };
  }
};
`

// driverScript is the Node side: one browser, one fresh page per job, one
// JSON line per outcome on stdout. A job past its bound answers timeout.
const driverScript = `
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
for (const job of config.jobs) {
  let outcome;
  try {
    const context = await browser.newContext({ ignoreHTTPSErrors: true });
    const page = await context.newPage();
    await page.goto(config.front + "/", { waitUntil: "domcontentloaded" });
    await page.waitForFunction(() => typeof window.pilotPlay === "function", null, { timeout: 15000 });
    outcome = await Promise.race([
      page.evaluate((asked) => window.pilotPlay(asked), job),
      new Promise((resolve) => setTimeout(() => resolve({ ok: false, reason: "timeout" }), job.timeoutMs)),
    ]);
    outcome = { id: job.id, ...outcome };
    await context.close();
  } catch (error) {
    outcome = { id: job.id, ok: false, reason: "player-error" };
  }
  process.stdout.write(JSON.stringify(outcome) + "\n");
}
await browser.close();
`

// pageHTML is what the front serves at /: hls.js, then the stand-in player.
func (ref *Player) PageHTML(extraScripts ...string) (string, error) {
	hls, err := os.ReadFile(ref.HLSPath)
	if err != nil {
		return "", fmt.Errorf("reading hls.js at %s: %w", ref.HLSPath, err)
	}
	var page strings.Builder
	page.WriteString("<!doctype html>\n<meta charset=\"utf-8\">\n<title>Pilot player</title>\n")
	page.WriteString("<p id=\"status\">pilot</p>\n")
	page.WriteString("<video id=\"film\" muted playsinline width=\"320\" height=\"180\"></video>\n")
	fmt.Fprintf(&page, "<script>%s</script>\n<script>%s</script>\n", hls, strings.ReplaceAll(playPageScript, "/api/v1/playbacks", "/api/"+ref.version()+"/playbacks"))
	for _, extra := range extraScripts {
		fmt.Fprintf(&page, "<script>%s</script>\n", extra)
	}
	return page.String(), nil
}

// front is the local address a browser plays at: the page at /, and every
// /api request forwarded to the target with the target's own host, as an
// operator's proxy passes it.
func (ref *Player) Front(page string) (*httptest.Server, error) {
	target, err := url.Parse(ref.Target)
	if err != nil {
		return nil, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	// A proxy failure names the request's address. A media link in that line
	// is permission to fetch the film, so the line is kept useful but its
	// link is removed before it can reach an operator's log.
	proxy.ErrorLog = log.New(proxyLog{}, "", 0)
	director := proxy.Director
	proxy.Director = func(request *http.Request) {
		director(request)
		request.Host = target.Host
	}
	upstream := proxy
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/" {
			writer.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = writer.Write([]byte(page))
			return
		}
		upstream.ServeHTTP(writer, request)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	server := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: handler},
	}
	server.Start()
	return server, nil
}

// proxyLog writes the front's proxy failures to stderr with any playback
// link's secret removed. The rest of the error stays for diagnosis.
type proxyLog struct{}

func (proxyLog) Write(line []byte) (int, error) {
	cleaned := LinkSecret.ReplaceAll(line, []byte("/api/stream/v1/playbacks/[redacted]/"))
	_, err := os.Stderr.Write(cleaned)
	return len(line), err
}

// play runs jobs one after another in one browser and returns each outcome
// in job order. A job the browser never answered for — past the run's bound
// or a driver that stopped — is a failed attempt by timeout, never a time.
func (ref *Player) Play(ctx context.Context, jobs []PlayJob) ([]PlayOutcome, string, error) {
	if len(jobs) == 0 {
		return nil, "", nil
	}
	page, err := ref.PageHTML()
	if err != nil {
		return nil, "", err
	}
	front, err := ref.Front(page)
	if err != nil {
		return nil, "", err
	}
	defer front.Close()

	dir, err := os.MkdirTemp("", "jellyscale-pilot-player-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)

	bound := time.Duration(len(jobs))*(ref.Timeout+30*time.Second) + time.Minute
	runCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	configBody, err := json.Marshal(map[string]any{
		"front": front.URL, "browserDir": ref.BrowserDir, "jobs": jobs,
	})
	if err != nil {
		return nil, "", err
	}
	configPath := filepath.Join(dir, "jobs.json")
	if err := os.WriteFile(configPath, configBody, 0o600); err != nil {
		return nil, "", err
	}
	driverPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driverPath, []byte(driverScript), 0o644); err != nil {
		return nil, "", err
	}

	command := exec.CommandContext(runCtx, "node", driverPath, configPath)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	var stderrTail strings.Builder
	command.Stderr = &TailWriter{Destination: &stderrTail, Keep: 8192}
	if err := command.Start(); err != nil {
		return jobFailures(jobs, "player-error"), stderrTail.String(), nil
	}
	byID := map[string]PlayOutcome{}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var outcome PlayOutcome
		if err := json.Unmarshal(scanner.Bytes(), &outcome); err != nil {
			continue
		}
		byID[outcome.ID] = outcome
	}
	_ = command.Wait()
	outcomes := make([]PlayOutcome, 0, len(jobs))
	for _, job := range jobs {
		if outcome, answered := byID[job.ID]; answered {
			outcomes = append(outcomes, outcome)
		} else {
			outcomes = append(outcomes, PlayOutcome{ID: job.ID, Reason: "timeout"})
		}
	}
	return outcomes, stderrTail.String(), nil
}

// jobFailures is every job failed with one reason, for a browser that never
// started.
func jobFailures(jobs []PlayJob, reason string) []PlayOutcome {
	outcomes := make([]PlayOutcome, 0, len(jobs))
	for _, job := range jobs {
		outcomes = append(outcomes, PlayOutcome{ID: job.ID, Reason: reason})
	}
	return outcomes
}

// tailWriter keeps only the last keep bytes written to it, so a browser's
// complaints can be scanned for leaks without holding its whole output.
type TailWriter struct {
	Destination *strings.Builder
	Keep        int
}

func (writer *TailWriter) Write(body []byte) (int, error) {
	writer.Destination.Write(body)
	if overflow := writer.Destination.Len() - writer.Keep; overflow > 0 {
		trimmed := writer.Destination.String()[overflow:]
		writer.Destination.Reset()
		writer.Destination.WriteString(trimmed)
	}
	return len(body), nil
}
