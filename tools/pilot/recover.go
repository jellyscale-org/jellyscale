// The recovery trial's player: one sustained HLS playback with the sound
// and subtitle picked, held playing while the runner kills the worker that
// holds its job, then read for when a presented frame next appears without
// a reload. The page signals it is playing steadily (its playback id, for
// the log's job record), waits for the runner's signal file, and measures
// from the moment it is released — the kill itself already happened by
// then, and the gap is a page evaluation, not a buffer.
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

// recoverJob is one trial as the page receives it.
type recoverJob struct {
	ID              string `json:"id"`
	TitleID         string `json:"titleId"`
	Token           string `json:"token"`
	AudioTrackID    string `json:"audioTrackId"`
	SubtitleTrackID string `json:"subtitleTrackId"`
	StartMs         int64  `json:"startMs"`
	SettleMs        int64  `json:"settleMs"`
	ResumeWaitMs    int64  `json:"resumeWaitMs"`
	TimeoutMs       int64  `json:"timeoutMs"`
}

// recoverOutcome is one trial's answer. Reason is a code, never a link or
// a credential; CueText is subtitle text the server sent this playback,
// which a published result never carries — the gate compares it and keeps
// only whether it matched.
type recoverOutcome struct {
	ID            string `json:"id"`
	Resumed       bool   `json:"resumed"`
	RecoveredMs   int64  `json:"recoveredMs"`
	NoStall       bool   `json:"noStall"`
	DriftMs       int64  `json:"driftMs"`
	PositionMs    int64  `json:"positionMs"`
	SelectedAudio string `json:"selectedAudio"`
	SelectedSub   string `json:"selectedSubtitle"`
	Delivery      string `json:"delivery"`
	CueText       string `json:"cueText"`
	CueCovers     bool   `json:"cueCovers"`
	CueMatches    bool   `json:"cueMatches"`
	Reason        string `json:"reason"`
}

// recoverReady is the driver's ready line: the playback the kill must find.
type recoverReady struct {
	Event      string `json:"event"`
	ID         string `json:"id"`
	PlaybackID string `json:"playbackId"`
}

const recoverPageScript = `
// hlsStatement is a player that takes only HLS, with picks: the recovery
// and sustain trials play conversions, because a file has no worker to kill
// and no conversion to fall behind on.
function hlsStatement() {
  return {
    delivery: ["hls"],
    file: { containers: ["mp4", "mkv"], choosesAudio: true, subtitles: ["subrip", "ass", "hdmv_pgs_subtitle"] },
    video: [{ codec: "h264", profiles: ["constrained-baseline", "baseline", "main", "high"], maxLevel: 52,
      maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] }],
    audio: [{ codec: "aac", maxChannels: 2 }],
  };
}

function parseVTT(text) {
  const cues = [];
  for (const block of text.split(/\n\s*\n/)) {
    const lines = block.split("\n").map((each) => each.trim()).filter(Boolean);
    const timing = lines.find((each) => each.includes("-->"));
    if (!timing) continue;
    const parse = (stamp) => {
      const parts = stamp.trim().split(":").map(Number);
      if (parts.length === 3) return ((parts[0] * 60 + parts[1]) * 1000) + parts[2];
      if (parts.length === 2) return ((parts[0] * 60) * 1000) + parts[1] * 1000 + 0;
      return NaN;
    };
    const spans = timing.split("-->").map((each) => each.trim().split(/\s+/)[0]);
    const value = lines.filter((each) => !each.includes("-->") && each !== "WEBVTT").join(" ");
    cues.push({ startMs: parse(spans[0]) || 0, endMs: parse(spans[1]) || 0, text: value });
  }
  return cues;
}

window.__pilotReady = false;
window.__pilotTrial = null;
window.__pilotRelease = null;

window.pilotRecover = async function pilotRecover(job) {
  const film = document.createElement("video");
  film.muted = true; film.playsInline = true; film.width = 320; film.height = 180;
  document.body.appendChild(film);
  const api = (path, method, body) => fetch(path, {
    method,
    headers: { "Content-Type": "application/json", "Authorization": "Bearer " + job.token },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  const state = {
    firstFrameAt: 0, frames: 0, stalled: false, stallStart: 0, stallAfterReleaseMs: 0,
    fatal: "", ended: false, released: false, releasedAt: 0, posAtReleaseMs: 0,
    resumeFrameAt: 0, awaitingResumeFrame: false, firstFrameAfterRelease: 0,
  };
  let hls = null;
  let playback = null;
  const cleanup = async () => {
    try { film.pause(); } catch (error) { /* already still */ }
    if (hls) hls.destroy();
    if (playback) await api("/api/v1/playbacks/" + playback.id, "DELETE").catch(() => {});
  };
  const versionPos = () => (playback ? (playback.streamStartMs || 0) : 0) + Math.round(film.currentTime * 1000);
  const fetchCues = async (link, tries) => {
    for (let attempt = 0; attempt < tries; attempt++) {
      try {
        // Bounded per try: an extraction the server holds open must not
        // hold the trial hostage before its playback even starts.
        const answer = await fetch(link, { signal: AbortSignal.timeout(2000) });
        if (answer.status === 200) return parseVTT(await answer.text());
      } catch (error) { /* retry below */ }
      await wait(500);
    }
    return [];
  };
  const cueAt = (cues, positionMs) => {
    const base = playback ? (playback.fileStartMs || 0) : 0;
    return cues.find((cue) => cue.startMs + base <= positionMs && positionMs < cue.endMs + base) || null;
  };
  try {
    const answer = await api("/api/v1/playbacks", "POST", {
      titleId: job.titleId, startMs: job.startMs,
      audioTrackId: job.audioTrackId, subtitleTrackId: job.subtitleTrackId,
      device: hlsStatement(),
    });
    const started = await answer.json();
    if (answer.status !== 201) {
      return { resumed: false, reason: "play-refused-" + (started.reason || ("status-" + answer.status)) };
    }
    playback = started;
    const isHls = playback.delivery === "hls" || (playback.mimeType || "").includes("mpegurl");
    if (!isHls) {
      const outcome = { resumed: false, reason: "not-hls", delivery: playback.delivery || "" };
      await cleanup();
      return outcome;
    }
    if (!window.Hls) { await cleanup(); return { resumed: false, reason: "hls-unavailable", delivery: "hls" }; }
    const subtitleSent = (playback.subtitles || []).find((each) => each.delivery === "webvtt" && each.link);
    const cuesBefore = subtitleSent ? await fetchCues(subtitleSent.link, 8) : [];

    hls = new Hls();
    hls.on(Hls.Events.ERROR, (event, data) => { if (data && data.fatal) state.fatal = data.details || data.type || "fatal"; });
    hls.loadSource(playback.link);
    hls.attachMedia(film);
    film.addEventListener("waiting", () => {
      if (state.firstFrameAt && !state.stalled) { state.stalled = true; state.stallStart = performance.now(); }
    });
    film.addEventListener("playing", () => {
      if (state.stalled) {
        state.stalled = false;
        if (state.released) {
          state.stallAfterReleaseMs += performance.now() - state.stallStart;
          state.awaitingResumeFrame = true;
        }
      }
    });
    film.addEventListener("ended", () => { state.ended = true; });
    const countFrame = (now) => {
      state.frames++;
      if (!state.firstFrameAt) state.firstFrameAt = now;
      if (state.released && !state.firstFrameAfterRelease && now >= state.releasedAt) {
        state.firstFrameAfterRelease = now;
      }
      if (state.released && state.awaitingResumeFrame && now >= state.releasedAt) {
        state.resumeFrameAt = now;
        state.awaitingResumeFrame = false;
      }
      if (film.requestVideoFrameCallback) film.requestVideoFrameCallback(countFrame);
    };
    if (film.requestVideoFrameCallback) film.requestVideoFrameCallback(countFrame);

    await Promise.race([
      new Promise((resolve) => film.addEventListener("loadedmetadata", resolve, { once: true })),
      wait(20000),
    ]);
    const seekSeconds = Math.max(0, ((playback.startMs || 0) - (playback.streamStartMs || 0)) / 1000);
    if (seekSeconds > 0) {
      const seeked = new Promise((resolve) => film.addEventListener("seeked", resolve, { once: true }));
      film.currentTime = seekSeconds;
      await Promise.race([seeked, wait(10000)]);
    }
    await Promise.race([film.play().catch(() => {}), wait(5000)]);
    const deadline = performance.now() + job.timeoutMs;
    while (!state.firstFrameAt && performance.now() < deadline) {
      if (state.fatal) break;
      await wait(50);
    }
    if (!state.firstFrameAt) {
      await cleanup();
      return { resumed: false, reason: state.fatal ? "player-error" : "timeout", delivery: "hls",
        selectedAudio: playback.selectedAudioTrackId || "", selectedSubtitle: playback.selectedSubtitleTrackId || "" };
    }
    // Settle: playing steadily, position advancing, before the kill.
    const settleStart = performance.now();
    let lastPos = film.currentTime;
    while (performance.now() - settleStart < job.settleMs) {
      if (state.fatal) break;
      await wait(200);
      if (film.paused && !state.ended) { try { await film.play(); } catch (error) { break; } }
      if (Math.abs(film.currentTime - lastPos) > 0.01) lastPos = film.currentTime;
    }
    if (state.fatal) {
      await cleanup();
      return { resumed: false, reason: "player-error", delivery: "hls" };
    }
    let releaseResolve;
    const releasePromise = new Promise((resolve) => { releaseResolve = resolve; });
    window.__pilotRelease = () => {
      if (state.released) return;
      state.released = true;
      state.releasedAt = performance.now();
      state.posAtReleaseMs = versionPos();
      releaseResolve();
    };
    window.__pilotTrial = {
      playbackId: playback.id,
      selectedAudio: playback.selectedAudioTrackId || "",
      selectedSubtitle: playback.selectedSubtitleTrackId || "",
      delivery: playback.delivery || "",
    };
    window.__pilotReady = true;
    await releasePromise;

    const resumeDeadline = state.releasedAt + job.resumeWaitMs;
    let resumed = false;
    let noStall = false;
    let recoveredMs = 0;
    const framesAtRelease = state.frames;
    while (performance.now() < resumeDeadline) {
      if (state.fatal) break;
      if (state.resumeFrameAt) { resumed = true; recoveredMs = Math.round(state.resumeFrameAt - state.releasedAt); break; }
      if (state.ended && !state.stalled) {
        resumed = true; noStall = true;
        recoveredMs = state.firstFrameAfterRelease ? Math.round(state.firstFrameAfterRelease - state.releasedAt) : 0;
        break;
      }
      await wait(100);
    }
    if (!resumed && !state.fatal && !state.stalled && state.frames > framesAtRelease) {
      resumed = true; noStall = true;
      recoveredMs = state.firstFrameAfterRelease ? Math.round(state.firstFrameAfterRelease - state.releasedAt) : 0;
    }
    const positionMs = versionPos();
    const expectedAdvance = (performance.now() - state.releasedAt) - state.stallAfterReleaseMs;
    const driftMs = Math.abs(Math.round(positionMs - state.posAtReleaseMs - expectedAdvance));
    let cueText = "";
    let cueCovers = false;
    let cueMatches = false;
    if (resumed && subtitleSent) {
      const cuesAfter = await fetchCues(subtitleSent.link, 24);
      const covering = cueAt(cuesAfter, positionMs);
      const before = cueAt(cuesBefore, positionMs);
      if (covering) {
        cueCovers = true;
        cueText = covering.text;
        cueMatches = Boolean(before && before.text === covering.text);
      }
    }
    const outcome = {
      resumed, recoveredMs: Math.max(0, Math.round(recoveredMs)), noStall,
      driftMs, positionMs,
      selectedAudio: playback.selectedAudioTrackId || "",
      selectedSubtitle: playback.selectedSubtitleTrackId || "",
      delivery: playback.delivery || "",
      cueText, cueCovers, cueMatches,
      reason: resumed ? "" : (state.fatal ? "player-error" : "no-resume"),
    };
    await cleanup();
    return outcome;
  } catch (error) {
    await cleanup().catch(() => {});
    return { resumed: false, reason: "player-error" };
  }
};
`

// recoverDriverScript is the Node side of one trial: it announces the
// steady playback, waits for the runner's signal file (created only after
// the kill), releases the page, and prints the outcome as one JSON line.
const recoverDriverScript = `
import { createRequire } from "node:module";
import { readFileSync, existsSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage"] });
let outcome = { id: config.job.id, resumed: false, reason: "timeout" };
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true });
  const page = await context.newPage();
  await page.goto(config.front + "/", { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => typeof window.pilotRecover === "function", null, { timeout: 15000 });
  let settled = null;
  const trial = page.evaluate((asked) => window.pilotRecover(asked), config.job)
    .then((value) => { settled = value; })
    .catch(() => { settled = { resumed: false, reason: "player-error" }; });
  let announced = false;
  let released = false;
  const deadline = Date.now() + config.job.timeoutMs + 60000;
  while (!settled) {
    if (Date.now() > deadline) break;
    if (!announced) {
      const info = await page.evaluate(() => (window.__pilotReady ? window.__pilotTrial : null)).catch(() => null);
      if (info) {
        announced = true;
        process.stdout.write(JSON.stringify({ event: "ready", id: config.job.id, playbackId: info.playbackId }) + "\n");
      }
    }
    if (announced && !released && existsSync(config.signalFile)) {
      released = true;
      await page.evaluate(() => { if (window.__pilotRelease) window.__pilotRelease(); }).catch(() => {});
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  await trial.catch(() => {});
  if (settled) outcome = { id: config.job.id, ...settled };
  await context.close();
} catch (error) {
  outcome = { id: config.job.id, resumed: false, reason: "player-error" };
}
process.stdout.write(JSON.stringify(outcome) + "\n");
await browser.close();
`

// recover runs one trial: it starts the page, waits for its ready line,
// calls kill with the steady playback's id (the kill happens while the
// page waits), signals the release, and reads the outcome. kill returns ""
// when the holder died, else a pilot reason; the page is released either
// way, so a failed kill never leaves a playback hanging.
func (ref *player) recover(ctx context.Context, job recoverJob, kill func(playbackID string) string) (recoverOutcome, string, string, error) {
	page, err := ref.pageHTML()
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	front, err := ref.front(page)
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	defer front.Close()

	dir, err := os.MkdirTemp("", "jellyscale-pilot-recover-")
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	defer os.RemoveAll(dir)
	signalPath := filepath.Join(dir, "released")

	bound := time.Duration(job.TimeoutMs)*time.Millisecond + 90*time.Second
	runCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	configBody, err := json.Marshal(map[string]any{
		"front": front.URL, "browserDir": ref.browserDir, "job": job, "signalFile": signalPath,
	})
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	configPath := filepath.Join(dir, "trial.json")
	if err := os.WriteFile(configPath, configBody, 0o600); err != nil {
		return recoverOutcome{}, "", "", err
	}
	driverPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driverPath, []byte(recoverDriverScript), 0o644); err != nil {
		return recoverOutcome{}, "", "", err
	}

	command := exec.CommandContext(runCtx, "node", driverPath, configPath)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	var stderrTail strings.Builder
	command.Stderr = &tailWriter{destination: &stderrTail, keep: 8192}
	if err := command.Start(); err != nil {
		return recoverOutcome{ID: job.ID, Reason: "player-error"}, stderrTail.String(), "player-error", nil
	}

	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	killReason := ""
	released := false
	var outcome recoverOutcome
	gotOutcome := false
	for line := range lines {
		var ready recoverReady
		if json.Unmarshal([]byte(line), &ready) == nil && ready.Event == "ready" && ready.PlaybackID != "" {
			if !released {
				killReason = kill(ready.PlaybackID)
				_ = os.WriteFile(signalPath, []byte("kill\n"), 0o600)
				released = true
			}
			continue
		}
		var parsed recoverOutcome
		if json.Unmarshal([]byte(line), &parsed) == nil && parsed.ID == job.ID {
			outcome, gotOutcome = parsed, true
		}
	}
	_ = command.Wait()
	if !gotOutcome {
		outcome = recoverOutcome{ID: job.ID, Reason: "timeout"}
	}
	return outcome, stderrTail.String(), killReason, nil
}
