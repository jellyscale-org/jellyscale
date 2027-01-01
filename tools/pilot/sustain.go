// The sustain trial's player: hls.js players opened one step at a time in
// one page, each its own playback of its own cold film copy with the same
// statement, until any stream rebuffers — a waiting event or hls.js
// stalling after its first presented frame — fails, or runs out of film.
// The failed step's newest player is closed and the rest are held for the
// run's duration; a hold any stream fails is not sustained, so the newest
// stream is closed and the rest held again. The page keeps the timeline and
// each stream's Play answer; the runner decides what they mean.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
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
	// Markers, when given, are version ids no title has: the page asks to
	// play the first title at each before its first stream and after its
	// hold, before it ends any playback, so the server's own log marks
	// where the run began and where its hold ended.
	Markers []string `json:"markers,omitempty"`
}

// sustainAttempt is one step or one hold: how many streams it ran, when
// (epoch ms), and what ended it. A step is ok when no stream rebuffered,
// failed or ended while it was watched; a hold when it ran its whole
// length the same way.
type sustainAttempt struct {
	Count   int     `json:"count"`
	StartAt float64 `json:"startAt"`
	EndAt   float64 `json:"endAt"`
	OK      bool    `json:"ok"`
	Reason  string  `json:"reason"`
	// Action and RetryAfter are a refused Play's contract action and its
	// Retry-After header, as the player was answered.
	Action     string `json:"action,omitempty"`
	RetryAfter string `json:"retryAfter,omitempty"`
}

// streamHow is how the server said it sends one stream, from its Play
// answer: what the film is and what the player receives.
type streamHow struct {
	PictureSent    string `json:"pictureSent"`
	Codec          string `json:"codec"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	FilmCodec      string `json:"filmCodec"`
	FilmWidth      int    `json:"filmWidth"`
	FilmHeight     int    `json:"filmHeight"`
	SoundCodec     string `json:"soundCodec"`
	SoundChannels  int    `json:"soundChannels"`
	FilmSoundCodec string `json:"filmSoundCodec"`
	FilmChannels   int    `json:"filmChannels"`
	LengthMs       int64  `json:"lengthMs"`
}

// sustainStream is one stream's whole life in the run.
type sustainStream struct {
	PlaybackID string    `json:"playbackId"`
	How        streamHow `json:"how"`
	Rebuffers  int       `json:"rebuffers"`
	// Moves counts the streams the server moved this playback to; one that
	// moved no longer plays the picture its Play answered with.
	Moves int  `json:"moves"`
	Fatal bool `json:"fatal"`
	Ended bool `json:"ended"`
	// EndedAtMs is where on the version's clock the stream ended, if it did.
	EndedAtMs int64 `json:"endedAtMs"`
}

// sustainStats is the sizing run's timeline: every step and hold, and every
// stream it opened. Refused names a stream the server would not send as a
// re-encode, which ends the run unmeasured.
type sustainStats struct {
	ID      string           `json:"id"`
	Steps   []sustainAttempt `json:"steps"`
	Holds   []sustainAttempt `json:"holds"`
	Streams []sustainStream  `json:"streams"`
	Refused string           `json:"refused"`
	Reason  string           `json:"reason"`
}

const sustainPageScript = `
window.__pilotSustainState = { phase: "starting", count: 0 };

window.pilotSustain = async function pilotSustain(config) {
  const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const clock = () => performance.timeOrigin + performance.now();
  const streams = [];
  const opened = [];
  const steps = [];
  const holds = [];
  // Any stream at all, not only the newest: a rebuffer after its first
  // presented frame, hls.js stalling, a stall still open (waiting with no
  // frame presented since), a fatal error, or the film ending (a stream
  // that ran out of film is no longer a conversion).
  const trouble = () => {
    for (const each of streams) {
      if (each.fatal) return "fatal";
      if (each.ended) return "film-too-short";
      if (each.moves > 0) return "stream-moved";
      if (each.rebuffers > 0 || each.stalledErrors > 0 || each.stalled) return "rebuffer";
    }
    return "";
  };

  async function removeStream(stream) {
    if (stream.reportTimer) clearInterval(stream.reportTimer);
    try { stream.film.pause(); } catch (error) { /* already still */ }
    if (stream.hls) stream.hls.destroy();
    if (stream.film.parentNode) stream.film.parentNode.removeChild(stream.film);
    if (stream.playback) {
      await fetch("/api/v1/playbacks/" + stream.playback.id, {
        method: "DELETE", headers: { "Authorization": "Bearer " + stream.token },
      }).catch(() => {});
    }
    const at = streams.indexOf(stream);
    if (at >= 0) streams.splice(at, 1);
  }

  async function addStream(index) {
    const token = config.tokens[index % config.tokens.length];
    const titleId = config.titleIds[index];
    const film = document.createElement("video");
    film.muted = true; film.playsInline = true; film.width = 92; film.height = 52;
    // Every tile inside the viewport, so every stream presents its frames.
    film.style.cssText = "position:absolute;left:" + ((index % 20) * 96) + "px;top:" + (Math.floor(index / 20) * 56) + "px;";
    document.body.appendChild(film);
    const stream = {
      film, token, hls: null, playback: null, firstFrameAt: 0, rebuffers: 0, stalledErrors: 0, moves: 0,
      fatal: false, ended: false, reportTimer: null, record: null, troubles: 0, stalled: false,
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
      return {
        ok: false, reason: "play-refused-" + (playback.reason || ("status-" + answer.status)), stream,
        action: playback.action || "", retryAfter: answer.headers.get("Retry-After") || "",
      };
    }
    stream.playback = playback;
    const how = playback.how || {};
    const picture = how.picture || {};
    const sound = how.sound || {};
    stream.record = {
      playbackId: playback.id, rebuffers: 0, fatal: false, ended: false,
      how: {
        pictureSent: picture.sent || "", codec: picture.codec || "", width: picture.width || 0, height: picture.height || 0,
        filmCodec: picture.filmCodec || picture.codec || "", filmWidth: picture.filmWidth || picture.width || 0,
        filmHeight: picture.filmHeight || picture.height || 0,
        soundCodec: sound.codec || "", soundChannels: sound.channels || 0,
        filmSoundCodec: sound.filmCodec || sound.codec || "", filmChannels: sound.filmChannels || sound.channels || 0,
        lengthMs: playback.lengthMs || 0,
      },
    };
    opened.push(stream);
    if (playback.delivery !== "hls") return { ok: false, reason: "not-hls", stream };
    if (stream.record.how.pictureSent !== "re-encoded") return { ok: false, reason: "not-a-reencode", stream };
    if (!window.Hls) return { ok: false, reason: "hls-unavailable", stream };
    stream.hls = playHls(film, playback.link, (data) => {
      if (data.details === "bufferStalledError" && stream.firstFrameAt) { stream.stalledErrors++; stream.troubles++; }
      if (data.fatal) stream.fatal = true;
    }, () => { stream.moves++; });
    film.addEventListener("waiting", () => { if (stream.firstFrameAt) { stream.rebuffers++; stream.troubles++; stream.stalled = true; } });
    film.addEventListener("ended", () => {
      stream.ended = true;
      stream.endedAtMs = (playback.streamStartMs || 0) + Math.round(film.currentTime * 1000);
    });
    // Every presented frame ends an open stall; the first also starts the
    // stream's watch.
    const firstFrame = new Promise((resolve) => {
      const onFrame = (now) => {
        if (!stream.firstFrameAt) { stream.firstFrameAt = performance.timeOrigin + now; resolve(); }
        stream.stalled = false;
        film.requestVideoFrameCallback(onFrame);
      };
      film.requestVideoFrameCallback(onFrame);
    });
    await Promise.race([new Promise((resolve) => film.addEventListener("loadedmetadata", resolve, { once: true })), wait(15000)]);
    await Promise.race([film.play().catch(() => {}), wait(5000)]);
    const started = await Promise.race([firstFrame.then(() => true), wait(config.startTimeoutMs).then(() => false)]);
    if (!started) return { ok: false, reason: "start-timeout", stream };
    if (stream.fatal) return { ok: false, reason: "fatal", stream };
    stream.reportTimer = setInterval(() => {
      const positionMs = (playback.streamStartMs || 0) + Math.round(film.currentTime * 1000);
      api("/api/v1/playbacks/" + playback.id + "/reports", "POST", { positionMs, paused: false })
        .then((reply) => { if (reply.status === 410) stream.fatal = true; })
        .catch(() => {});
    }, 5000);
    return { ok: true, reason: "", stream };
  }

  const mark = async (versionId) => {
    await fetch("/api/v1/playbacks", {
      method: "POST",
      headers: { "Content-Type": "application/json", "Authorization": "Bearer " + config.tokens[0] },
      body: JSON.stringify({ titleId: config.titleIds[0], versionId, startMs: 0, device: hlsStatement() }),
    }).catch(() => {});
  };
  if (config.markers) await mark(config.markers[0]);

  let refused = "";
  for (let count = 1; count <= config.maxStreams; count++) {
    window.__pilotSustainState = { phase: "step", count };
    const startAt = clock();
    const added = await addStream(count - 1);
    let reason = added.ok ? "" : added.reason;
    if (added.ok) {
      const until = performance.now() + config.stepWaitMs;
      while (!reason && performance.now() < until) { await wait(200); reason = trouble(); }
    }
    steps.push({ count, startAt, endAt: clock(), ok: !reason, reason, action: added.action || "", retryAfter: added.retryAfter || "" });
    if (reason === "not-a-reencode" || reason === "not-hls") refused = reason;
    if (reason) { await removeStream(added.stream); break; }
  }

  // Hold the highest step that stepped clean; a hold any stream fails is
  // not sustained, so it steps down one stream and holds again. A moved
  // stream no longer plays the picture being sized, so it is not held.
  while (!refused && streams.length > 0) {
    for (const dead of streams.filter((each) => each.fatal || each.ended || each.moves > 0)) await removeStream(dead);
    if (streams.length === 0) break;
    // The step's counts are spent, but a stall it left open is not: it must
    // end, within one step's watch, before the hold starts; one still open
    // then fails the hold at its first look.
    const settleUntil = performance.now() + config.stepWaitMs;
    while (streams.some((each) => each.stalled) && performance.now() < settleUntil) await wait(200);
    for (const each of streams) { each.rebuffers = 0; each.stalledErrors = 0; }
    const count = streams.length;
    window.__pilotSustainState = { phase: "hold", count };
    const startAt = clock();
    const until = performance.now() + config.holdMs;
    let reason = "";
    while (!reason && performance.now() < until) { await wait(500); reason = trouble(); }
    holds.push({ count, startAt, endAt: clock(), ok: !reason, reason });
    if (!reason) break;
    await removeStream(streams[streams.length - 1]);
  }
  window.__pilotSustainState = { phase: "done", count: streams.length };
  if (config.markers) await mark(config.markers[1]);

  for (const each of opened) {
    each.record.rebuffers = each.troubles;
    each.record.fatal = each.fatal;
    each.record.moves = each.moves;
    each.record.ended = each.ended;
    each.record.endedAtMs = each.endedAtMs || 0;
  }
  const result = { steps, holds, refused, streams: opened.map((each) => each.record) };
  while (streams.length > 0) await removeStream(streams[0]);
  return result;
};
`

// sustainDriverScript is the Node side: one page in a viewport that holds
// every tile, one timeline line at the end.
const sustainDriverScript = `
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage", "--autoplay-policy=no-user-gesture-required"] });
let outcome = { id: config.sustain.id, reason: "timeout" };
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 1920, height: 1080 } });
  const page = await context.newPage();
  await page.goto(config.front + "/", { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => typeof window.pilotSustain === "function", null, { timeout: 15000 });
  const settled = await page.evaluate((asked) => window.pilotSustain(asked), config.sustain)
    .catch(() => ({ reason: "player-error" }));
  outcome = { id: config.sustain.id, ...settled };
  await context.close();
} catch (error) {
  outcome = { id: config.sustain.id, reason: "player-error" };
}
process.stdout.write(JSON.stringify(outcome) + "\n");
await browser.close();
`

// sustain runs one sizing run in one browser page, under clientCap cores
// (a systemd-run scope's CPUQuota) when one is given. onStart is told the
// driver's pid, so the caller can sample the client's CPU meanwhile.
func sustainPlayback(ref *player, ctx context.Context, cfg sustainConfig, clientCap float64, onStart func(pid int)) (sustainStats, string, error) {
	page, err := pageHTML(ref)
	if err != nil {
		return sustainStats{}, "", err
	}
	front, err := ref.Front(page)
	if err != nil {
		return sustainStats{}, "", err
	}
	defer front.Close()

	dir, err := os.MkdirTemp("", "jellyscale-pilot-sustain-")
	if err != nil {
		return sustainStats{}, "", err
	}
	defer os.RemoveAll(dir)

	steps := time.Duration(cfg.MaxStreams) * (time.Duration(cfg.StartTimeoutMs+cfg.StepWaitMs)*time.Millisecond + time.Minute)
	holds := time.Duration(cfg.MaxStreams) * (time.Duration(cfg.HoldMs)*time.Millisecond + time.Minute)
	runCtx, cancel := context.WithTimeout(ctx, steps+holds+2*time.Minute)
	defer cancel()

	configBody, err := json.Marshal(map[string]any{"front": front.URL, "browserDir": ref.BrowserDir, "sustain": cfg})
	if err != nil {
		return sustainStats{}, "", err
	}
	configPath := filepath.Join(dir, "sustain.json")
	if err := os.WriteFile(configPath, configBody, 0o600); err != nil {
		return sustainStats{}, "", err
	}
	driverPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driverPath, []byte(sustainDriverScript), 0o644); err != nil {
		return sustainStats{}, "", err
	}

	args := []string{"node", driverPath, configPath}
	if clientCap > 0 {
		quota := fmt.Sprintf("CPUQuota=%d%%", int(math.Round(clientCap*100)))
		args = append([]string{"systemd-run", "--user", "--scope", "--quiet", "-p", quota, "--"}, args...)
	}
	command := exec.CommandContext(runCtx, args[0], args[1:]...)
	var stdout, stderrTail strings.Builder
	command.Stdout = &stdout
	command.Stderr = &tailWriter{Destination: &stderrTail, Keep: 8192}
	if err := command.Start(); err != nil {
		return sustainStats{}, stderrTail.String(), fmt.Errorf("starting the reference player: %w", err)
	}
	onStart(command.Process.Pid)
	_ = command.Wait()
	stats := sustainStats{ID: cfg.ID, Reason: "timeout"}
	for _, line := range strings.Split(stdout.String(), "\n") {
		var parsed sustainStats
		if json.Unmarshal([]byte(line), &parsed) == nil && parsed.ID == cfg.ID {
			stats = parsed
		}
	}
	return stats, stderrTail.String(), nil
}
