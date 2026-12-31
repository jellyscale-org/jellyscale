// The recovery trial's player: one HLS playback of a forced re-encode with
// the sound and subtitle picked. It plays until its buffer ahead is at most
// the frontier bound — the player is close to what the job has made, so a
// dead job must be made again before it can go on — and then announces its
// playback id for the kill. The runner stamps the moment it issues the kill
// and hands it to the page, which keeps a timeline on the same wall clock:
// every stall after the first frame (from waiting to playing), and every
// frame presented from the announcement on, with its media time, the
// element's time, the decoded audio and the enabled sound tracks then, and
// the subtitle's cues before and after the kill. The before-cues are taken
// only once the chosen subtitle track is served, within a bounded wait. The
// runner, not the page, decides what the timeline means, including which
// frame ends a stall.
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
// ms): when the player started waiting, the media time of the last frame it
// presented and the end of the buffer then, and when it fired playing. The
// runner fills ResumeAt and ResumeMedia from the frame that ends the stall
// (resumeFrame).
type stallSpan struct {
	StartAt     float64 `json:"startAt"`
	StartMedia  float64 `json:"startMedia"`
	BufferedEnd float64 `json:"bufferedEnd"`
	PlayingAt   float64 `json:"playingAt"`
	ResumeAt    float64 `json:"-"`
	ResumeMedia float64 `json:"-"`
	Unmeasured  bool    `json:"-"` // No buffer end or frame step to judge new film by.
	Jumped      bool    `json:"-"` // The media time jumped or seeked after it.
}

// frameMark is one presented frame: when (epoch ms), its media time, the
// element's time, the decoded audio bytes (-1 where the browser does not
// count them) and the languages of the enabled sound tracks then.
type frameMark struct {
	At     float64  `json:"at"`
	Media  float64  `json:"media"`
	Time   float64  `json:"time"`
	Audio  float64  `json:"audio"`
	Tracks []string `json:"tracks"`
}

// cueSpan is one subtitle cue on the subtitle's own clock (ms).
type cueSpan struct {
	StartMs float64 `json:"startMs"`
	EndMs   float64 `json:"endMs"`
	Text    string  `json:"text"`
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
	Moves         int         `json:"moves"` // Times the player followed a stream move.
	Ended         bool        `json:"ended"`
	Frames        []frameMark `json:"frames"`
	// The subtitle's cues near the recorded frames, before the kill and as
	// served after it, and the offsets that put cue and media times on the
	// version's clock.
	CuesBefore []cueSpan `json:"cuesBefore"`
	CuesAfter  []cueSpan `json:"cuesAfter"`
	// CueBaselineReason is the page's reason when it could not collect a
	// before-kill baseline: "not-served" when the bounded wait for the
	// chosen subtitle track ran out, "no-subtitle-link" when Play offered
	// none. Empty when cuesBefore holds cues.
	CueBaselineReason string  `json:"cuesBeforeReason"`
	FileStartMs       float64 `json:"fileStartMs"`
	StreamStartMs     float64 `json:"streamStartMs"`
	// The rest the runner fills from the frame that ends the stall after the
	// kill (readResume). AudioLanguages are the languages of the sound tracks the media element
	// had enabled at the resumed frame (Chromium lists them with the
	// AudioVideoTracks feature, from the stream's own track headers).
	AudioLanguages []string `json:"-"`
	AudioMeasured  bool     `json:"-"`
	AudioAtStall   float64  `json:"-"`
	AudioAfter     float64  `json:"-"`
	CueText        string   `json:"-"`
	CueCovers      bool     `json:"-"`
	CueMatches     bool     `json:"-"`
	// CueUnmeasured is the not-measured reason when no before-kill baseline
	// was collected; an empty baseline is never read as a mismatch.
	CueUnmeasured string `json:"-"`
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
    file: {
      containers: ["mp4", "mkv"],
      choosesAudio: true,
      subtitlesByContainer: {
        mp4: ["subrip", "ass", "hdmv_pgs_subtitle"],
        mkv: ["subrip", "ass", "hdmv_pgs_subtitle"],
      },
    },
    subtitles: { externalText: ["webvtt"] },
    video: [{ codec: "h264", profiles: ["constrained-baseline", "baseline", "main", "high"], maxLevel: 52,
      maxWidth: 1920, maxHeight: 1080, maxFrameRate: 60, interlaced: false, ranges: ["sdr"], dolbyVisionProfiles: [] }],
    audio: [{ codec: "aac", maxChannels: 2 }],
  };
}

// playHls plays link in film through hls.js, doing what the contract asks
// of a player on 409 stream-moved: reload main.m3u8 and resume from the
// current position. hls.js retries no 4xx itself. Every other error reaches
// onError as hls.js gave it.
function playHls(film, link, onError, onMove) {
  let hls = null;
  const streamMoved = (data) => {
    if (!data.response || data.response.code !== 409) return false;
    const xhr = data.networkDetails;
    try {
      const body = xhr.responseType === "arraybuffer" ? new TextDecoder().decode(xhr.response) : xhr.responseText;
      return JSON.parse(body).reason === "stream-moved";
    } catch (error) {
      return false;
    }
  };
  const load = (at) => {
    // Position 0 keeps the playlist's own start.
    const current = new Hls(at > 0 ? { startPosition: at } : {});
    hls = current;
    current.on(Hls.Events.ERROR, (event, data) => {
      if (current !== hls || !data) return;
      if (!streamMoved(data)) { onError(data); return; }
      const resume = film.currentTime;
      current.destroy();
      onMove();
      load(resume);
      film.play().catch(() => {});
    });
    current.loadSource(link);
    current.attachMedia(film);
  };
  load(0);
  return { destroy: () => hls.destroy() };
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
  const out = { id: job.id, reason: "", stalls: [], frames: [], moves: 0, fatal: "", ended: false, killAt: 0, cuesBeforeReason: "" };
  let hls = null;
  let playback = null;
  let firstFrameAt = 0;
  let lastMedia = -1;
  let openStall = null;
  let lastPlayingAt = 0;
  let recording = false;
  let onFatal = () => {};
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
  // A cold in-file extraction may take far longer than a fixed handful of
  // retries: wait, bounded by the trial's own timeout, until the chosen
  // subtitle track actually serves cues, then take the before-kill baseline.
  const awaitBeforeCues = async (link, budgetMs) => {
    const deadline = performance.now() + budgetMs;
    while (performance.now() < deadline) {
      const cues = await fetchCues(link, 1);
      if (cues.length) return { cues, reason: "" };
    }
    return { cues: [], reason: "not-served" };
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
    // The baseline is taken only after the chosen track is served, and long
    // before the player announces readiness for the kill.
    const before = subtitleSent ? await awaitBeforeCues(subtitleSent.link, job.timeoutMs) : { cues: [], reason: "no-subtitle-link" };
    const cuesBefore = before.cues;
    out.cuesBeforeReason = before.reason;

    hls = playHls(film, playback.link,
      (data) => { if (data.fatal) { out.fatal = data.details || data.type || "fatal"; onFatal(); } },
      () => { out.moves++; });
    const bufferedEnd = () => {
      for (let index = 0; index < film.buffered.length; index++) {
        if (film.buffered.start(index) <= film.currentTime && film.currentTime <= film.buffered.end(index)) return film.buffered.end(index);
      }
      return -1;
    };
    film.addEventListener("waiting", () => {
      if (firstFrameAt && !openStall) {
        openStall = { startAt: clock(performance.now()), startMedia: lastMedia, bufferedEnd: bufferedEnd(), playingAt: 0 };
        out.stalls.push(openStall);
      }
    });
    film.addEventListener("playing", () => {
      lastPlayingAt = clock(performance.now());
      if (openStall) { openStall.playingAt = lastPlayingAt; openStall = null; }
    });
    film.addEventListener("ended", () => { out.ended = true; });
    const onFrame = (now, meta) => {
      if (!firstFrameAt) firstFrameAt = clock(now);
      if (recording && out.frames.length < 6000) {
        out.frames.push({ at: clock(now), media: meta.mediaTime, time: film.currentTime, audio: audioBytes(), tracks: enabledAudio() });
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
    recording = true;
    window.__pilotState = { phase: "ready", playbackId: playback.id };
    out.killAt = await killed;
    if (!out.killAt) { await cleanup(); return out; }

    // Watch from the kill on the player's own events, not by polling:
    // stop 4 s after it plays out of a stall that began after the kill with
    // no stall since (enough frames for the runner to find the frame that
    // ends the stall, and its 3 s of sound after), at the resume window's
    // end when it is not playing then, at a fatal error, and never later
    // than 4 s past the window. Capture stops there, before the cues are
    // fetched, so no later frame is recorded.
    const until = out.killAt + job.resumeWaitMs;
    const afterKill = () => out.stalls.find((each) => each.startAt >= out.killAt);
    await new Promise((resolve) => {
      let playingFor = null;
      const timers = [];
      const done = () => {
        recording = false;
        clearTimeout(playingFor);
        timers.forEach(clearTimeout);
        film.removeEventListener("playing", onPlaying);
        film.removeEventListener("waiting", onWaiting);
        onFatal = () => {};
        resolve();
      };
      const onPlaying = () => {
        if (!afterKill()) return;
        clearTimeout(playingFor);
        playingFor = setTimeout(done, 4000);
      };
      const onWaiting = () => { clearTimeout(playingFor); playingFor = null; };
      film.addEventListener("playing", onPlaying);
      film.addEventListener("waiting", onWaiting);
      onFatal = done;
      const left = Math.max(0, until - clock(performance.now()));
      timers.push(setTimeout(() => { if (!playingFor) done(); }, left));
      timers.push(setTimeout(done, left + 4000));
      if (out.fatal) done();
    });
    // The cues near the recorded frames, before the kill and as served
    // after it: the runner judges the one covering the resumed frame.
    const media = out.frames.map((each) => each.media);
    const low = mediaVersionMs(Math.min(...media));
    const high = mediaVersionMs(Math.max(...media));
    const nearFrames = (cues) => cues.filter((cue) => cueVersionMs(cue.startMs) <= high && cueVersionMs(cue.endMs) > low);
    out.fileStartMs = playback.fileStartMs || 0;
    out.streamStartMs = playback.streamStartMs || 0;
    out.cuesBefore = nearFrames(cuesBefore);
    out.cuesAfter = afterKill() && subtitleSent ? nearFrames(await fetchCues(subtitleSent.link, 8)) : [];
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
func recoverPlayback(ref *player, ctx context.Context, job recoverJob, kill func(playbackID string) (time.Time, string)) (recoverOutcome, string, string, error) {
	page, err := pageHTML(ref)
	if err != nil {
		return recoverOutcome{}, "", "", err
	}
	front, err := ref.Front(page)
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
		"front": front.URL, "browserDir": ref.BrowserDir, "job": job, "signalFile": signalPath, "boundMs": bound.Milliseconds(),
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
	command.Stderr = &tailWriter{Destination: &stderrTail, Keep: 8192}
	if err := command.Start(); err != nil {
		return recoverOutcome{ID: job.ID, Reason: "player-error"}, stderrTail.String(), "", nil
	}

	killReason := ""
	answered := false
	outcome := recoverOutcome{ID: job.ID, Reason: "timeout"}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // The frames make a long line.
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
