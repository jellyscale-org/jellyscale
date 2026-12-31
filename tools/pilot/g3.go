// The recovery gate: a forced re-encode, its sound and subtitle picked,
// plays until the player is near what its job has made; then the runner
// kills the worker holding that job — by pid against a devserver on this
// host (--kill-mode devserver), or by the operator's --kill-command against
// a deployment (--kill-mode command) — and reads the outcome against the
// log. A trial is a recovery sample only when the log shows the killed
// worker held the playback's running re-encode, the player stalled after
// the kill, another worker started the playback's job (often under a new
// job id) for the same spec, and a frame was presented past the stall; its
// time is from the moment the kill was issued to that frame. A trial the
// buffer covered, one that never got near the frontier, and the cases that
// cannot recover — no spare worker, a source no worker can make — are
// reported apart, never as samples and never as failures. Everything else
// that went wrong is a failure, and any failure, any sample over 10 s or
// fewer than ten samples keeps the gate from passing.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"jellyscale/internal/library"
)

const (
	recoveryGate     = 10 * time.Second
	recoveryRequired = 10 // Valid trials the gate needs.
	settleMs         = 0  // Judged from the first frame: a job just begun has made least.
	maxDriftMs       = 1000
)

// recoveryPicks chooses the first ready version of the recovery film that
// holds both picks the trials need: a sound track whose language no other
// sound track of the version shares, so the player can tell it was the one
// played, and a text subtitle inside the file. It returns that language too.
func recoveryPicks(ctx context.Context, api *client, token, titleID string) (versionID, audioID, audioLanguage, subtitleID string, err error) {
	versions, err := api.TitleTracks(ctx, token, titleID)
	if err != nil {
		return "", "", "", "", err
	}
	for _, version := range versions {
		if version.State != "" && version.State != "ready" {
			continue
		}
		audio, subtitle, pickErr := pickTracks(version)
		if pickErr != nil {
			continue
		}
		if language := uniqueLanguage(version, audio); language != "" {
			return version.ID, audio, language, subtitle, nil
		}
	}
	return "", "", "", "", fmt.Errorf("the recovery film has no ready version with a text subtitle inside it and a sound track to pick whose language no other sound track shares")
}

// uniqueLanguage is the picked sound track's language, normalized, when no
// other sound track of the version has it; "" otherwise.
func uniqueLanguage(version titleVersion, audioID string) string {
	picked := ""
	for _, track := range version.Tracks {
		if track.ID == audioID {
			picked = library.NormalizeLanguage(track.Language)
		}
	}
	for _, track := range version.Tracks {
		if track.Kind == "audio" && track.ID != audioID && library.NormalizeLanguage(track.Language) == picked {
			return ""
		}
	}
	return picked
}

// playsPicked says whether the player's enabled sound, as the media element
// lists it at the resume, is exactly one track in the picked language.
func playsPicked(enabled []string, language string) bool {
	return language != "" && len(enabled) == 1 && library.NormalizeLanguage(enabled[0]) == language
}

// trialFacts is what the runner knows of one trial beside the page's
// timeline: the picks, the job it killed and when, and the log after.
type trialFacts struct {
	AudioID, SubtitleID string
	AudioLanguage       string // The picked sound's language, normalized.
	SubtitleCue         string
	Workers             int
	Killed              jobHolder
	Takeover            jobHolder
	// TakeoverUnproven is a start after the kill that its own time does not
	// place between the kill and the resumed frame.
	TakeoverUnproven bool
	FilmFailed       bool
}

// trialResult is where one trial lands: a sample (with its time), a
// failure, or a case reported apart, each with its reason.
type trialResult struct {
	Kind    string // "sample", "fail" or "apart".
	Reason  string
	Ms      int64
	DriftMs int64
}

// classifyRecovery reads one trial. killReason is the runner's own reason
// when it killed nothing.
func classifyRecovery(out recoverOutcome, killReason string, facts trialFacts) trialResult {
	fail := func(reason string) trialResult { return trialResult{Kind: "fail", Reason: reason} }
	apart := func(reason string) trialResult { return trialResult{Kind: "apart", Reason: reason} }
	switch {
	case out.Reason == "frontier-not-reached":
		return apart("frontier-not-reached")
	case out.Reason != "":
		return fail(out.Reason)
	case out.PictureSent != "re-encoded":
		return fail("not-a-reencode")
	case killReason != "":
		return fail(killReason)
	case out.Moves > 0:
		// Another stream's picture, and the reload leaves no buffer to judge
		// the resume by.
		return fail("stream-moved")
	}
	for _, stall := range out.Stalls {
		if stall.StartAt < out.KillAt && (stall.PlayingAt == 0 || stall.PlayingAt > out.KillAt) {
			return apart("stalled-before-kill")
		}
	}
	stall := stallAfterKill(out)
	switch {
	case stall == nil:
		// Played through, or to the end: the buffer covered the kill, and
		// no takeover was timed.
		return apart("buffer-covered")
	case stall.Unmeasured:
		// No buffer end or frame step to tell new film from held film by.
		return apart("stall-unmeasured")
	case stall.Jumped:
		return fail("seek-or-jump")
	case stall.ResumeAt == 0 && facts.Workers < 2:
		return apart("no-spare-capacity")
	case stall.ResumeAt == 0 && facts.FilmFailed:
		return apart("source-unreachable")
	case stall.ResumeAt == 0:
		return fail("no-resume")
	case !facts.Takeover.Found && facts.TakeoverUnproven:
		return fail("takeover-unproven")
	case !facts.Takeover.Found:
		// Resumed with no job started after the kill: the player never
		// needed what the killed job was making, so nothing was recovered.
		return apart("kill-not-needed")
	case facts.Takeover.Copy:
		return fail("not-a-reencode")
	}
	drift := int64(abs((stall.ResumeMedia - stall.StartMedia) * 1000))
	switch {
	case drift > maxDriftMs:
		return trialResult{Kind: "fail", Reason: "position-drift", DriftMs: drift}
	case out.SelectedAudio != facts.AudioID || facts.Takeover.Spec != facts.Killed.Spec || !playsPicked(out.AudioLanguages, facts.AudioLanguage):
		return fail("audio-mismatch")
	case !out.AudioMeasured || out.AudioAfter <= out.AudioAtStall:
		return fail("audio-not-playing")
	case out.CueUnmeasured != "":
		return apart(out.CueUnmeasured)
	case out.SelectedSub != facts.SubtitleID || !out.CueCovers:
		return fail("subtitle-mismatch")
	case !out.CueMatches:
		return fail("subtitle-mismatch")
	case facts.SubtitleCue != "" && !strings.Contains(out.CueText, facts.SubtitleCue):
		return fail("subtitle-mismatch")
	}
	return trialResult{Kind: "sample", Ms: int64(stall.ResumeAt - out.KillAt), DriftMs: drift}
}

// The pace a resumed frame must be followed at, and the most one frame may
// move the media time.
const (
	resumeRun = 3 // Frames that must follow the resumed one.
	// minPace is the least media advance per unit of wall time over the
	// resumed frame and the resumeRun after it, judged as one window so one
	// slow callback as playback restarts does not reject a real recovery,
	// while a stall a frame or two after it does.
	minPace = 0.25
	// maxStepMultiple is the most media time, in frame steps, one frame may
	// move it by either way: farther is a seek or a jump, not playback.
	maxStepMultiple = 4
)

// frameStep is the median media advance between the frames presented
// before at (epoch ms): the film's frame step as the player played it before
// the stall. 0 when fewer than two frames were recorded before it.
func frameStep(frames []frameMark, at float64) float64 {
	var steps []float64
	for index := 1; index < len(frames) && frames[index].At < at; index++ {
		if advance := frames[index].Media - frames[index-1].Media; advance > 0 {
			steps = append(steps, advance)
		}
	}
	if len(steps) == 0 {
		return 0
	}
	slices.Sort(steps)
	return steps[len(steps)/2]
}

// resumeFrame is the index of the frame that ends the stall, or -1, and
// whether the media time jumped. The resume is the first frame presented
// after the stall began, by deadline (epoch ms), that is new film — at or
// past the buffer's end when the player started waiting, never a frame of
// what it held — and that resumeRun frames follow at playback pace
// (paced). A frame moving the media time more than maxStepMultiple frame
// steps either way, from the frame before the candidate on, is a seek or a
// jump and ends the search. The caller rules out an unknown buffer end or
// frame step first.
func resumeFrame(stall stallSpan, frames []frameMark, deadline float64) (int, bool) {
	step := frameStep(frames, stall.StartAt)
	for index, frame := range frames {
		if frame.At < stall.StartAt || frame.Media < stall.BufferedEnd {
			continue
		}
		if frame.At > deadline || index == 0 || index+resumeRun >= len(frames) {
			return -1, false
		}
		for each := index; each <= index+resumeRun; each++ {
			if abs(frames[each].Media-frames[each-1].Media) > maxStepMultiple*step {
				return -1, true
			}
		}
		if paced(frames[index : index+resumeRun+1]) {
			return index, false
		}
	}
	return -1, false
}

// paced says whether run, a candidate and the resumeRun frames after it, is
// playback: the element's time advancing, and the media advancing at
// minPace of the wall time or more across the window as a whole, so one
// repeated frame or slow callback inside it does not reject it.
func paced(run []frameMark) bool {
	first, last := run[0], run[len(run)-1]
	wall := last.At - first.At
	return last.Time > first.Time && (wall <= 0 || (last.Media-first.Media)*1000 >= minPace*wall)
}

// baselineText is what a trial's own line says about its before-kill cues.
func baselineText(reason string) string {
	if reason == "" {
		return "measured"
	}
	return reason
}

// subtitleBaselineApart is the not-measured reason when no before-kill
// baseline was collected. The page says why it has none; without that, an
// empty set is still only unmeasured, never a mismatch.
func subtitleBaselineApart(reported string) string {
	if reported == "no-subtitle-link" || reported == "not-served" {
		return "subtitle-baseline-" + reported
	}
	return "subtitle-baseline-empty"
}

// readResume fills the stall after the kill from the frame that ends it:
// its time and media time, the sound tracks enabled and the audio decoded
// then and up to 3 s later, and the cue covering its media time after the
// takeover, matched against the cue before the kill. With no before-kill
// cues that comparison is not measured, never a mismatch.
//
// A stall with no buffer end or no frame step before it cannot tell new
// film from held film, so it is marked unmeasured and never resumes; a
// seek or a jump after it is marked too. window is the resume window: a
// frame presented after the kill plus window never ends the stall.
func readResume(out *recoverOutcome, window time.Duration) {
	if len(out.CuesBefore) == 0 {
		out.CueUnmeasured = subtitleBaselineApart(out.CueBaselineReason)
	}
	stall := stallAfterKill(*out)
	if stall == nil {
		return
	}
	if stall.BufferedEnd < 0 || frameStep(out.Frames, stall.StartAt) == 0 {
		stall.Unmeasured = true
		return
	}
	index, jumped := resumeFrame(*stall, out.Frames, out.KillAt+float64(window.Milliseconds()))
	stall.Jumped = jumped
	if index < 0 {
		return
	}
	resumed := out.Frames[index]
	stall.ResumeAt, stall.ResumeMedia = resumed.At, resumed.Media
	out.AudioLanguages = resumed.Tracks
	out.AudioAtStall, out.AudioAfter = resumed.Audio, resumed.Audio
	out.AudioMeasured = resumed.Audio >= 0
	for _, frame := range out.Frames[index:] {
		if frame.At <= resumed.At+3000 {
			out.AudioAfter = max(out.AudioAfter, frame.Audio)
		}
	}
	at := out.StreamStartMs + resumed.Media*1000
	covering := func(cues []cueSpan) *cueSpan {
		for index := range cues {
			if out.FileStartMs+cues[index].StartMs <= at && at < out.FileStartMs+cues[index].EndMs {
				return &cues[index]
			}
		}
		return nil
	}
	if shown := covering(out.CuesAfter); shown != nil {
		before := covering(out.CuesBefore)
		out.CueText, out.CueCovers = shown.Text, true
		out.CueMatches = before != nil && before.StartMs == shown.StartMs && before.Text == shown.Text
	}
}

// stallAfterKill is the first stall that began at or after the kill, or nil.
func stallAfterKill(out recoverOutcome) *stallSpan {
	for index := range out.Stalls {
		if out.Stalls[index].StartAt >= out.KillAt {
			return &out.Stalls[index]
		}
	}
	return nil
}

// epochTime is a page timestamp (epoch ms, fractional) as a time.
func epochTime(epochMs float64) time.Time {
	return time.UnixMicro(int64(epochMs * 1000))
}

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

// recoveryVerdict is the gate's own rule, not a percentile: every failure
// counts against it, every sample must be within the gate, and it needs
// recoveryRequired samples. One fast trial hides nothing.
func recoveryVerdict(samples []time.Duration, failures int) string {
	slow := false
	for _, sample := range samples {
		slow = slow || sample > recoveryGate
	}
	switch {
	case failures > 0 || slow:
		return "miss"
	case len(samples) < recoveryRequired:
		return "insufficient"
	default:
		return "pass"
	}
}

// rigVerdict judges the runner, not the deployment, under the slow-worker
// rig: validated when it timed at least one real takeover and nothing
// failed, and never pass or miss.
func rigVerdict(samples, failures int) string {
	if samples > 0 && failures == 0 {
		return "rig-validated"
	}
	return "rig-failed"
}

// runRecoveryGate runs the trials, each from its own place in the film so
// each finds film no earlier trial made, and strikes their row.
func runRecoveryGate(ctx context.Context, ref *player, set runOptions, token, titleID, versionID, audioID, audioLanguage, subtitleID string) (gateRow, []string, error) {
	gate := newGate("g3-recovery", "G3 worker recovery (kill issued to resumed frame)", millis(recoveryGate.Milliseconds()))
	var scanTexts []string
	var maxDrift int64
	moves := 0
	for trial := 0; trial < set.RecoveryTrials; trial++ {
		job := recoverJob{
			ID: fmt.Sprintf("g3-%d", trial), TitleID: titleID, VersionID: versionID, Token: token,
			AudioTrackID: audioID, SubtitleTrackID: subtitleID,
			StartMs:  (set.RecoveryStart + time.Duration(trial)*set.RecoverySpacing).Milliseconds(),
			SettleMs: settleMs, FrontierMs: set.Frontier.Milliseconds(), FrontierWaitMs: set.FrontierWait.Milliseconds(),
			ResumeWaitMs: set.RecoveryWait.Milliseconds(), TimeoutMs: startTimeoutMs(ref.Timeout),
		}
		var killed jobHolder
		var killAt time.Time
		from := 0
		kill := func(playbackID string) (time.Time, string) {
			var reason string
			killed, from, killAt, reason = killHolder(ctx, set, playbackID)
			return killAt, reason
		}
		out, tail, killReason, err := recoverPlayback(ref, ctx, job, kill)
		scanTexts = append(scanTexts, tail)
		if err != nil {
			return gate.row(), scanTexts, err
		}
		readResume(&out, set.RecoveryWait)
		if out.Reason == "film-too-short" {
			// A set-up error, never a failure of the deployment.
			return gate.row(), scanTexts, fmt.Errorf("the recovery film ends before trial %d's start at %v plus a minute: make it longer (pilot fixtures -long) or lower --recovery-trials, --recovery-start or --recovery-spacing", trial, set.RecoveryStart+time.Duration(trial)*set.RecoverySpacing)
		}
		facts := trialFacts{AudioID: audioID, AudioLanguage: audioLanguage, SubtitleID: subtitleID, SubtitleCue: set.SubtitleCue, Workers: set.Workers, Killed: killed}
		if killed.Found {
			text, err := readLogs(set.Logs)
			if err != nil {
				return gate.row(), scanTexts, fmt.Errorf("reading the log after a kill: %w", err)
			}
			records := parseLogText(text)
			if stall := stallAfterKill(out); stall != nil && stall.ResumeAt > 0 {
				facts.Takeover, facts.TakeoverUnproven = takeover(records, from, out.PlaybackID, killed, killAt, epochTime(stall.ResumeAt))
			}
			facts.FilmFailed = filmFailed(records, from, out.PlaybackID)
			if set.KillMode == "devserver" && killReason == "" {
				if err := awaitRespawn(ctx, set, killed.Label, killed.Proc); err != nil {
					return gate.row(), scanTexts, err
				}
			}
		}
		result := classifyRecovery(out, killReason, facts)
		moves += out.Moves
		maxDrift = max(maxDrift, result.DriftMs)
		switch result.Kind {
		case "sample":
			gate.ok(time.Duration(result.Ms) * time.Millisecond)
		case "apart":
			gate.apart(result.Reason)
		default:
			gate.fail(result.Reason)
		}
		stalledMs, resumedMs, takenMs := int64(-1), int64(-1), int64(-1)
		var passed []string // Frames past the stalled position that did not end the stall, ms after waiting.
		if stall := stallAfterKill(out); stall != nil {
			stalledMs = int64(stall.StartAt - out.KillAt)
			if stall.ResumeAt > 0 {
				resumedMs = int64(stall.ResumeAt - out.KillAt)
			}
			for _, frame := range out.Frames {
				if frame.At >= stall.StartAt && frame.Media > stall.StartMedia+0.001 && (stall.ResumeAt == 0 || frame.At < stall.ResumeAt) {
					passed = append(passed, fmt.Sprintf("+%.0fms at %.3fs", frame.At-stall.StartAt, frame.Media))
				}
			}
			fmt.Printf("g3 trial %d: stalled at media %.3fs, buffer to %.3fs, resumed at media %.3fs; frames not counted as the resume %v\n", trial, stall.StartMedia, stall.BufferedEnd, stall.ResumeMedia, passed)
		}
		if facts.Takeover.Found {
			takenMs = facts.Takeover.Time.Sub(killAt).Milliseconds()
		}
		fmt.Printf("g3 trial %d: kill issued %s; after it, stalled %+dms, takeover started %+dms, frame resumed %+dms\n",
			trial, killAt.UTC().Format("15:04:05.000"), stalledMs, takenMs, resumedMs)
		fmt.Printf("g3 trial %d: %s %s %dms (drift %dms; least buffer ahead before the kill %.0fms; stalls %d; stream moves %d; cue at the resumed frame %t, matching %t, baseline %s; sound enabled %v, picked %s, decoding %t; takeover job %s, unproven %t)\n",
			trial, result.Kind, result.Reason, result.Ms, result.DriftMs, out.MinAheadMs, len(out.Stalls), out.Moves,
			out.CueCovers, out.CueMatches, baselineText(out.CueUnmeasured), out.AudioLanguages, audioLanguage,
			out.AudioMeasured && out.AudioAfter > out.AudioAtStall, facts.Takeover.JobID, facts.TakeoverUnproven)
	}
	gate.detail = fmt.Sprintf("kill mode %s; workers declared %d, cpu per worker %s; valid trials %d of %d required; stream moves %d; largest drift at resume %d ms; frontier within %v; resume window %v",
		set.KillMode, set.Workers, set.WorkerCPU, len(gate.samples), recoveryRequired, moves, maxDrift, set.Frontier, set.RecoveryWait)
	row := gate.row()
	failures := 0
	for _, each := range row.Failed {
		failures += each.Count
	}
	row.Verdict = recoveryVerdict(gate.samples, failures)
	switch {
	case set.Rig:
		row.Evidence = rigLabel
		row.Verdict = rigVerdict(len(gate.samples), failures)
	default:
		var note string
		if row.Verdict, note = deploymentVerdict(set, row.Verdict); note != "" {
			row.Detail += "; " + note
		}
	}
	return row, scanTexts, nil
}

// killHolder finds the worker holding playbackID's running job in the log
// and kills it: the devserver process by pid, or through the operator's
// command. It returns the holder, how many log records preceded the kill,
// the moment the kill was issued, and "" when it was, else a pilot reason.
func killHolder(ctx context.Context, set runOptions, playbackID string) (jobHolder, int, time.Time, string) {
	var holder jobHolder
	var text string
	var records []logRecord
	deadline := time.Now().Add(30 * time.Second)
	for {
		body, err := readLogs(set.Logs)
		if err != nil {
			return holder, 0, time.Time{}, "holder-not-found"
		}
		text, records = body, parseLogText(body)
		holder = currentHolder(records, playbackID)
		if holder.Found && (set.KillMode == "command" || liveHolder(text, holder)) {
			break
		}
		if time.Now().After(deadline) {
			return holder, 0, time.Time{}, "holder-not-found"
		}
		select {
		case <-ctx.Done():
			return holder, 0, time.Time{}, "holder-not-found"
		case <-time.After(200 * time.Millisecond):
		}
	}
	if holder.Copy {
		return holder, 0, time.Time{}, "not-a-reencode"
	}
	from := len(records)

	if set.KillMode == "command" {
		at := time.Now()
		if err := runKillCommand(ctx, set.KillCommand, holder, playbackID); err != nil {
			return holder, from, at, "kill-failed"
		}
		return holder, from, at, ""
	}

	// Read just before the kill: the worker must still be the process
	// devserver started under that label, never a later one with its pid.
	entries, err := readProc()
	if err != nil {
		return holder, from, time.Time{}, "kill-failed"
	}
	worker := workerProcess(entries, holder.Proc)
	if worker == 0 {
		return holder, from, time.Time{}, "holder-not-found"
	}
	at := time.Now()
	if err := killTree(entries, worker); err != nil {
		return holder, from, at, "kill-failed"
	}
	return holder, from, at, ""
}

// liveHolder says whether the process that logged the holder's start is
// still the one devserver last started under its label: a start logged by a
// worker since respawned names a process that is gone, and its label now
// names another.
func liveHolder(text string, holder jobHolder) bool {
	return holder.Label != "" && holder.Proc.PID != 0 && workerPIDs(text)[holder.Label] == holder.Proc
}

// awaitRespawn waits for devserver to start the killed worker again and for
// it to say it is ready, so the next trial has two workers again.
func awaitRespawn(ctx context.Context, set runOptions, label string, old startedProcess) error {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		text, err := readLogs(set.Logs)
		if err != nil {
			return err
		}
		if now, found := workerPIDs(text)[label]; found && now != old {
			at := strings.LastIndex(text, fmt.Sprintf("%s pid=%d", label, now.PID))
			for _, line := range strings.Split(text[at:], "\n") {
				if strings.HasPrefix(line, label+" ") && strings.Contains(line, "| Ready: ") {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("devserver did not start %s again within 2 minutes of the kill", label)
}

// killCommandText fills the operator command's placeholders. {pod} receives
// the worker id the claim record named: which pod that is in the deployment
// is the operator script's own knowledge, as is deleting it.
func killCommandText(command string, holder jobHolder, playbackID string) string {
	replacer := strings.NewReplacer(
		"{worker}", holder.Worker,
		"{pod}", holder.Worker,
		"{job}", holder.JobID,
		"{playback}", playbackID,
	)
	return replacer.Replace(command)
}

// runKillCommand runs the operator's command through the shell, with the
// holder's ids in its environment as well as its placeholders: PILOT_WORKER
// (also WORKER), PILOT_JOB, PILOT_PLAYBACK. Its output is never kept — a
// command that echoes a link must not reach a result.
func runKillCommand(ctx context.Context, command string, holder jobHolder, playbackID string) error {
	bounded, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	run := exec.CommandContext(bounded, "sh", "-c", killCommandText(command, holder, playbackID))
	run.Env = append(os.Environ(),
		"PILOT_WORKER="+holder.Worker, "WORKER="+holder.Worker,
		"PILOT_JOB="+holder.JobID,
		"PILOT_PLAYBACK="+playbackID, "PLAYBACK="+playbackID,
	)
	return run.Run()
}
