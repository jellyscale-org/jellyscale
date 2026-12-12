// The sustain trial's player: hls.js players opened one step at a time in
// one page, each its own playback of its own film copy with the same
// statement and so the same per-stream quality, until the first one
// rebuffers — a waiting event after its first frame, or hls.js reporting
// BUFFER_STALLED. The failed step's player is closed and the rest are held
// for the run's duration, reporting their places as a real player does and
// beginning again at the end of a short film. The page runs the stepping;
// the runner reads its progress lines to sample the machines meanwhile.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// sustainConfig is one sizing run as the page receives it.
type sustainConfig struct {
	ID             string   `json:"id"`
	TitleIDs       []string `json:"titleIds"`
	Tokens         []string `json:"tokens"`
	StepWaitMs     int64    `json:"stepWaitMs"`
	StartTimeoutMs int64    `json:"startTimeoutMs"`
	MaxStreams     int      `json:"maxStreams"`
	HoldMs         int64    `json:"holdMs"`
}

// sustainStats is the sizing run's answer: the highest step that sustained,
// and every rebuffer counted on the way.
type sustainStats struct {
	ID            string `json:"id"`
	Sustaining    int    `json:"sustaining"`
	Attempted     int    `json:"attempted"`
	HitMax        bool   `json:"hitMax"`
	FailKind      string `json:"failKind"`
	StepRebuffers int    `json:"stepRebuffers"`
	HoldRebuffers int    `json:"holdRebuffers"`
	StalledErrors int    `json:"stalledErrors"`
	FatalStreams  int    `json:"fatalStreams"`
	Reason        string `json:"reason"`
}

const sustainPageScript = `
window.__pilotSustainState = { phase: "stepping", sustaining: 0 };

window.pilotSustain = async function pilotSustain(config) {
  const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const streams = [];

  async function removeStream(stream) {
    if (stream.reportTimer) clearInterval(stream.reportTimer);
    try { stream.film.pause(); } catch (error) { /* already still */ }
    if (stream.hls) stream.hls.destroy();
    if (stream.film.parentNode) stream.film.parentNode.removeChild(stream.film);
    if (stream.playback) {
      await fetch("/api/v1/playbacks/" + stream.playback.id, {
        method: "DELETE",
        headers: { "Authorization": "Bearer " + stream.token },
      }).catch(() => {});
    }
    const at = streams.indexOf(stream);
    if (at >= 0) streams.splice(at, 1);
  }

  async function addStream(index) {
    const token = config.tokens[index % config.tokens.length];
    const titleId = config.titleIds[index % config.titleIds.length];
    const film = document.createElement("video");
    film.muted = true; film.playsInline = true; film.width = 160; film.height = 90;
    film.style.cssText = "position:absolute;left:" + ((index % 8) * 164) + "px;top:" + (Math.floor(index / 8) * 94) + "px;";
    document.body.appendChild(film);
    const stream = {
      film, token, hls: null, playback: null, firstFrameAt: 0, rebuffers: 0,
      stalledErrors: 0, fatal: false, suppressWaiting: true, reportTimer: null,
    };
    streams.push(stream);
    const api = (path, method, body) => fetch(path, {
      method,
      headers: { "Content-Type": "application/json", "Authorization": "Bearer " + token },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    let answer;
    try {
      answer = await api("/api/v1/playbacks", "POST", { titleId, startMs: 0, device: hlsStatement() });
    } catch (error) {
      return { ok: false, reason: "player-error", stream };
    }
    const playback = await answer.json().catch(() => ({}));
    if (answer.status !== 201) {
      return { ok: false, reason: "play-refused-" + (playback.reason || ("status-" + answer.status)), stream };
    }
    stream.playback = playback;
    if (!window.Hls) return { ok: false, reason: "hls-unavailable", stream };
    const isHls = playback.delivery === "hls" || (playback.mimeType || "").includes("mpegurl");
    if (!isHls) return { ok: false, reason: "not-hls", stream };
    stream.hls = new Hls();
    stream.hls.on(Hls.Events.ERROR, (event, data) => {
      if (!data) return;
      if (data.details === "bufferStalledError") stream.stalledErrors++;
      if (data.fatal) stream.fatal = true;
    });
    stream.hls.loadSource(playback.link);
    stream.hls.attachMedia(film);
    film.addEventListener("waiting", () => {
      if (stream.firstFrameAt && !stream.suppressWaiting) stream.rebuffers++;
    });
    film.addEventListener("playing", () => { stream.suppressWaiting = false; });
    film.addEventListener("ended", () => {
      stream.suppressWaiting = true;
      try { film.currentTime = 0; film.play().catch(() => {}); } catch (error) { /* the loop above retries on playing */ }
    });
    // A stream stacked below the fold presents no frames in a headless
    // browser, so its start is read from loaded data, not presentation:
    // what the sizing measures is delivery keeping up, and the waiting
    // events after this point are the rebuffers.
    const firstFrame = new Promise((resolve) => {
      const note = (now) => {
        if (!stream.firstFrameAt) stream.firstFrameAt = now;
        resolve();
      };
      if (film.requestVideoFrameCallback) film.requestVideoFrameCallback(note);
      film.addEventListener("loadeddata", () => note(performance.now()), { once: true });
    });
    await Promise.race([
      new Promise((resolve) => film.addEventListener("loadedmetadata", resolve, { once: true })),
      wait(15000),
    ]);
    await Promise.race([
      film.play().catch(() => {}),
      wait(5000),
    ]);
    const started = await Promise.race([
      firstFrame.then(() => true),
      wait(config.startTimeoutMs).then(() => false),
    ]);
    if (!started) return { ok: false, reason: "timeout", stream };
    if (stream.fatal) return { ok: false, reason: "player-error", stream };
    stream.reportTimer = setInterval(() => {
      const positionMs = (playback.streamStartMs || 0) + Math.round(film.currentTime * 1000);
      api("/api/v1/playbacks/" + playback.id + "/reports", "POST", { positionMs, paused: false })
        .then((reply) => { if (reply.status === 410) stream.fatal = true; })
        .catch(() => {});
    }, 5000);
    return { ok: true, reason: "", stream };
  }

  let attempted = 0;
  let sustaining = 0;
  let hitMax = true;
  let failKind = "";
  let stepRebuffers = 0;

  for (let count = 1; count <= config.maxStreams; count++) {
    attempted = count;
    const added = await addStream(count - 1);
    if (!added.ok) {
      failKind = added.reason === "timeout" ? "start-timeout" : "player-error";
      if (added.reason && added.reason.startsWith("play-refused-")) failKind = added.reason;
      stepRebuffers += added.stream.rebuffers + added.stream.stalledErrors;
      await removeStream(added.stream);
      sustaining = count - 1;
      hitMax = false;
      break;
    }
    const stream = added.stream;
    const observeUntil = performance.now() + config.stepWaitMs;
    let failed = false;
    while (performance.now() < observeUntil) {
      if (stream.rebuffers > 0 || stream.stalledErrors > 0 || stream.fatal) { failed = true; break; }
      await wait(200);
    }
    if (failed) {
      failKind = stream.rebuffers > 0 || stream.stalledErrors > 0 ? "rebuffer" : "player-error";
      stepRebuffers += stream.rebuffers + stream.stalledErrors;
      await removeStream(stream);
      sustaining = count - 1;
      hitMax = false;
      break;
    }
    sustaining = count;
    window.__pilotSustainState = { phase: "stepping", sustaining };
  }
  if (hitMax) sustaining = config.maxStreams;

  const rebuffersAtHoldStart = streams.reduce((sum, each) => sum + each.rebuffers + each.stalledErrors, 0);
  window.__pilotSustainState = { phase: "hold", sustaining };
  const holdDeadline = performance.now() + config.holdMs;
  while (performance.now() < holdDeadline) {
    await wait(500);
  }
  window.__pilotSustainState = { phase: "done", sustaining };

  const holdRebuffers = streams.reduce((sum, each) => sum + each.rebuffers + each.stalledErrors, 0) - rebuffersAtHoldStart;
  const stats = {
    sustaining, attempted, hitMax, failKind,
    stepRebuffers, holdRebuffers,
    stalledErrors: streams.reduce((sum, each) => sum + each.stalledErrors, 0),
    fatalStreams: streams.filter((each) => each.fatal).length,
  };
  while (streams.length > 0) await removeStream(streams[0]);
  return stats;
};
`

// sustainDriverScript is the Node side: one page, progress lines as the
// phase changes, one outcome line at the end.
const sustainDriverScript = `
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
let outcome = { id: config.sustain.id, reason: "timeout" };
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true });
  const page = await context.newPage();
  page.on("pageerror", (error) => process.stdout.write(JSON.stringify({ event: "log", text: "pageerror: " + (error && error.message ? error.message : String(error)) }) + "\n"));
  await page.goto(config.front + "/", { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => typeof window.pilotSustain === "function", null, { timeout: 15000 });
  let settled = null;
  const run = page.evaluate((asked) => window.pilotSustain(asked), config.sustain)
    .then((value) => { settled = value; })
    .catch(() => { settled = { sustaining: 0, attempted: 0, reason: "player-error" }; });
  let lastPhase = "";
  const deadline = Date.now() + config.boundMs;
  while (!settled) {
    if (Date.now() > deadline) break;
    const state = await page.evaluate(() => window.__pilotSustainState || null).catch(() => null);
    if (state && state.phase !== lastPhase) {
      lastPhase = state.phase;
      process.stdout.write(JSON.stringify({ event: "phase", phase: state.phase, sustaining: state.sustaining }) + "\n");
    }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  const finalState = await page.evaluate(() => window.__pilotSustainState || null).catch(() => null);
  if (finalState && finalState.phase !== lastPhase) {
    process.stdout.write(JSON.stringify({ event: "phase", phase: finalState.phase, sustaining: finalState.sustaining }) + "\n");
  }
  await Promise.race([run.catch(() => {}), new Promise((resolve) => setTimeout(resolve, 5000))]);
  if (settled) outcome = { id: config.sustain.id, ...settled };
  await context.close();
} catch (error) {
  outcome = { id: config.sustain.id, reason: "player-error" };
}
process.stdout.write(JSON.stringify(outcome) + "\n");
await browser.close();
`

// sustain runs one sizing run in one browser page. onPhase, when given, is
// called as the page changes phase (stepping, then hold) so the caller can
// sample the machines between the two.
func (ref *player) sustain(ctx context.Context, cfg sustainConfig, onPhase func(phase string, sustaining int, nodePID int)) (sustainStats, string, error) {
	page, err := ref.pageHTML()
	if err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	front, err := ref.front(page)
	if err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	defer front.Close()

	dir, err := os.MkdirTemp("", "jellyscale-pilot-sustain-")
	if err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	defer os.RemoveAll(dir)

	stepsBound := time.Duration(cfg.MaxStreams) * (time.Duration(cfg.StartTimeoutMs)*time.Millisecond + time.Duration(cfg.StepWaitMs)*time.Millisecond + time.Minute)
	bound := stepsBound + time.Duration(cfg.HoldMs)*time.Millisecond + 2*time.Minute
	runCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	configBody, err := json.Marshal(map[string]any{
		"front": front.URL, "browserDir": ref.browserDir, "sustain": cfg, "boundMs": bound.Milliseconds(),
	})
	if err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	configPath := filepath.Join(dir, "sustain.json")
	if err := os.WriteFile(configPath, configBody, 0o600); err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	driverPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driverPath, []byte(sustainDriverScript), 0o644); err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}

	command := exec.CommandContext(runCtx, "node", driverPath, configPath)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, "", err
	}
	var stderrTail strings.Builder
	command.Stderr = &tailWriter{destination: &stderrTail, keep: 8192}
	if err := command.Start(); err != nil {
		return sustainStats{ID: cfg.ID, Reason: "player-error"}, stderrTail.String(), nil
	}
	browserPID := 0
	if command.Process != nil {
		browserPID = command.Process.Pid
	}

	stats := sustainStats{ID: cfg.ID, Reason: "timeout"}
	gotStats := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var progress struct {
			Event      string `json:"event"`
			Phase      string `json:"phase"`
			Sustaining int    `json:"sustaining"`
		}
		if json.Unmarshal(line, &progress) == nil && progress.Event == "phase" {
			if onPhase != nil {
				onPhase(progress.Phase, progress.Sustaining, browserPID)
			}
			continue
		}
		var parsed sustainStats
		if json.Unmarshal(line, &parsed) == nil && parsed.ID == cfg.ID {
			stats, gotStats = parsed, true
		}
	}
	_ = command.Wait()
	if !gotStats {
		stats = sustainStats{ID: cfg.ID, Reason: "timeout"}
	}
	return stats, stderrTail.String(), nil
}
