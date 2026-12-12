// The recovery gate: a playback whose sound and subtitle are picked plays
// while the runner kills the worker holding its conversion job — by pid
// against a disposable server on this host (the label in the started
// record, the pid devserver printed for it), or by the operator's own
// --kill-command against a deployment, given the worker the log's started
// record names. What is measured is the kill to the next presented frame
// without a reload, against 10 s, with the place, the picked sound and the
// picked subtitle's cue confirmed after. A trial the buffer covered — no
// stall inside the observation window — measures its first frame after
// the kill and says so in the detail; a trial with no spare worker to take
// the job, or whose job then fails, is counted in its own bucket and never
// as a time.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// settleMs is how long a trial's playback plays steadily before the kill:
// long enough that its job is claimed and its buffer built, short enough
// that a short film is still playing when the worker holding it dies.
const settleMs = 3000

// recoveryPicks chooses the first ready version of the recovery film that
// holds both picks the trials need: every sound track it holds and its
// first text subtitle inside the file. Trials rotate through the sound
// tracks, because the first trial's conversion makes that picked sound's
// delivery: the next trial on the same pick would find no job to kill,
// where another sound's conversion is still to make.
func recoveryPicks(ctx context.Context, api *client, token, titleID string) (audioIDs []string, subtitleID string, err error) {
	versions, err := api.titleTracks(ctx, token, titleID)
	if err != nil {
		return nil, "", err
	}
	for _, version := range versions {
		if version.State != "" && version.State != "ready" {
			continue
		}
		if _, subtitle, pickErr := pickTracks(version); pickErr == nil {
			for _, track := range version.Tracks {
				if track.Kind == "audio" {
					audioIDs = append(audioIDs, track.ID)
				}
			}
			return audioIDs, subtitle, nil
		}
	}
	return nil, "", fmt.Errorf("the recovery film has no ready version with both a sound track and a text subtitle inside it to pick")
}

// runRecoveryGate runs the trials and strikes their row. Each trial picks
// the next of the film's sound tracks in turn (see recoveryPicks).
func runRecoveryGate(ctx context.Context, ref *player, set runOptions, token, titleID string, audioIDs []string, subtitleID string) (gateRow, []string, error) {
	gate := newGate("g3-recovery", "G3 worker recovery (kill to resumed frame)", millis(10000))
	var scanTexts []string
	noStall := 0
	mode := "pid"
	if set.KillCommand != "" {
		mode = "kill-command"
	}
	for trial := 0; trial < set.RecoveryTrials; trial++ {
		audioID := audioIDs[trial%len(audioIDs)]
		var holder jobHolder
		job := recoverJob{
			ID: fmt.Sprintf("g3-%d", trial), TitleID: titleID, Token: token,
			AudioTrackID: audioID, SubtitleTrackID: subtitleID, StartMs: 0,
			SettleMs: settleMs, ResumeWaitMs: set.RecoveryWait.Milliseconds(),
			TimeoutMs: startTimeoutMs(ref.timeout),
		}
		kill := func(playbackID string) string {
			found, reason := killHolder(ctx, set, playbackID)
			holder = found
			return reason
		}
		outcome, tail, killReason, err := ref.recover(ctx, job, kill)
		scanTexts = append(scanTexts, tail)
		if err != nil {
			return gate.row(), scanTexts, err
		}
		if killReason != "" {
			gate.fail(killReason)
			continue
		}
		reason, recovered, stalledFree := classifyRecovery(set, outcome, holder, audioID, subtitleID)
		if reason != "" {
			gate.fail(reason)
			continue
		}
		if stalledFree {
			noStall++
		}
		gate.ok(time.Duration(recovered) * time.Millisecond)
	}
	gate.detail = fmt.Sprintf("mode %s; workers declared %d; cpu per worker %s; no-stall %d of %d ok (buffer covered the kill inside the %v observation window); settle %v",
		mode, set.Workers, set.WorkerCPU, noStall, len(gate.samples), set.RecoveryWait, time.Duration(settleMs)*time.Millisecond)
	return gate.row(), scanTexts, nil
}

// classifyRecovery reads one finished trial: "" with its recovered time
// when the playback resumed with its place, sound and subtitle confirmed,
// else the bucket it belongs in. A playback that never resumed is read
// against the log: no other worker took its job (no spare capacity), the
// job then failed (the source could not be made again), or it simply did
// not resume inside the window.
func classifyRecovery(set runOptions, outcome recoverOutcome, holder jobHolder, audioID, subtitleID string) (string, int64, bool) {
	if outcome.Reason == "not-hls" || outcome.Delivery == "file" {
		return "not-hls", 0, false
	}
	if strings.HasPrefix(outcome.Reason, "play-refused-") {
		return outcome.Reason, 0, false
	}
	if !outcome.Resumed {
		if holder.JobID == 0 {
			// The trial never reached a queued job (no kill happened):
			// its own reason stands, in no bucket above.
			if outcome.Reason == "" {
				return "player-error", 0, false
			}
			return outcome.Reason, 0, false
		}
		text, err := readLogs(set.Logs)
		if err != nil {
			return "holder-not-found", 0, false
		}
		records := parseLogText(text)
		if takeoverWorker(records, holder.JobID, holder.Worker) == "" {
			return "no-spare-capacity", 0, false
		}
		if jobFailedInLog(records, holder.JobID) {
			return "source-unreachable", 0, false
		}
		return "no-resume", 0, false
	}
	if outcome.Delivery != "" && outcome.Delivery != "hls" {
		return "not-hls", 0, false
	}
	if outcome.DriftMs > 1000 {
		return "position-drift", 0, false
	}
	if outcome.SelectedAudio != audioID {
		return "audio-mismatch", 0, false
	}
	if outcome.SelectedSub != subtitleID {
		return "subtitle-mismatch", 0, false
	}
	if set.SubtitleCue != "" && !strings.Contains(outcome.CueText, set.SubtitleCue) {
		return "subtitle-mismatch", 0, false
	}
	if !outcome.CueCovers || !outcome.CueMatches {
		return "subtitle-mismatch", 0, false
	}
	return "", outcome.RecoveredMs, outcome.NoStall
}

// killHolder finds the worker holding playbackID's job in the operator log
// and kills it: by pid in disposable mode, by the operator's command in a
// deployment. "" means the holder died; anything else is a pilot reason.
func killHolder(ctx context.Context, set runOptions, playbackID string) (jobHolder, string) {
	var holder jobHolder
	var text string
	deadline := time.Now().Add(30 * time.Second)
	for {
		body, err := readLogs(set.Logs)
		if err != nil {
			return holder, "holder-not-found"
		}
		text = body
		holder = holderForPlayback(parseLogText(text), playbackID)
		if holder.Found {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return holder, "holder-not-found"
		}
		select {
		case <-ctx.Done():
			return holder, "holder-not-found"
		case <-time.After(200 * time.Millisecond):
		}
	}

	if set.KillCommand != "" {
		if err := runKillCommand(ctx, set.KillCommand, holder, playbackID); err != nil {
			return holder, "kill-failed"
		}
		return holder, ""
	}

	startedPID, named := workerPIDs(text)[holder.Label]
	if !named || holder.Label == "" {
		return holder, "holder-not-found"
	}
	entries, err := readProc()
	if err != nil {
		return holder, "kill-failed"
	}
	workerPID := workerProcess(entries, startedPID)
	if workerPID == 0 {
		return holder, "holder-not-found"
	}
	if err := killTree(entries, workerPID); err != nil {
		return holder, "kill-failed"
	}
	return holder, ""
}

// killCommandText fills the operator command's placeholders. {pod} receives
// the worker id the claim record named: which pod that is in the deployment
// is the operator script's own knowledge, as is deleting it.
func killCommandText(command string, holder jobHolder, playbackID string) string {
	replacer := strings.NewReplacer(
		"{worker}", holder.Worker,
		"{pod}", holder.Worker,
		"{job}", fmt.Sprint(holder.JobID),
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
		"PILOT_JOB="+fmt.Sprint(holder.JobID),
		"PILOT_PLAYBACK="+playbackID, "PLAYBACK="+playbackID,
	)
	run.Stdout = nil
	run.Stderr = nil
	return run.Run()
}
