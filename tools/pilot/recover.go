// The recovery trial's player: one HLS playback of a forced re-encode with
// the sound and subtitle picked. It plays until its buffer ahead is at most
// the frontier bound — the player is close to what the job has made, so a
// dead job must be made again before it can go on — and then announces its
// playback id for the kill. The runner stamps the moment it issues the kill
// and hands it to the page, which keeps a timeline on the same wall clock:
// every stall after the first frame, the presented frame that ends it and
// both frames' media times, the sound tracks the media element has enabled
// at the resumed frame and the decoded audio either side, and the cue that
// covers the resumed frame's own media time. The runner, not the page,
// decides what the timeline means.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// recoverJob is one trial as the page receives it.
type recoverJob struct {
	ID              string `json:"id"`
	TitleID         string `json:"titleId"`
	VersionID       string `json:"versionId"`
	Token           string `json:"token"`
	AudioTrackID    string `json:"audioTrackId"`
	SubtitleTrackID string `json:"subtitleTrackId"`
	StartMs         int64  `json:"startMs"`
	SettleMs        int64  `json:"settleMs"`
	FrontierMs      int64  `json:"frontierMs"`
	FrontierWaitMs  int64  `json:"frontierWaitMs"`
	ResumeWaitMs    int64  `json:"resumeWaitMs"`
	TimeoutMs       int64  `json:"timeoutMs"`
}

// stallSpan is one stall after the first frame, on the wall clock (epoch
// ms): when the player started waiting and the media time of the last frame
// it presented, and the first presented frame past that media time.
type stallSpan struct {
	StartAt     float64 `json:"startAt"`
	StartMedia  float64 `json:"startMedia"`
	ResumeAt    float64 `json:"resumeAt"`
	ResumeMedia float64 `json:"resumeMedia"`
}

// recoverOutcome is one trial's timeline. Reason is a page code for a trial
// that never reached the kill, never a link or a credential; CueText is
// subtitle text, which a published result never carries — the gate compares
// it and keeps only whether it matched.
type recoverOutcome struct {
	ID            string      `json:"id"`
	Reason        string      `json:"reason"`
	PlaybackID    string      `json:"playbackId"`
	Delivery      string      `json:"delivery"`
	PictureSent   string      `json:"pictureSent"`
	SelectedAudio string      `json:"selectedAudio"`
	SelectedSub   string      `json:"selectedSubtitle"`
	KillAt        float64     `json:"killAt"`
	MinAheadMs    float64     `json:"minAheadMs"` // The least buffer ahead seen before the kill.
	Stalls        []stallSpan `json:"stalls"`
	Fatal         string      `json:"fatal"`
	Ended         bool        `json:"ended"`
	// AudioLanguages are the languages of the sound tracks the media element
	// had enabled at the resumed frame (Chromium lists them with the
	// AudioVideoTracks feature, from the stream's own track headers).
	AudioLanguages []string `json:"audioLanguages"`
	AudioMeasured  bool     `json:"audioMeasured"`
	AudioAtStall   float64  `json:"audioAtStall"`
	AudioAfter     float64  `json:"audioAfter"`
	CueText        string   `json:"cueText"`
	CueCovers      bool     `json:"cueCovers"`
	CueMatches     bool     `json:"cueMatches"`
}

// recoverReady is the driver's ready line: the playback the kill must find.
type recoverReady struct {
	Event      string `json:"event"`
	ID         string `json:"id"`
	PlaybackID string `json:"playbackId"`
}

const recoverPageScript = `
// hlsStatement is a player that takes only HLS: the recovery and sustain
// trials play conversions, because a file has no worker to kill and no
// conversion to fall behind on.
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
  const stamp = (value) => {
    const parts = value.trim().split(":").map(Number);
    if (parts.length === 3) return ((parts[0] * 60 + parts[1]) * 60 + parts[2]) * 1000;
    if (parts.length === 2) return (parts[0] * 60 + parts[1]) * 1000;
    return NaN;
  };
  for (const block of text.split(/\n\s*\n/)) {
    const lines = block.split("\n").map((each) => each.trim()).filter(Boolean);
    const timing = lines.find((each) => each.includes("-->"));
    if (!timing) continue;
    const spans = timing.split("-->").map((each) => each.trim().split(/\s+/)[0]);
    const value = lines.slice(lines.indexOf(timing) + 1).join(" ");
    cues.push({ startMs: stamp(spans[0]), endMs: stamp(spans[1]), text: value });
  }
  return cues.filter((cue) => !Number.isNaN(cue.startMs) && !Number.isNaN(cue.endMs));
}

window.__pilotState = { phase: "starting" };
window.__pilotKilled = null;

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
  const clock = (at) => performance.timeOrigin + at;
  const out = { id: job.id, reason: "", stalls: [], fatal: "", ended: false, killAt: 0 };
  let hls = null;
  let playback = null;
  let firstFrameAt = 0;
  let lastMedia = -1;
  let openStall = null;
  const cleanup = async () => {
    try { film.pause(); } catch (error) { /* already still */ }
    if (hls) hls.destroy();
    if (playback) await api("/api/v1/playbacks/" + playback.id, "DELETE").catch(() => {});
  };
  const audioBytes = () => (typeof film.webkitAudioDecodedByteCount === "number" ? film.webkitAudioDecodedByteCount : -1);
  const enabledAudio = () => (film.audioTracks ? Array.from(film.audioTracks).filter((each) => each.enabled).map((each) => each.language || "") : []);
  const fetchCues = async (link, tries) => {
    for (let attempt = 0; attempt < tries; attempt++) {
      try {
        const answer = await fetch(link, { signal: AbortSignal.timeout(2000) });
        if (answer.status === 200) return parseVTT(await answer.text());
      } catch (error) { /* tried again below */ }
      await wait(500);
    }
    return [];
  };
  // Version time (ms) of a cue's time and of the media element's time.
  const cueVersionMs = (ms) => (playback.fileStartMs || 0) + ms;
  const mediaVersionMs = (seconds) => (playback.streamStartMs || 0) + seconds * 1000;
  try {
    // A 720p player: the matrix's 1080p film must be re-encoded for it, so
    // its job is real work a dead worker leaves undone.
    const device = hlsStatement();
    device.video[0].maxWidth = 1280;
    device.video[0].maxHeight = 720;
    const answer = await api("/api/v1/playbacks", "POST", {
      titleId: job.titleId, versionId: job.versionId, startMs: job.startMs,
      audioTrackId: job.audioTrackId, subtitleTrackId: job.subtitleTrackId, device,
    });
    const started = await answer.json().catch(() => ({}));
    if (answer.status !== 201) {
      out.reason = "play-refused-" + (started.reason || ("status-" + answer.status));
      return out;
    }
    playback = started;
    out.playbackId = playback.id;
    out.delivery = playback.delivery || "";
    out.pictureSent = (playback.how && playback.how.picture && playback.how.picture.sent) || "";
    out.selectedAudio = playback.selectedAudioTrackId || "";
    out.selectedSubtitle = playback.selectedSubtitleTrackId || "";
    if (out.delivery !== "hls") { out.reason = "not-hls"; await cleanup(); return out; }
    // A trial needs film after its start: a frontier, a kill, a resume.
    if (playback.lengthMs && job.startMs + 60000 > playback.lengthMs) { out.reason = "film-too-short"; await cleanup(); return out; }
    if (!window.Hls) { out.reason = "hls-unavailable"; await cleanup(); return out; }
    const subtitleSent = (playback.subtitles || []).find((each) => each.delivery === "webvtt" && each.link);
    const cuesBefore = subtitleSent ? await fetchCues(subtitleSent.link, 8) : [];

    hls = new Hls();
    hls.on(Hls.Events.ERROR, (event, data) => { if (data && data.fatal) out.fatal = data.details || data.type || "fatal"; });
    hls.loadSource(playback.link);
    hls.attachMedia(film);
    film.addEventListener("waiting", () => {
      if (firstFrameAt && !openStall) {
        openStall = { startAt: clock(performance.now()), startMedia: lastMedia, resumeAt: 0, resumeMedia: 0 };
        out.stalls.push(openStall);
      }
    });
    film.addEventListener("ended", () => { out.ended = true; });
    const onFrame = (now, meta) => {
      if (!firstFrameAt) firstFrameAt = clock(now);
      if (openStall && meta.mediaTime > openStall.startMedia + 0.001) {
        openStall.resumeAt = clock(now);
        openStall.resumeMedia = meta.mediaTime;
        openStall.audio = enabledAudio();
        openStall = null;
      }
      lastMedia = Math.max(lastMedia, meta.mediaTime);
      film.requestVideoFrameCallback(onFrame);
    };
    film.requestVideoFrameCallback(onFrame);

    await Promise.race([new Promise((resolve) => film.addEventListener("loadedmetadata", resolve, { once: true })), wait(20000)]);
    const seekSeconds = Math.max(0, ((playback.startMs || 0) - (playback.streamStartMs || 0)) / 1000);
    if (seekSeconds > 0) {
      const seeked = new Promise((resolve) => film.addEventListener("seeked", resolve, { once: true }));
      film.currentTime = seekSeconds;
      await Promise.race([seeked, wait(10000)]);
    }
    await Promise.race([film.play().catch(() => {}), wait(5000)]);
    const startDeadline = performance.now() + job.timeoutMs;
    while (!firstFrameAt && !out.fatal && performance.now() < startDeadline) await wait(50);
    if (!firstFrameAt) { out.reason = out.fatal ? "player-error" : "timeout"; await cleanup(); return out; }

    // Play until the buffer ahead is within the frontier bound: the player
    // is near the made frontier, so a dead job leaves it nothing to play.
    const frontierDeadline = performance.now() + job.frontierWaitMs;
    const settled = performance.now() + job.settleMs;
    let near = false;
    out.minAheadMs = Infinity;
    while (!out.fatal && performance.now() < frontierDeadline) {
      if (performance.now() < settled || openStall || film.paused) { await wait(20); continue; }
      const ranges = film.buffered;
      let ahead = 0;
      for (let index = 0; index < ranges.length; index++) {
        if (ranges.start(index) <= film.currentTime && film.currentTime <= ranges.end(index)) ahead = ranges.end(index) - film.currentTime;
      }
      out.minAheadMs = Math.min(out.minAheadMs, Math.round(ahead * 1000));
      if (ahead * 1000 <= job.frontierMs) { near = true; break; }
      await wait(20);
    }
    if (out.minAheadMs === Infinity) out.minAheadMs = -1;
    if (!near) { out.reason = out.fatal ? "player-error" : "frontier-not-reached"; await cleanup(); return out; }

    const killed = new Promise((resolve) => { window.__pilotKilled = resolve; });
    window.__pilotState = { phase: "ready", playbackId: playback.id };
    out.killAt = await killed;
    if (!out.killAt) { await cleanup(); return out; }

    // Watch from the kill: the first stall after it, and the frame that
    // ends it, inside the resume window.
    const until = out.killAt + job.resumeWaitMs;
    const afterKill = () => out.stalls.find((each) => each.startAt >= out.killAt);
    while (!out.fatal && clock(performance.now()) < until) {
      const stall = afterKill();
      if (stall && stall.resumeAt) break;
      await wait(50);
    }
    const stall = afterKill();
    if (stall && stall.resumeAt) {
      out.audioAtStall = audioBytes();
      out.audioLanguages = stall.audio || [];
      // The cue active at the resumed frame: the one whose span covers that
      // frame's own media time (not the element's time now, which has moved
      // on), from the subtitle as the server sends it after the takeover. It
      // must be the cue the subtitle carried before the kill for that time.
      if (subtitleSent) {
        const cuesAfter = await fetchCues(subtitleSent.link, 8);
        const at = mediaVersionMs(stall.resumeMedia);
        const covering = (cues) => cues.find((cue) => cueVersionMs(cue.startMs) <= at && at < cueVersionMs(cue.endMs));
        const shown = covering(cuesAfter);
        if (shown) {
          const before = covering(cuesBefore);
          out.cueText = shown.text;
          out.cueCovers = true;
          out.cueMatches = Boolean(before && before.startMs === shown.startMs && before.text === shown.text);
        }
      }
      // Up to 3 s for decoded sound to grow past what it was at the resume.
      for (let waited = 0; waited < 3000 && audioBytes() <= out.audioAtStall; waited += 100) await wait(100);
      out.audioAfter = audioBytes();
      out.audioMeasured = out.audioAtStall >= 0;
    }
    await cleanup();
    return out;
  } catch (error) {
    await cleanup().catch(() => {});
    out.reason = out.reason || "player-error";
    return out;
  }
};
`

// recoverDriverScript is the Node side of one trial: it announces the page
// once it is near the frontier, hands the page the kill time the runner
// wrote into the signal file, and prints the timeline as one JSON line.
const recoverDriverScript = `
import { createRequire } from "node:module";
import { readFileSync, existsSync } from "node:fs";
import { pathToFileURL } from "node:url";
import path from "node:path";

const config = JSON.parse(readFileSync(process.argv[2], "utf8"));
const requireFrom = createRequire(pathToFileURL(path.join(config.browserDir, "package.json")));
const { chromium } = requireFrom("playwright-core");
// AudioVideoTracks makes the media element list the stream's sound tracks
// with their languages, so the page can name the one that plays.
const browser = await chromium.launch({ args: ["--no-sandbox", "--disable-dev-shm-usage", "--autoplay-policy=no-user-gesture-required", "--enable-blink-features=AudioVideoTracks"] });
let outcome = { id: config.job.id, reason: "timeout" };
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true });
  const page = await context.newPage();
  await page.goto(config.front + "/", { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => typeof window.pilotRecover === "function", null, { timeout: 15000 });
  let settled = null;
  const trial = page.evaluate((asked) => window.pilotRecover(asked), config.job)
    .then((value) => { settled = value; })
    .catch(() => { settled = { id: config.job.id, reason: "player-error" }; });
  let announced = false;
  let handed = false;
  const deadline = Date.now() + config.boundMs;
  while (!settled && Date.now() < deadline) {
    if (!announced) {
      const state = await page.evaluate(() => window.__pilotState).catch(() => null);
      if (state && state.phase === "ready") {
        announced = true;
        process.stdout.write(JSON.stringify({ event: "ready", id: config.job.id, playbackId: state.playbackId }) + "\n");
      }
    }
    if (announced && !handed && existsSync(config.signalFile)) {
      const killAt = Number(readFileSync(config.signalFile, "utf8").trim()) || 0;
      handed = true;
      await page.evaluate((at) => window.__pilotKilled && window.__pilotKilled(at), killAt).catch(() => {});
    }
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
  await trial.catch(() => {});
  if (settled) outcome = { id: config.job.id, ...settled };
  await context.close();
} catch (error) {
  outcome = { id: config.job.id, reason: "player-error" };
}
process.stdout.write(JSON.stringify(outcome) + "\n");
await browser.close();
`

// recover runs one trial: it starts the page, waits for its ready line,
// calls kill with the playback's id, writes the kill's wall-clock time
// (epoch ms, 0 when nothing was killed) for the page, and reads the
// timeline. kill returns when it issued the kill and "" when the holder
// died, else a pilot reason; the page is answered either way, so a failed
// kill never leaves a playback hanging.
func (ref *player) recover(ctx context.Context, job recoverJob, kill func(playbackID string) (time.Time, string)) (recoverOutcome, string, string, error) {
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
	signalPath := filepath.Join(dir, "killed")

	bound := time.Duration(job.TimeoutMs+job.SettleMs+job.FrontierWaitMs+job.ResumeWaitMs)*time.Millisecond + 2*time.Minute
	runCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	configBody, err := json.Marshal(map[string]any{
		"front": front.URL, "browserDir": ref.browserDir, "job": job, "signalFile": signalPath, "boundMs": bound.Milliseconds(),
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
		return recoverOutcome{ID: job.ID, Reason: "player-error"}, stderrTail.String(), "", nil
	}

	killReason := ""
	answered := false
	outcome := recoverOutcome{ID: job.ID, Reason: "timeout"}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var ready recoverReady
		if json.Unmarshal(line, &ready) == nil && ready.Event == "ready" && ready.PlaybackID != "" {
			if !answered {
				killAt, reason := kill(ready.PlaybackID)
				killReason = reason
				stamp := int64(0)
				if reason == "" {
					stamp = killAt.UnixMilli()
				}
				// Written whole, then renamed, so the driver never reads half.
				partial := signalPath + ".part"
				_ = os.WriteFile(partial, []byte(strconv.FormatInt(stamp, 10)), 0o600)
				_ = os.Rename(partial, signalPath)
				answered = true
			}
			continue
		}
		var parsed recoverOutcome
		if json.Unmarshal(line, &parsed) == nil && parsed.ID == job.ID {
			outcome = parsed
		}
	}
	_ = command.Wait()
	return outcome, stderrTail.String(), killReason, nil
}
