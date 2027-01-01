// The recovery and sustain gates' rules, proved without a deployment: which
// job a playback's holder is and who took it over, how a trial's timeline
// is classified and the gate judged, which processes may be killed, and
// when two sustain runs may be compared. Nothing here measures a duration
// against a bound: the judgement tests feed synthetic times (fixed log
// stamps, epoch-millisecond timelines, sample instants), never the clock.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/library"
)

// recoveryLog is a devserver log shaped as the server writes it, its
// records stamped with synthetic times from 10:00:00: the playback's first
// job, a seek's newer job (the current holder), a helper, and an unrelated
// playback's job on the same worker.
const recoveryLog = `worker-1 pid=4101 start=9001
worker-2 pid=4102 start=9002
stream    | {"time":"2026-12-12T10:00:00Z","level":"INFO","msg":"a conversion job was queued","job":41,"spec":"s1","playback":"pb-1","state":"queued","start":0,"output_version":7}
worker-2  | {"time":"2026-12-12T10:00:01Z","level":"INFO","msg":"transcode started","job":41,"worker":"w2","spec":"s1","helper":false,"copy":false}
stream    | {"time":"2026-12-12T10:00:02Z","level":"INFO","msg":"a conversion job was queued","job":42,"spec":"s1","playback":"pb-1","state":"queued","start":30,"output_version":7}
worker-1  | {"time":"2026-12-12T10:00:03Z","level":"INFO","msg":"transcode started","job":42,"worker":"w1","spec":"s1","helper":false,"copy":false}
worker-2  | {"time":"2026-12-12T10:00:04Z","level":"INFO","msg":"transcode ended","job":41,"worker":"w2"}
worker-2  | {"time":"2026-12-12T10:00:05Z","level":"INFO","msg":"transcode started","job":43,"worker":"w2","spec":"s1","helper":true,"copy":false}
stream    | {"time":"2026-12-12T10:00:06Z","level":"INFO","msg":"a conversion job was queued","job":50,"spec":"s9","playback":"pb-other","state":"queued","start":0,"output_version":7}
worker-2  | {"time":"2026-12-12T10:00:07Z","level":"INFO","msg":"transcode started","job":50,"worker":"w2","spec":"s9","helper":false,"copy":true}
`

// logAt is a synthetic instant on the recovery log's clock, seconds after 10:00.
func logAt(seconds float64) time.Time {
	return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).Add(time.Duration(seconds * float64(time.Second)))
}

func TestCurrentHolderIsTheLatestRunningHostStart(t *testing.T) {
	records := parseLogText(recoveryLog)
	holder := currentHolder(records, "pb-1")
	if !holder.Found || holder.JobID != "42" || holder.Worker != "w1" || holder.Label != "worker-1" || holder.Spec != "s1" || holder.Copy {
		t.Fatalf("holder is %+v, want the seek's job 42 on w1 (not the first start, not the helper)", holder)
	}
	if holder.Proc != (startedProcess{PID: 4101, Start: "9001"}) || !holder.Time.Equal(logAt(3)) {
		t.Errorf("holder's process and time are %+v %v, want worker-1's pid line and the start's own stamp", holder.Proc, holder.Time)
	}
	// A historical job restarted, never ended, is not the holder: the
	// playback's current job is the seek's 42, and 42 has ended.
	stale := parseLogText(recoveryLog + `worker-1  | {"msg":"transcode ended","job":42,"worker":"w1"}
worker-2  | {"msg":"transcode started","job":41,"worker":"w2","spec":"s1","helper":false,"copy":false}` + "\n")
	if got := currentHolder(stale, "pb-1"); got.Found {
		t.Errorf("a historical job's start became the holder: %+v", got)
	}
	// The current job's start may print before its queue record.
	early := parseLogText(`worker-1  | {"msg":"transcode started","job":60,"worker":"w1","spec":"s1","helper":false}
stream    | {"msg":"a conversion job was queued","job":60,"spec":"s1","playback":"pb-2"}` + "\n")
	if got := currentHolder(early, "pb-2"); got.JobID != "60" {
		t.Errorf("a start printed before its queue record was missed: %+v", got)
	}
	ended := parseLogText(recoveryLog + `worker-1  | {"level":"INFO","msg":"transcode ended","job":42,"worker":"w1"}` + "\n")
	if got := currentHolder(ended, "pb-1"); got.Found {
		t.Errorf("a finished job is still the holder: %+v", got)
	}
	if got := currentHolder(records, "pb-none"); got.Found {
		t.Errorf("a playback with no job found a holder: %+v", got)
	}
	// A text-handler line (a collected deployment log) cuts the same way.
	text := parseLogText(`time=2026-12-12T10:00:00Z level=INFO msg="a conversion job was queued" job=7 playback=pb-t spec=st` + "\n" +
		`time=2026-12-12T10:00:01.5Z level=INFO msg="transcode started" job=7 worker=wt spec=st helper=false copy=true` + "\n")
	if got := currentHolder(text, "pb-t"); !got.Found || got.Worker != "wt" || !got.Copy || !got.Time.Equal(logAt(1.5)) {
		t.Errorf("text-format holder is %+v, want wt copying, stamped 10:00:01.5", got)
	}
}

func TestHolderLogsFromTheProcessStillUnderItsLabel(t *testing.T) {
	holder := currentHolder(parseLogText(recoveryLog), "pb-1")
	if !liveHolder(recoveryLog, holder) {
		t.Fatalf("worker-1's own start is not live: %+v", holder)
	}
	// worker-1 respawned after its start: the start names a process gone,
	// and the label's new pid must not stand in for it.
	respawned := recoveryLog + "worker-1 pid=4300 start=9500\n"
	holder = currentHolder(parseLogText(respawned), "pb-1")
	if liveHolder(respawned, holder) {
		t.Errorf("a start logged before worker-1 respawned resolved to the respawn: %+v", holder)
	}
	if holder.Proc.PID != 4101 {
		t.Errorf("the start is tied to pid %d, want the process that printed it, 4101", holder.Proc.PID)
	}
}

func TestTakeoverIsAnotherWorkerAfterTheKill(t *testing.T) {
	records := parseLogText(recoveryLog)
	from := len(records)
	killed := currentHolder(records, "pb-1")
	cases := []struct {
		name  string
		after string
		want  string
	}{
		{"a new job id on the surviving worker", `stream    | {"msg":"a conversion job was queued","job":44,"spec":"s1","playback":"pb-1"}
worker-2  | {"time":"2026-12-12T10:00:12Z","msg":"transcode started","job":44,"worker":"w2","spec":"s1","helper":false,"copy":false}`, "44"},
		{"the same job started again elsewhere", `worker-2  | {"time":"2026-12-12T10:00:14.9Z","msg":"transcode started","job":42,"worker":"w2","spec":"s1","helper":false}`, "42"},
		{"the killed worker's respawn under its label", `stream    | {"msg":"a conversion job was queued","job":44,"spec":"s1","playback":"pb-1"}
worker-1  | {"msg":"transcode started","job":44,"worker":"w1-new","spec":"s1","helper":false}`, ""},
		{"a helper", `worker-2  | {"msg":"transcode started","job":45,"worker":"w2","spec":"s1","helper":true}`, ""},
		{"another playback's job", `worker-2  | {"msg":"transcode started","job":50,"worker":"w2","spec":"s9","helper":false}`, ""},
		{"a different spec", `stream    | {"msg":"a conversion job was queued","job":44,"spec":"s2","playback":"pb-1"}
worker-2  | {"msg":"transcode started","job":44,"worker":"w2","spec":"s2","helper":false}`, ""},
	}
	// Synthetic times: the kill at 10:00:10, the resumed frame at 10:00:15.
	killAt, resumeAt := logAt(10), logAt(15)
	for _, each := range cases {
		got, _ := takeover(parseLogText(recoveryLog+each.after+"\n"), from, "pb-1", killed, killAt, resumeAt)
		if got.JobID != each.want {
			t.Errorf("%s: takeover is %+v, want job %q", each.name, got, each.want)
		}
	}
	// A start logged before the kill is not a takeover of it.
	early := parseLogText(recoveryLog + `worker-2  | {"time":"2026-12-12T10:00:12Z","msg":"transcode started","job":42,"worker":"w2","spec":"s1","helper":false}` + "\n")
	if got, _ := takeover(early, len(early), "pb-1", killed, killAt, resumeAt); got.Found {
		t.Errorf("a start before the kill counted as its takeover: %+v", got)
	}
	// Its own time must fall after the kill and before the resumed frame.
	for name, stamp := range map[string]string{
		"no time":         ``,
		"after the frame": `"time":"2026-12-12T10:00:16Z",`,
		"at the kill":     `"time":"2026-12-12T10:00:10Z",`,
		"before the kill": `"time":"2026-12-12T10:00:09Z",`,
		"unreadable time": `"time":"later",`,
	} {
		after := `worker-2  | {` + stamp + `"msg":"transcode started","job":42,"worker":"w2","spec":"s1","helper":false}` + "\n"
		got, unproven := takeover(parseLogText(recoveryLog+after), from, "pb-1", killed, killAt, resumeAt)
		if got.Found || !unproven {
			t.Errorf("%s: takeover %+v (unproven %t), want none found and the start unproven", name, got, unproven)
		}
	}
	failed := parseLogText(recoveryLog + `worker-2  | {"msg":"transcode failed","job":42,"worker":"w2","fault":"the film: Play refuses it once this has happened 3 times"}` + "\n")
	if !filmFailed(failed, from, "pb-1") {
		t.Error("a failure the worker blamed on the film was not read as one")
	}
}

func TestBehindWarningsCountOnlyTheRunsOwnStreams(t *testing.T) {
	log := recoveryLog + `stream    | {"msg":"a conversion is falling behind real time; its playback ends if it stays behind","playback":"pb-1","job":42}
stream    | {"msg":"a conversion is falling behind real time; its playback ends if it stays behind","playback":"pb-other","job":50}
api       | {"msg":"a conversion fell behind real time and its playback ended","playback":"pb-1","job":42}
worker-1  | {"msg":"transcode is slower than real time, so playback will stall","job":42,"worker":"w1"}
worker-2  | {"msg":"transcode is slower than real time, so playback will stall","job":50,"worker":"w2"}
`
	records := parseLogText(log)
	if got := behindWarnings(records, 0, map[string]bool{"pb-1": true}); got != 3 {
		t.Errorf("warnings for pb-1 are %d, want its two playback warnings and its job's one", got)
	}
	if got := behindWarnings(records, len(parseLogText(recoveryLog)), map[string]bool{"pb-none": true}); got != 0 {
		t.Errorf("warnings for a stranger playback are %d, want none", got)
	}
}

func TestColdReencodeRefusesWarmAndCopy(t *testing.T) {
	records := parseLogText(recoveryLog + `stream    | {"msg":"a playback joined a conversion job","job":42,"playback":"pb-warm"}
stream    | {"msg":"a conversion job was queued","job":70,"spec":"s7","playback":"pb-cached","start":12}
worker-1  | {"msg":"transcode started","job":70,"worker":"w1","spec":"s7","helper":false,"copy":false}
api       | {"msg":"a playback needs a new conversion","spec":"s8","playback":"pb-new"}
stream    | {"msg":"a conversion job was queued","job":72,"spec":"s8","playback":"pb-new","start":0}
worker-1  | {"msg":"transcode started","job":72,"worker":"w1","spec":"s8","helper":false,"copy":false}
stream    | {"msg":"a conversion job was queued","job":71,"spec":"s1","playback":"pb-again","start":0}
worker-1  | {"msg":"transcode started","job":71,"worker":"w1","spec":"s1","helper":false,"copy":false}` + "\n")
	// pb-cached played its start from the store and queued only at segment
	// 12; pb-again's spec s1 was made by jobs 41 and 42 before it.
	for playback, want := range map[string]string{"pb-1": "", "pb-other": "copy", "pb-warm": "warm", "pb-none": "warm",
		"pb-cached": "cached-start", "pb-again": "made-before", "pb-new": ""} {
		if got := coldReencode(records, playback); got != want {
			t.Errorf("%s: %q, want %q", playback, got, want)
		}
	}
}

func TestWorkerProcessKillsOnlyWhatDevserverStarted(t *testing.T) {
	entries := []procEntry{
		{PID: 100, PPID: 1, Start: "9001", Cmdline: []string{"systemd-run", "--user", "--scope", "--", "/w/jellyscale", "worker"}, children: []int{101}},
		{PID: 101, PPID: 100, Start: "9003", Cmdline: []string{"/w/jellyscale", "worker", "--config", "c"}, Utime: 300, Stime: 100, Cutime: 4000, Cstime: 500, children: []int{102}},
		{PID: 102, PPID: 101, Start: "9004", Cmdline: []string{"ffmpeg", "-i", "film.mkv"}, Utime: 500, Stime: 100},
		{PID: 200, PPID: 1, Start: "7000", Cmdline: []string{"/w/jellyscale", "worker"}},
	}
	if got := workerProcess(entries, startedProcess{PID: 100, Start: "9001"}); got != 101 {
		t.Errorf("the scope's worker is %d, want its jellyscale child 101", got)
	}
	if got := workerProcess(entries, startedProcess{PID: 200, Start: "9999"}); got != 0 {
		t.Errorf("a pid now held by a later process resolved to %d, want none (the kernel reused it)", got)
	}
	if got := workerProcess(entries, startedProcess{PID: 200}); got != 0 {
		t.Errorf("a pid line with no start time resolved to %d, want none", got)
	}
	pids := workerPIDs(recoveryLog + "worker-1 pid=4200 start=9100 rig-slow-worker: on\n")
	if pids["worker-1"] != (startedProcess{PID: 4200, Start: "9100"}) || pids["worker-2"].PID != 4102 {
		t.Errorf("pids are %v, want the newest line per label with its start time", pids)
	}
	// Reaped encoders' time stays in the tree's count.
	if got := cpuTicks(entries, 101); got != 300+100+4000+500+500+100 {
		t.Errorf("tree cpu is %d ticks, want live and reaped children included", got)
	}
}

func TestKillExactKillsOnlyTheProcessItWasGiven(t *testing.T) {
	child := exec.Command("sleep", "600") // A real process to kill; nothing waits on its time.
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	entry, ok := readProcEntry(child.Process.Pid)
	if !ok {
		t.Fatal("the child is not in /proc")
	}
	// Another start time is another process under the same pid: refused,
	// and the child lives on.
	if err := killExact(entry.PID, entry.Start+"1"); !errors.Is(err, errNotThatProcess) {
		t.Fatalf("a kill for another process's start time gave %v, want errNotThatProcess", err)
	}
	if err := child.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the child died from a kill meant for another process: %v", err)
	}
	if err := killTree([]procEntry{entry}, entry.PID); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Errorf("the child ended with %v, want killed", err)
	}
}

func TestKillCommandNamesTheHolder(t *testing.T) {
	holder := jobHolder{JobID: "42", Worker: "uuid-host", Label: "worker-1", Found: true}
	text := killCommandText("kill-pod {worker} {job} {playback} {pod}", holder, "pb-1")
	if text != "kill-pod uuid-host 42 pb-1 uuid-host" {
		t.Errorf("command is %q, want every placeholder filled from the claim record", text)
	}
	path := filepath.Join(t.TempDir(), "killed.txt")
	command := `printf '%s' "$PILOT_WORKER:$PILOT_JOB:$PILOT_PLAYBACK" > ` + path
	if err := runKillCommand(context.Background(), command, holder, "pb-1"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "uuid-host:42:pb-1" {
		t.Errorf("the command saw %q in its environment, want the holder's ids", body)
	}
}

// recovered is a trial on a synthetic epoch-millisecond timeline: it
// stalled after the kill at 10 000 and presented its next frame at 13 500,
// its place, sound and cue confirmed.
func recovered() (recoverOutcome, trialFacts) {
	out := recoverOutcome{
		PlaybackID: "pb-1", Delivery: "hls", PictureSent: "re-encoded", SelectedAudio: "a0", SelectedSub: "s0",
		KillAt: 10000, Stalls: []stallSpan{{StartAt: 11000, StartMedia: 40.0, ResumeAt: 13500, ResumeMedia: 40.04}},
		AudioLanguages: []string{"fre"},
		AudioMeasured:  true, AudioAtStall: 100, AudioAfter: 900, CueCovers: true, CueMatches: true, CueText: "inside 20",
	}
	facts := trialFacts{AudioID: "a0", AudioLanguage: library.NormalizeLanguage("fre"), SubtitleID: "s0", Workers: 2,
		Killed:   jobHolder{JobID: "42", Worker: "w1", Spec: "s1", Found: true},
		Takeover: jobHolder{JobID: "44", Worker: "w2", Spec: "s1", Found: true}}
	return out, facts
}

func TestClassifyRecoveryTimesOnlyARealTakeover(t *testing.T) {
	out, facts := recovered()
	if got := classifyRecovery(out, "", facts); got.Kind != "sample" || got.Ms != 3500 {
		t.Fatalf("a takeover is %+v, want a sample of 3500 ms from the kill issued to the frame", got)
	}
	cases := []struct {
		name   string
		change func(*recoverOutcome, *trialFacts, *string)
		kind   string
		reason string
	}{
		{"no stall after the kill", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Stalls = nil }, "apart", "buffer-covered"},
		{"the film ended unstalled", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Stalls, o.Ended = nil, true }, "apart", "buffer-covered"},
		{"stalled before the kill", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Stalls[0].StartAt = 9000 }, "apart", "stalled-before-kill"},
		{"never near the frontier", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Reason = "frontier-not-reached" }, "apart", "frontier-not-reached"},
		{"no resume, one worker", func(o *recoverOutcome, f *trialFacts, _ *string) { o.Stalls[0].ResumeAt, f.Workers = 0, 1 }, "apart", "no-spare-capacity"},
		{"no resume, film failed", func(o *recoverOutcome, f *trialFacts, _ *string) { o.Stalls[0].ResumeAt, f.FilmFailed = 0, true }, "apart", "source-unreachable"},
		{"no resume", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Stalls[0].ResumeAt = 0 }, "fail", "no-resume"},
		{"resumed with no takeover in the log", func(_ *recoverOutcome, f *trialFacts, _ *string) { f.Takeover = jobHolder{} }, "apart", "kill-not-needed"},
		{"a start its time does not place before the frame", func(_ *recoverOutcome, f *trialFacts, _ *string) { f.Takeover, f.TakeoverUnproven = jobHolder{}, true }, "fail", "takeover-unproven"},
		{"the default sound plays", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.AudioLanguages = []string{"eng"} }, "fail", "audio-mismatch"},
		{"the player names no sound track", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.AudioLanguages = nil }, "fail", "audio-mismatch"},
		{"two sound tracks enabled", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.AudioLanguages = []string{"fre", "eng"} }, "fail", "audio-mismatch"},
		{"the stream moved", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Moves, o.Stalls[0].Unmeasured = 1, true }, "fail", "stream-moved"},
		{"a copy, not a re-encode", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.PictureSent = "as-it-is" }, "fail", "not-a-reencode"},
		{"the kill did not land", func(_ *recoverOutcome, _ *trialFacts, k *string) { *k = "kill-failed" }, "fail", "kill-failed"},
		{"jumped on resume", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.Stalls[0].ResumeMedia = 42.5 }, "fail", "position-drift"},
		{"other sound", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.SelectedAudio = "a1" }, "fail", "audio-mismatch"},
		{"takeover made another spec", func(_ *recoverOutcome, f *trialFacts, _ *string) { f.Takeover.Spec = "s2" }, "fail", "audio-mismatch"},
		{"no sound decoded after", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.AudioAfter = 100 }, "fail", "audio-not-playing"},
		{"no cue presented", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.CueCovers = false }, "fail", "subtitle-mismatch"},
		{"another cue presented", func(o *recoverOutcome, _ *trialFacts, _ *string) { o.CueMatches = false }, "fail", "subtitle-mismatch"},
	}
	for _, each := range cases {
		o, f := recovered()
		o.Stalls = append([]stallSpan{}, o.Stalls...)
		kill := ""
		each.change(&o, &f, &kill)
		got := classifyRecovery(o, kill, f)
		if got.Kind != each.kind || got.Reason != each.reason {
			t.Errorf("%s: %+v, want %s %s", each.name, got, each.kind, each.reason)
		}
	}
}

// stalledTimeline is a trial on a synthetic epoch-millisecond timeline at
// 25 frames a second: killed at 10 000, playing 39.80–40.00 s before
// waiting at 11 000 with the buffer ending at 40.08 s, the buffer's last
// frame (40.04 s) presented 12 ms into the stall, and new film from 40.08 s
// at 12 900 on. Decoded sound stays at 100 bytes through the stall and
// grows only once new film plays.
func stalledTimeline() recoverOutcome {
	out, _ := recovered()
	out.Stalls = []stallSpan{{StartAt: 11000, StartMedia: 40.0, BufferedEnd: 40.08, PlayingAt: 12890}}
	out.AudioLanguages, out.AudioMeasured, out.AudioAtStall, out.AudioAfter = nil, false, 0, 0
	out.CueText, out.CueCovers, out.CueMatches = "", false, false
	out.Frames = nil
	for index := range 6 {
		out.Frames = append(out.Frames, frameAt(10760+40*float64(index), 39.80+0.04*float64(index), 100))
	}
	out.Frames = append(out.Frames, frameAt(11012, 40.04, 100))
	out.Frames = append(out.Frames, newFilm(12900, 40.08, 100)...)
	// The cue covering 40.08 s on the version's clock, the same before the
	// kill and after it.
	out.StreamStartMs, out.FileStartMs = 0, 0
	out.CuesBefore = []cueSpan{{StartMs: 39000, EndMs: 40060, Text: "inside 19"}, {StartMs: 40060, EndMs: 42000, Text: "inside 20"}}
	out.CuesAfter = out.CuesBefore
	return out
}

func frameAt(at, media, audio float64) frameMark {
	return frameMark{At: at, Media: media, Time: media, Audio: audio, Tracks: []string{"fre"}}
}

// newFilm is count frames played from media at at, one every 40 ms, the
// decoded sound growing from audio.
func newFilm(at, media float64, count int) []frameMark {
	var frames []frameMark
	for index := range count {
		frames = append(frames, frameAt(at+40*float64(index), media+0.04*float64(index), 200+10*float64(index)))
	}
	return frames
}

// window is a resume window that ends long after every timeline here.
const window = time.Minute

// resumedAt reads a timeline and gives the resumed frame's media time (-1
// for none) and the stall it filled.
func resumedAt(out recoverOutcome, wait time.Duration) (float64, stallSpan) {
	readResume(&out, wait)
	stall := out.Stalls[0]
	if stall.ResumeAt == 0 {
		return -1, stall
	}
	return stall.ResumeMedia, stall
}

func TestResumeIsNewFilmPastTheBufferNeverAFrameItHeld(t *testing.T) {
	if got, _ := resumedAt(stalledTimeline(), window); got != 40.08 {
		t.Fatalf("resumed at %v, want 40.08 s, the first frame at the buffer's end", got)
	}
	for _, late := range []float64{10, 16} {
		out := stalledTimeline()
		out.Frames[6].At = 11000 + late
		if got, _ := resumedAt(out, window); got != 40.08 {
			t.Errorf("the buffer's last frame %v ms after waiting: resumed at %v, want 40.08 s", late, got)
		}
	}
	held := stalledTimeline()
	held.Frames[6].At = 12860
	if got, _ := resumedAt(held, window); got != 40.08 {
		t.Errorf("the buffer's last frame held until playback restarts: resumed at %v, want 40.08 s", got)
	}
	// A buffered frame just under the buffer's end, the next frame seen
	// three steps on, is still a frame the player held.
	boundary := stalledTimeline()
	boundary.Stalls[0].BufferedEnd = 40.084
	boundary.Frames = append(boundary.Frames[:6], frameAt(12860, 40.04, 100))
	boundary.Frames = append(boundary.Frames, newFilm(12900, 40.16, 100)...)
	if got, _ := resumedAt(boundary, window); got != 40.16 {
		t.Errorf("40.04 s against a buffer ending at 40.084 s, then 40.16 s: resumed at %v, want 40.16 s", got)
	}
	only := stalledTimeline()
	only.Frames = only.Frames[:7]
	if got, _ := resumedAt(only, window); got != -1 {
		t.Errorf("only the buffer's last frame after waiting: resumed at %v, want none", got)
	}
}

func TestResumeIsPlaybackJudgedOverItsWindow(t *testing.T) {
	// One slow callback as playback restarts is still a recovery.
	slow := stalledTimeline()
	for index := 8; index < len(slow.Frames); index++ {
		slow.Frames[index].At += 260
	}
	if got, _ := resumedAt(slow, window); got != 40.08 {
		t.Errorf("300 ms to the second new frame: resumed at %v, want 40.08 s", got)
	}
	// New film that stalls again after two frames is not playing on.
	restall := stalledTimeline()
	for index := 9; index < len(restall.Frames); index++ {
		restall.Frames[index].At += 1500
	}
	if got, _ := resumedAt(restall, window); got != 40.16 {
		t.Errorf("new film that stalled again after two frames: resumed at %v, want 40.16 s, where it plays on", got)
	}
	frozen := stalledTimeline()
	for index := range frozen.Frames {
		frozen.Frames[index].Time = 40
	}
	if got, _ := resumedAt(frozen, window); got != -1 {
		t.Errorf("frames with the element's time standing still: resumed at %v, want none", got)
	}
	repeated := stalledTimeline()
	for index := 7; index < len(repeated.Frames); index++ {
		repeated.Frames[index].Media = 40.1
	}
	if got, _ := resumedAt(repeated, window); got != -1 {
		t.Errorf("the same frame presented again and again: resumed at %v, want none", got)
	}
}

func TestResumeRefusesASeekAnUnknownBufferAndALateFrame(t *testing.T) {
	_, facts := recovered()
	judge := func(out recoverOutcome, wait time.Duration) trialResult {
		readResume(&out, wait)
		return classifyRecovery(out, "", facts)
	}
	seek := stalledTimeline()
	for index := 9; index < len(seek.Frames); index++ {
		seek.Frames[index].Media += 5
		seek.Frames[index].Time += 5
	}
	if got := judge(seek, window); got.Kind != "fail" || got.Reason != "seek-or-jump" {
		t.Errorf("a forward seek two frames after the resume: %+v, want fail seek-or-jump", got)
	}
	unknown := stalledTimeline()
	unknown.Stalls[0].BufferedEnd = -1
	if got := judge(unknown, window); got.Kind != "apart" || got.Reason != "stall-unmeasured" {
		t.Errorf("no buffer end at waiting: %+v, want apart stall-unmeasured, never a sample", got)
	}
	noStep := stalledTimeline()
	noStep.Frames = noStep.Frames[5:]
	if got := judge(noStep, window); got.Kind != "apart" || got.Reason != "stall-unmeasured" {
		t.Errorf("one frame before the stall: %+v, want apart stall-unmeasured", got)
	}
	// The window ends 2 899 ms after the kill: new film at 2 900 ms is late.
	if got := judge(stalledTimeline(), 2899*time.Millisecond); got.Kind != "fail" || got.Reason != "no-resume" {
		t.Errorf("new film past the resume window: %+v, want fail no-resume", got)
	}
	if got := judge(stalledTimeline(), 2900*time.Millisecond); got.Kind != "sample" || got.Ms != 2900 {
		t.Errorf("new film at the window's end: %+v, want a sample of 2900 ms", got)
	}
}

func TestReadResumeTimesAndConfirmsFromTheResumedFrame(t *testing.T) {
	out := stalledTimeline()
	readResume(&out, window)
	_, facts := recovered()
	got := classifyRecovery(out, "", facts)
	if got.Kind != "sample" || got.Ms != 2900 {
		t.Fatalf("a takeover timeline is %+v, want a sample of 2900 ms from the kill to new film, not 1012 ms to the buffer's last frame", got)
	}
	if out.AudioAtStall != 200 || out.AudioAfter <= out.AudioAtStall {
		t.Errorf("sound at the resume %v, after %v: want it read at the resumed frame (200) and growing", out.AudioAtStall, out.AudioAfter)
	}
	if out.CueText != "inside 20" || !out.CueMatches {
		t.Errorf("cue at the resume %q, matching %t: want the cue covering 40.08 s", out.CueText, out.CueMatches)
	}
}

// A cold extraction can outlast the runner's old collection window. With no
// before-kill cues there is nothing to compare against, so the trial is
// reported apart with the reason, never as a subtitle mismatch.
func TestEmptyBeforeBaselineIsNotMeasured(t *testing.T) {
	_, facts := recovered()
	cases := []struct {
		name, reported, want string
	}{
		{"the chosen track was never served", "not-served", "subtitle-baseline-not-served"},
		{"Play offered no webvtt link", "no-subtitle-link", "subtitle-baseline-no-subtitle-link"},
		{"the link served no cues", "", "subtitle-baseline-empty"},
	}
	for _, each := range cases {
		out := stalledTimeline()
		out.CuesBefore = nil
		out.CueBaselineReason = each.reported
		readResume(&out, window)
		if out.CueUnmeasured != each.want {
			t.Errorf("%s: unmeasured reason %q, want %q", each.name, out.CueUnmeasured, each.want)
		}
		got := classifyRecovery(out, "", facts)
		if got.Kind != "apart" || got.Reason != each.want {
			t.Errorf("%s: %+v, want apart %s, never a subtitle mismatch", each.name, got, each.want)
		}
	}
}

// The after-kill comparison is unchanged: once a baseline exists, a different
// cue — or no cue covering the resumed frame — still fails as a mismatch.
func TestRealMismatchAfterAValidBaselineStillFails(t *testing.T) {
	_, facts := recovered()
	cases := []struct {
		name   string
		change func(*recoverOutcome, *trialFacts)
	}{
		{"the after cue changed", func(out *recoverOutcome, _ *trialFacts) {
			out.CuesAfter = []cueSpan{{StartMs: 40060, EndMs: 42000, Text: "different"}}
		}},
		{"the before set has no cue covering the frame", func(out *recoverOutcome, _ *trialFacts) {
			out.CuesBefore = []cueSpan{{StartMs: 0, EndMs: 1000, Text: "elsewhere"}}
		}},
		{"the configured cue is absent", func(_ *recoverOutcome, facts *trialFacts) {
			facts.SubtitleCue = "not in any cue"
		}},
	}
	for _, each := range cases {
		out := stalledTimeline()
		facts := facts
		each.change(&out, &facts)
		readResume(&out, window)
		if out.CueUnmeasured != "" {
			t.Errorf("%s: a valid baseline read as unmeasured: %q", each.name, out.CueUnmeasured)
		}
		got := classifyRecovery(out, "", facts)
		if got.Kind != "fail" || got.Reason != "subtitle-mismatch" {
			t.Errorf("%s: %+v, want fail subtitle-mismatch", each.name, got)
		}
	}
}

// An unmeasured baseline must reach the published result by name, not become
// "unknown" in the gate's sanitizer.
func TestSubtitleBaselineReasonsReachTheResults(t *testing.T) {
	for _, reason := range []string{
		"subtitle-baseline-not-served", "subtitle-baseline-no-subtitle-link", "subtitle-baseline-empty",
	} {
		if got := sanitizeReason(reason); got != reason {
			t.Errorf("reason %q published as %q, want itself", reason, got)
		}
	}
}

func TestRecoveryVerdictNeedsTenValidTrialsAllWithinTheGate(t *testing.T) {
	ten := func(each time.Duration) []time.Duration {
		var samples []time.Duration
		for range recoveryRequired {
			samples = append(samples, each)
		}
		return samples
	}
	if got := recoveryVerdict(ten(4*time.Second), 0); got != "pass" {
		t.Errorf("ten trials within 10 s: %s, want pass", got)
	}
	if got := recoveryVerdict(ten(4*time.Second), 1); got != "miss" {
		t.Errorf("ten good trials and one failure: %s, want miss", got)
	}
	slow := append(ten(time.Second), 11*time.Second)
	if got := recoveryVerdict(slow, 0); got != "miss" {
		t.Errorf("one trial over 10 s behind fast ones: %s, want miss", got)
	}
	if got := recoveryVerdict(ten(time.Second)[:3], 0); got != "insufficient" {
		t.Errorf("three valid trials: %s, want insufficient", got)
	}
}

func TestSustainedCountsOnlyACleanWholeHold(t *testing.T) {
	const hold = 60000
	clean := sustainAttempt{Count: 3, StartAt: 0, EndAt: hold, OK: true}
	if got := sustainedCount([]sustainAttempt{clean}, hold); got != 3 {
		t.Errorf("a clean hold sustained %d, want 3", got)
	}
	failed := sustainAttempt{Count: 4, StartAt: 0, EndAt: 2000, Reason: "rebuffer"}
	if got := sustainedCount([]sustainAttempt{failed}, hold); got != 0 {
		t.Errorf("a rebuffered hold sustained %d, want 0", got)
	}
	if got := sustainedCount([]sustainAttempt{failed, clean}, hold); got != 3 {
		t.Errorf("the step-down's clean hold sustained %d, want 3", got)
	}
	short := sustainAttempt{Count: 3, StartAt: 0, EndAt: hold - 1, OK: true}
	if got := sustainedCount([]sustainAttempt{short}, hold); got != 0 {
		t.Errorf("a hold cut short sustained %d, want 0", got)
	}
	stats := sustainStats{Steps: []sustainAttempt{{Count: 1, OK: true}, {Count: 2, OK: true}}, Holds: []sustainAttempt{failed, clean}}
	stats.Holds[0].Count = 3
	stats.Holds[1].Count = 2
	if got, ok := failedAttempt(stats, 2); !ok || got.Reason != "rebuffer" || got.Count != 3 {
		t.Errorf("the failing attempt is %+v (%t), want the hold of 3 that rebuffered", got, ok)
	}
}

func TestInvalidSustainRunsAreRefused(t *testing.T) {
	cold := streamHow{PictureSent: "re-encoded", Codec: "h264", Width: 1280, Height: 720, FilmCodec: "hevc"}
	records := parseLogText(recoveryLog + `stream    | {"msg":"a playback joined a conversion job","job":42,"playback":"pb-warm"}` + "\n")
	cases := map[string]sustainStats{
		"":               {Streams: []sustainStream{{PlaybackID: "pb-1", How: cold}}},
		"not-a-reencode": {Refused: "not-a-reencode"},
		"warm":           {Streams: []sustainStream{{PlaybackID: "pb-warm", How: cold}}},
		"copy":           {Streams: []sustainStream{{PlaybackID: "pb-other", How: cold}}},
		"film-too-short": {Streams: []sustainStream{{PlaybackID: "pb-1", How: cold, Ended: true}}},
		"timeout":        {Reason: "timeout"},
	}
	for want, stats := range cases {
		media, quality := mediaAndQuality(stats.Streams)
		if got := invalidReason(stats, records, media, quality); got != want {
			t.Errorf("%+v: %q, want %q", stats, got, want)
		}
	}
	mixed := []sustainStream{{PlaybackID: "pb-1", How: cold}, {PlaybackID: "pb-1", How: streamHow{PictureSent: "re-encoded", Codec: "h264", Width: 640, Height: 360}}}
	media, quality := mediaAndQuality(mixed)
	if got := invalidReason(sustainStats{Streams: mixed}, records, media, quality); got != "mixed-media-or-quality" {
		t.Errorf("streams of two qualities: %q, want mixed-media-or-quality", got)
	}
}

func TestBaselineMustBeLikeForLike(t *testing.T) {
	basis := sustainBasis{Media: "films 0a1b: hevc 1280x720", Quality: "re-encoded h264 1280x720", Engine: "output version 7",
		Settings: "page a; step 15s", Network: "loopback", Host: "cpu class 9f", WorkerCPU: "2.00", ClientCPU: "4.00"}
	one, three := 1, 3
	baseline := gateRow{Workers: &one, Sustaining: &three, Basis: &basis, Verdict: "no-gate"}
	if err := checkBaseline(baseline, 2, basis); err != nil {
		t.Fatalf("a like-for-like baseline was refused: %v", err)
	}
	for name, change := range map[string]func(*sustainBasis){
		"settings":   func(b *sustainBasis) { b.Settings = "page a; step 10s" },
		"network":    func(b *sustainBasis) { b.Network = "private-address" },
		"worker cpu": func(b *sustainBasis) { b.WorkerCPU = "1.00" },
		"client cpu": func(b *sustainBasis) { b.ClientCPU = "uncapped" },
		"host":       func(b *sustainBasis) { b.Host = "cpu class 10" },
	} {
		other := basis
		change(&other)
		if err := checkBaseline(baseline, 2, other); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a baseline of other %s: %v, want it refused naming %s", name, err, name)
		}
	}
	if err := checkBaseline(baseline, 1, basis); err == nil {
		t.Error("a baseline of the same worker count was accepted")
	}
	invalid := baseline
	invalid.Verdict = "invalid"
	if err := checkBaseline(invalid, 2, basis); err == nil {
		t.Error("an invalid baseline was accepted")
	}
	// Fields neither run could establish are not alike, even when equal.
	for name, change := range map[string]func(*sustainBasis){
		"host":       func(b *sustainBasis) { b.Host = "unknown" },
		"worker cpu": func(b *sustainBasis) { b.WorkerCPU = "undeclared" },
	} {
		blind := basis
		change(&blind)
		if err := checkBaseline(gateRow{Workers: &one, Sustaining: &three, Basis: &blind, Verdict: "no-gate"}, 2, blind); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("two runs with %s unknown: %v, want them refused naming %s", name, err, name)
		}
	}
	for name, change := range map[string]func(*sustainBasis){
		"media":   func(b *sustainBasis) { b.Media = "films 0a1c: hevc 1280x720" },
		"quality": func(b *sustainBasis) { b.Quality = "re-encoded h264 640x360" },
		"engine":  func(b *sustainBasis) { b.Engine = "output version 8" },
	} {
		other := basis
		change(&other)
		if differ := other.mismatches(basis, true); len(differ) != 1 || !strings.HasPrefix(differ[0], name) {
			t.Errorf("measured %s differing: %v, want it named", name, differ)
		}
	}
}

// A deployment baseline: its host and worker caps are unknown (the workers
// are not on this host), its client cap undeclared, and its films are fresh
// cold copies, so their digest differs from this run's while their
// description (codec, size, sound, length from the Play answers) does not.
func TestDeploymentBaselineComparesWithReportedLimits(t *testing.T) {
	deploy := sustainBasis{Media: "films 0123456789abcdef: hevc 1280x720, aac 2ch, 600s", Quality: "re-encoded h264 1280x720, aac 2ch", Engine: "output version 7",
		Settings: "page a; step 15s; start bound 1m0s; hold 20m0s; up to 8 streams", Network: "private-address", Host: "unknown", WorkerCPU: "unknown", ClientCPU: "undeclared"}
	baselineBasis := deploy
	baselineBasis.Media = "films fedcba9876543210: hevc 1280x720, aac 2ch, 600s"
	one, three := 1, 3
	baseline := gateRow{Workers: &one, Sustaining: &three, Basis: &baselineBasis, Verdict: "unverified-deployment",
		Detail: "1 worker(s) × unknown cores, client undeclared cores: sustained 3; bottleneck unknown: worker unknown"}
	// Before measuring, the only fields known are settings, network and the
	// declared caps: an undeclared worker cap on a deployment refuses nothing.
	preRun := sustainBasis{Settings: deploy.Settings, Network: "private-address", Host: "unknown", WorkerCPU: "undeclared", ClientCPU: "undeclared"}
	if err := checkBaseline(baseline, 2, preRun); err != nil {
		t.Fatalf("a deployment baseline was refused before measuring: %v", err)
	}
	hard, soft, compared := compareBases(deploy, baselineBasis, true)
	if len(hard) != 0 {
		t.Fatalf("a deployment comparison differs hard in %v", hard)
	}
	for _, name := range []string{"host", "worker cpu", "client cpu", "media digest"} {
		if !slices.ContainsFunc(soft, func(phrase string) bool { return strings.HasPrefix(phrase, name) }) {
			t.Errorf("not compared missing %q in %v", name, soft)
		}
	}
	for _, name := range []string{"settings", "network", "film description", "quality", "engine"} {
		if !slices.Contains(compared, name) {
			t.Errorf("compared missing %q in %v", name, compared)
		}
	}
	text := comparabilityText(compared, soft, "")
	for _, want := range []string{"compared settings, network",
		"not compared: host (unknown in both runs: the workers are not on this host), worker cpu (unknown in both runs: deployment workers are not read from this host), client cpu (undeclared in both runs), media digest (the films' bytes differ between the runs)",
		"not proven cpu scaling"} {
		if !strings.Contains(text, want) {
			t.Errorf("comparability %q missing %q", text, want)
		}
	}
	// Established caps that merely differ state their values, never a blanket reason.
	differing := deploy
	differing.WorkerCPU, differing.ClientCPU = "2.00", "4.00"
	otherCaps := deploy
	otherCaps.WorkerCPU, otherCaps.ClientCPU = "4.00", "2.00"
	_, differing_soft, _ := compareBases(differing, otherCaps, true)
	differingText := comparabilityText(nil, differing_soft, "")
	for _, want := range []string{"worker cpu (this run 2.00, the baseline 4.00)", "client cpu (this run 4.00, the baseline 2.00)"} {
		if !strings.Contains(differingText, want) {
			t.Errorf("differing comparability %q missing %q", differingText, want)
		}
	}
	if strings.Contains(differingText, "not established on a deployment run") {
		t.Errorf("differing comparability %q gives a blanket reason", differingText)
	}
	// The same copies in both runs: nothing is left uncompared in the media.
	if _, soft, _ := compareBases(deploy, deploy, true); slices.ContainsFunc(soft, func(phrase string) bool { return strings.HasPrefix(phrase, "media digest") }) {
		t.Errorf("identical media left %v not compared", soft)
	}
	// One run reached fewer films of the same collection: its reached
	// descriptions are among the other's, so the collection compares.
	reached := deploy
	reached.Media = "films 0123456789abcdef: hevc 1280x720, aac 2ch, 600s; av1 640x360, aac 2ch, 300s"
	collection := baselineBasis
	collection.Media = "films fedcba9876543210: hevc 1280x720, aac 2ch, 600s; av1 640x360, aac 2ch, 300s; vp9 320x180, aac 1ch, 120s"
	if hard, _, compared := compareBases(reached, collection, true); len(hard) != 0 || !slices.Contains(compared, "film description") {
		t.Errorf("a reached subset of one collection: hard %v compared %v, want the film description compared", hard, compared)
	}
}

func TestDeploymentBaselineStillRefusesWhatMustMatch(t *testing.T) {
	deploy := sustainBasis{Media: "films 0123456789abcdef: hevc 1280x720, aac 2ch, 600s", Quality: "re-encoded h264 1280x720, aac 2ch", Engine: "output version 7",
		Settings: "page a; step 15s", Network: "private-address", Host: "unknown", WorkerCPU: "unknown", ClientCPU: "undeclared"}
	one, three := 1, 3
	baseline := gateRow{Workers: &one, Sustaining: &three, Basis: &deploy, Verdict: "unverified-deployment"}
	for name, mutate := range map[string]func(*sustainBasis){
		"settings": func(basis *sustainBasis) { basis.Settings = "page a; step 10s" },
		"network":  func(basis *sustainBasis) { basis.Network = "named-host" },
		"media":    func(basis *sustainBasis) { basis.Media = "films 0123456789abcdef: hevc 1920x1080, aac 2ch, 600s" },
		"quality":  func(basis *sustainBasis) { basis.Quality = "re-encoded h264 640x360, aac 2ch" },
		"engine":   func(basis *sustainBasis) { basis.Engine = "output version 8" },
	} {
		other := deploy
		mutate(&other)
		if hard, _, _ := compareBases(other, deploy, true); !slices.Contains(hard, name) {
			t.Errorf("a deployment of other %s: hard %v, want it to name %s", name, hard, name)
		}
	}
	// Settings and network are refused before measuring, as before, saving the run.
	for name, mutate := range map[string]func(*sustainBasis){
		"settings": func(basis *sustainBasis) { basis.Settings = "page b; step 15s" },
		"network":  func(basis *sustainBasis) { basis.Network = "loopback" },
	} {
		preRun := sustainBasis{Settings: deploy.Settings, Network: "private-address", Host: "unknown", WorkerCPU: "undeclared", ClientCPU: "undeclared"}
		mutate(&preRun)
		if err := checkBaseline(baseline, 2, preRun); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a pre-run baseline of other %s: %v, want it refused naming %s", name, err, name)
		}
	}
	// A baseline whose label publishes a worker count its workers field
	// disagrees with is refused before measuring; one that agrees is not.
	preRun := sustainBasis{Settings: deploy.Settings, Network: "private-address", Host: "unknown", WorkerCPU: "undeclared", ClientCPU: "undeclared"}
	mislabeled := baseline
	mislabeled.Label = "G2 sustained conversions (2 worker(s) × unknown cores, client undeclared cores)"
	mislabeled.Detail = "2 worker(s) × unknown cores, client undeclared cores: sustained 3"
	if err := checkBaseline(mislabeled, 2, preRun); err == nil || !strings.Contains(err.Error(), "publishes 2 workers") {
		t.Errorf("a baseline publishing 2 workers with a workers field of 1: %v, want it refused", err)
	}
	agreeing := baseline
	agreeing.Label = "G2 sustained conversions (1 worker(s) × unknown cores, client undeclared cores)"
	agreeing.Detail = "1 worker(s) × unknown cores, client undeclared cores: sustained 3"
	if err := checkBaseline(agreeing, 2, preRun); err != nil {
		t.Errorf("a baseline whose published count agrees with its workers field was refused: %v", err)
	}
}

func TestCPUScalingLimitReadsCapacityEvidence(t *testing.T) {
	one, two := 1, 2
	full := gateRow{Workers: &one, Bottleneck: "admission", Refused: "machines-busy", RefusedCause: "cores",
		WorkerCapacity: []workerCapacity{{Worker: "worker-1", Cores: 8, Source: "assumed", Processors: 8}}}
	// A full-quota start (cores at its processors) and a learned figure both
	// reflect the full allotment: a cores refusal then bounds by cpu.
	if why := sideLimit("this run", full); why != "" {
		t.Errorf("a full-allotment cores refusal: %q, want no limit", why)
	}
	learned := full
	learned.WorkerCapacity = []workerCapacity{{Worker: "worker-1", Cores: 3, Source: "learned", Processors: 8}}
	if why := sideLimit("this run", learned); why != "" {
		t.Errorf("a learned cores refusal: %q, want no limit", why)
	}
	// No refusal bounds the count by admission at all.
	measured := gateRow{Workers: &one, Bottleneck: "workers"}
	if why := sideLimit("this run", measured); why != "" {
		t.Errorf("a measured worker bottleneck: %q, want no limit", why)
	}
	for name, mutate := range map[string]func(*gateRow){
		"an assumed half start": func(row *gateRow) {
			row.WorkerCapacity = []workerCapacity{{Worker: "worker-1", Cores: 4, Source: "assumed", Processors: 8}}
		},
		"a ceiling below the processors": func(row *gateRow) {
			row.WorkerCapacity = []workerCapacity{{Worker: "worker-1", Cores: 2, Source: "ceiling", Processors: 8}}
		},
	} {
		row := full
		mutate(&row)
		if why := sideLimit("this run", row); !strings.Contains(why, "below its full allotment") {
			t.Errorf("%s: %q, want it below the full allotment", name, why)
		}
	}
	half := full
	half.WorkerCapacity = []workerCapacity{{Worker: "worker-1", Cores: 4, Source: "assumed", Processors: 8}}
	if why := sideLimit("this run", half); !strings.Contains(why, "assumed at 4 of 8 processors") {
		t.Errorf("an assumed half start: %q, want its source and figures", why)
	}
	// The cause decides whether a refusal was for cores at all, whatever the capacities.
	for _, cause := range []string{"memory", "scratch", "unknown", ""} {
		row := full
		row.RefusedCause = cause
		if why := sideLimit("this run", row); !strings.Contains(why, "not cores") {
			t.Errorf("a machines-busy refusal of cause %q: %q, want not for cores", cause, why)
		}
	}
	// Missing evidence is a limit with its reason, on either side.
	noEvidence := full
	noEvidence.WorkerCapacity = nil
	if why := sideLimit("this run", noEvidence); !strings.Contains(why, "no worker capacity evidence") {
		t.Errorf("a cores refusal with no capacity lines: %q, want the missing evidence named", why)
	}
	short := full
	short.Workers = &two
	if why := sideLimit("this run", short); !strings.Contains(why, "capacity for 1 of its 2 workers") {
		t.Errorf("capacity evidence for one of two labeled workers: %q, want the shortfall named", why)
	}
	other := full
	other.Refused = "no-worker-running"
	if why := sideLimit("this run", other); !strings.Contains(why, "not a cores bound") {
		t.Errorf("a non-cores refusal: %q, want not a cores bound", why)
	}
	unrecorded := gateRow{Workers: &one, Bottleneck: "admission"}
	if why := sideLimit("this run", unrecorded); !strings.Contains(why, "no recorded reason") {
		t.Errorf("an admission bottleneck with no refusal: %q, want the unrecorded reason named", why)
	}
	// Across both runs: a baseline written before the evidence was recorded
	// limits the comparison by that fact alone, and a bounded baseline by its own.
	thisRow := gateRow{Workers: &two, Bottleneck: "unknown"}
	if why := cpuScalingLimit(thisRow, gateRow{Workers: &one}); !strings.Contains(why, "carries no bottleneck or capacity evidence") {
		t.Errorf("an older baseline without the fields: %q, want incomparable for missing evidence", why)
	}
	if why := cpuScalingLimit(thisRow, half); !strings.Contains(why, "the baseline's worker-1 capacity was assumed") {
		t.Errorf("a half-start baseline: %q, want the baseline's own limit", why)
	}
	if why := cpuScalingLimit(full, measured); why != "" {
		t.Errorf("full evidence on the bounded side against a measured baseline: %q, want no limit", why)
	}
	// The structured fields survive a results.json round trip and are read
	// back by name: a baseline file written by this runner limits identically.
	encoded, err := json.Marshal(half)
	if err != nil {
		t.Fatal(err)
	}
	var readback gateRow
	if err := json.Unmarshal(encoded, &readback); err != nil {
		t.Fatal(err)
	}
	if why := sideLimit("the baseline", readback); !strings.Contains(why, "the baseline's worker-1 capacity was assumed at 4 of 8 processors") {
		t.Errorf("a read-back half-start baseline: %q, want its structured limit", why)
	}
	text := comparabilityText([]string{"settings", "network"}, nil, sideLimit("this run", half))
	if !strings.Contains(text, "not proven cpu scaling: this run's worker-1 capacity was assumed at 4 of 8 processors, below its full allotment") {
		t.Errorf("comparability %q does not state its limit", text)
	}
}

func TestCapacityAndRefusalEvidenceFromLogRecords(t *testing.T) {
	log := `worker-1  | {"msg":"transcode capacity","cores":4,"source":"assumed","processors":8}
worker-2  | {"msg":"transcode capacity","cores":2.7,"source":"ceiling","processors":8}
worker-1  | {"msg":"transcode capacity moved","before":4,"after":6.5,"source":"learned"}
stream    | {"msg":"a Play was refused","title":"t-1","reason":"machines-busy","cause":"every worker is busy","fix":"add a worker"}
stream    | {"msg":"a Play was refused","title":"other","reason":"machines-busy","cause":"every worker's memory budget is taken by the conversions it runs","fix":"add a worker"}
`
	records := parseLogText(log)
	caps := workerCapacities(records)
	if len(caps) != 2 || caps[0] != (workerCapacity{Worker: "worker-1", Cores: 6.5, Source: "learned", Processors: 8}) ||
		caps[1] != (workerCapacity{Worker: "worker-2", Cores: 2.7, Source: "ceiling", Processors: 8}) {
		t.Errorf("capacities are %+v, want worker-1 learned to 6.5 of 8 and worker-2 ceiling at 2.7 of 8", caps)
	}
	if got := capacitiesText(caps); !strings.Contains(got, "worker-1 learned 6.50 of 8 processors") {
		t.Errorf("capacities text %q does not state worker-1's learned figure", got)
	}
	// Only this run's titles bound it: the other title's memory refusal is not its own.
	if reason, cause := refusalEvidence(records, 0, map[string]bool{"t-1": true}); reason != "machines-busy" || cause != "cores" {
		t.Errorf("refusal evidence is %q/%q, want machines-busy for cores", reason, cause)
	}
	if reason, cause := refusalEvidence(records, 0, map[string]bool{"t-1": true, "other": true}); reason != "machines-busy" || cause != "memory" {
		t.Errorf("refusal evidence over both titles is %q/%q, want the memory cause to win", reason, cause)
	}
	// Text-handler lines cut the same way, fractional cores kept.
	textLog := "time=2026-12-12T10:00:00Z level=INFO msg=\"transcode capacity\" cores=2.72 source=ceiling processors=8\n" +
		"time=2026-12-12T10:01:00Z level=INFO msg=\"transcode capacity moved\" before=8 after=5 source=learned\n"
	textCaps := workerCapacities(parseLogText(textLog))
	if len(textCaps) != 1 || textCaps[0].Cores != 5 || textCaps[0].Source != "learned" || textCaps[0].Processors != 8 {
		t.Errorf("text capacities are %+v, want one learned figure of 5 over 8 processors", textCaps)
	}
	// The bottleneck kind is read off the sentence the gate itself wrote.
	if bottleneckKind("admission: the server refused the next stream (machines-busy)") != "admission" ||
		bottleneckKind("workers: each at 90% of its cap") != "workers" || bottleneckKind("no colon here") != "unknown" {
		t.Error("bottleneck kinds are not read from the gate's own sentences")
	}
}

// Two workers, the assumed-half one logged first and the learned one last:
// keyed by worker, the half figure survives and limits the comparison.
// Unlabeled, the same figures are missing evidence, never full allotment.
func TestCapacityEvidenceMustNameEveryWorker(t *testing.T) {
	two := 2
	identified := `{"msg":"transcode capacity","worker":"w-a","cores":4,"source":"assumed","processors":8}
{"msg":"transcode capacity","worker":"w-b","cores":4,"source":"assumed","processors":8}
{"msg":"transcode capacity moved","worker":"w-b","before":4,"after":6,"source":"learned"}
`
	caps := workerCapacities(parseLogText(identified))
	if len(caps) != 2 || caps[0].Worker != "w-a" || caps[0].Source != "assumed" || caps[0].Cores != 4 ||
		caps[1].Worker != "w-b" || caps[1].Source != "learned" || caps[1].Cores != 6 {
		t.Fatalf("identified capacities are %+v, want w-a assumed at 4 and w-b learned to 6", caps)
	}
	row := gateRow{Workers: &two, Bottleneck: "admission", Refused: "machines-busy", RefusedCause: "cores", WorkerCapacity: caps}
	if why := sideLimit("this run", row); !strings.Contains(why, "this run's w-a capacity was assumed at 4 of 8 processors, below its full allotment") {
		t.Errorf("a half worker behind a learned one: %q, want incomparable for w-a", why)
	}
	unlabeled := `{"msg":"transcode capacity","cores":4,"source":"assumed","processors":8}
{"msg":"transcode capacity","cores":4,"source":"assumed","processors":8}
{"msg":"transcode capacity moved","before":4,"after":6,"source":"learned"}
`
	merged := workerCapacities(parseLogText(unlabeled))
	if len(merged) != 1 || merged[0].Worker != "" || merged[0].Source != "learned" {
		t.Fatalf("unlabeled capacities are %+v, want one unnamed learned figure", merged)
	}
	row.WorkerCapacity = merged
	if why := sideLimit("this run", row); !strings.Contains(why, "naming no worker") {
		t.Errorf("unlabeled capacity for two workers: %q, want missing-evidence incomparable", why)
	}
	one := 1
	row.Workers = &one
	if why := sideLimit("this run", row); !strings.Contains(why, "naming no worker") {
		t.Errorf("unlabeled capacity for one worker: %q, want missing-evidence incomparable", why)
	}
	// Pod-named lines key their workers the same way, and every worker qualifying passes.
	podNamed := `{"msg":"transcode capacity","pod":"worker-a","cores":6,"source":"learned","processors":8}
{"msg":"transcode capacity moved","pod":"worker-a","before":4,"after":6,"source":"learned"}
{"msg":"transcode capacity","pod":"worker-b","cores":8,"source":"assumed","processors":8}
`
	podCaps := workerCapacities(parseLogText(podNamed))
	row.Workers, row.WorkerCapacity = &two, podCaps
	if why := sideLimit("this run", row); why != "" {
		t.Errorf("two pod-named workers at full allotment: %q, want no limit", why)
	}
}

// One log file per deployment worker pod, labeled with its worker: each
// file's capacity lines credit that worker, so one full-allotment worker
// cannot cover an assumed-half one; the same files unlabeled credit nobody.
func TestLabeledLogFilesCreditCapacityToTheirWorker(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	full := write("a.log", `{"msg":"transcode capacity","cores":8,"source":"assumed","processors":8}`+"\n")
	half := write("b.log", `{"msg":"transcode capacity","cores":4,"source":"assumed","processors":8}`+"\n")
	learnedB := write("b2.log", `{"msg":"transcode capacity","cores":4,"source":"assumed","processors":8}
{"msg":"transcode capacity moved","before":4,"after":6,"source":"learned"}
`)
	two := 2
	rowFor := func(caps []workerCapacity) gateRow {
		return gateRow{Workers: &two, Bottleneck: "admission", Refused: "machines-busy", RefusedCause: "cores", WorkerCapacity: caps}
	}
	capsOf := func(specs ...string) []workerCapacity {
		text, err := readLogs(specs)
		if err != nil {
			t.Fatal(err)
		}
		return workerCapacities(parseLogText(text))
	}
	caps := capsOf("worker-a="+full, "worker-b="+half)
	if len(caps) != 2 || caps[0].Worker != "worker-a" || caps[0].Cores != 8 || caps[1].Worker != "worker-b" || caps[1].Cores != 4 {
		t.Fatalf("labeled capacities are %+v, want worker-a full at 8 and worker-b assumed at 4", caps)
	}
	if why := sideLimit("this run", rowFor(caps)); !strings.Contains(why, "this run's worker-b capacity was assumed at 4 of 8 processors, below its full allotment") {
		t.Errorf("one full and one half worker: %q, want incomparable for worker-b", why)
	}
	if why := sideLimit("this run", rowFor(capsOf("worker-a="+full, "worker-b="+learnedB))); why != "" {
		t.Errorf("both workers at full allotment: %q, want a cpu-scaling verdict", why)
	}
	if why := sideLimit("this run", rowFor(capsOf(full, half))); !strings.Contains(why, "naming no worker") {
		t.Errorf("the same files unlabeled: %q, want missing-evidence incomparable", why)
	}
	// The label syntax: plain paths name no worker, a repeated label is refused.
	if label, path := logFileOf("worker-a=/x/a.log"); label != "worker-a" || path != "/x/a.log" {
		t.Errorf("logFileOf labeled is %q/%q, want worker-a and /x/a.log", label, path)
	}
	if label, path := logFileOf("/x/a.log"); label != "" || path != "/x/a.log" {
		t.Errorf("logFileOf plain is %q/%q, want no label and the path", label, path)
	}
	set := runOptions{Target: "http://localhost:8420", TokenFile: filepath.Join(dir, "tv.token"), Out: filepath.Join(dir, "out"),
		Starts: 1, ResumeTrials: 1, Timeout: time.Minute, Gates: []string{"g2"}, Workers: 2, FilmsDir: dir,
		Logs: []string{"worker-a=" + full, "worker-a=" + half}}
	set.defaults()
	if err := set.validate(); err == nil || !strings.Contains(err.Error(), "worker-a\" twice") {
		t.Errorf("one worker labeled twice: %v, want it refused", err)
	}
	set.Logs = []string{"worker-a="}
	if err := set.validate(); err == nil || !strings.Contains(err.Error(), "no file") {
		t.Errorf("a label with no file: %v, want it refused", err)
	}
}

func TestSustainVerdictReadsTwoAgainstOne(t *testing.T) {
	cases := []struct {
		two, one       int
		twoMax, oneMax bool
		want           string
	}{
		{9, 5, false, false, "pass"},
		{8, 5, false, false, "miss"},
		{8, 5, true, false, "insufficient"},
		{9, 5, false, true, "incomparable"},
		{4, 0, false, false, "incomparable"},
	}
	if got, _ := sustainVerdict(9, 5, false, false, 3*time.Minute); got != "insufficient" {
		t.Errorf("a 3-minute hold at 1.8: %s, want insufficient (the gate holds 20 minutes)", got)
	}
	if got, _ := sustainVerdict(9, 5, false, true, sustainHold-time.Second); got != "insufficient" {
		t.Errorf("a short hold against a floor baseline: %s, want insufficient before anything else", got)
	}
	// With no baseline a short hold is insufficient too, not an unjudged count.
	if got := loneVerdict(sustainHold - time.Second); got != "insufficient" {
		t.Errorf("a lone hold under 20 minutes: %s, want insufficient", got)
	}
	if got := loneVerdict(sustainHold); got != "no-gate" {
		t.Errorf("a lone 20-minute hold: %s, want no-gate", got)
	}
	for _, each := range cases {
		if got, _ := sustainVerdict(each.two, each.one, each.twoMax, each.oneMax, sustainHold); got != each.want {
			t.Errorf("%d against %d (max %t/%t): %s, want %s", each.two, each.one, each.twoMax, each.oneMax, got, each.want)
		}
	}
}

// The samples here are synthetic instants and tick counts.
func TestBottleneckRestsOnTheFailingStep(t *testing.T) {
	two := workerLabels(2)
	base := time.Unix(1000, 0)
	samples := []cpuSample{
		{At: base, WorkerTicks: map[string]int64{"worker-1": 0, "worker-2": 0}, ClientTicks: 0},
		{At: base.Add(10 * time.Second), WorkerTicks: map[string]int64{"worker-1": 1900, "worker-2": 1800}, ClientTicks: 500},
		{At: base.Add(20 * time.Second), WorkerTicks: map[string]int64{"worker-1": 2000, "worker-2": 1900}, ClientTicks: 600},
		{At: base.Add(21 * time.Second), WorkerTicks: map[string]int64{"worker-1": 2000, "worker-2": 1900}, ClientTicks: -1},
	}
	busy := useBetween(samples, base, base.Add(10*time.Second), two)
	if !busy.measured() || busy.Workers["worker-1"] != 1.9 || busy.Workers["worker-2"] != 1.8 {
		t.Fatalf("use through the failing step is %+v, want worker-1 1.90 and worker-2 1.80 cores, each its own", busy)
	}
	rebuffered := sustainAttempt{Count: 3, Reason: "rebuffer"}
	if got := bottleneckOf(2, 4, busy, rebuffered, true, 3); !strings.HasPrefix(got, "workers:") {
		t.Errorf("workers at 92%% of cap: %q, want workers", got)
	}
	idle := useBetween(samples, base.Add(10*time.Second), base.Add(20*time.Second), two)
	if got := bottleneckOf(2, 4, idle, rebuffered, true, 3); !strings.HasPrefix(got, "unknown:") {
		t.Errorf("workers at 5%% of cap with warnings: %q, want unknown", got)
	}
	if got := bottleneckOf(2, 4, idle, sustainAttempt{Count: 3, Reason: "play-refused-machines-busy"}, true, 0); !strings.HasPrefix(got, "admission:") {
		t.Errorf("the server refused the next stream: %q, want admission", got)
	}
	if got := bottleneckOf(2, 0, busy, sustainAttempt{}, false, 0); !strings.HasPrefix(got, "unknown:") {
		t.Errorf("no failed step: %q, want unknown", got)
	}
	// The player gone at the end leaves its use as last measured, not zero.
	whole := useBetween(samples, base, base.Add(21*time.Second), two)
	if whole.ClientCores < 0.29 || whole.ClientCores > 0.31 {
		t.Errorf("client over the whole run is %.3f cores, want 0.30 from the samples that found it", whole.ClientCores)
	}
	// Three declared, two observed: the third is unknown, never averaged away.
	three := useBetween(samples, base, base.Add(10*time.Second), workerLabels(3))
	if three.measured() {
		t.Error("workers counted measured with one of three unread")
	}
	if got := three.workersText(); !strings.Contains(got, "worker-3 unknown") || !strings.Contains(got, "worker-1 1.90 cores") {
		t.Errorf("per-worker use reads %q, want each measured worker's own cores and worker-3 unknown", got)
	}
	if got := bottleneckOf(2, 0, three, rebuffered, true, 5); !strings.HasPrefix(got, "unknown:") {
		t.Errorf("unmeasured workers: %q, want unknown", got)
	}
	// One worker busy and one idle is no worker bottleneck.
	uneven := cpuUse{Labels: two, Workers: map[string]float64{"worker-1": 1.95, "worker-2": 0.2}, Seconds: 10}
	if got := bottleneckOf(2, 0, uneven, rebuffered, true, 0); !strings.HasPrefix(got, "unknown:") {
		t.Errorf("one busy worker of two: %q, want unknown", got)
	}
	if got := workerLabels(1); len(got) != 1 || got[0] != "worker" {
		t.Errorf("one declared worker is labelled %v, want devserver's lone \"worker\"", got)
	}
}

func TestWorkersAndEngineAreWhatTheRunDeclared(t *testing.T) {
	started := map[string]startedProcess{"worker-1": {PID: 1}, "worker-2": {PID: 2}}
	if !sameLabels(started, workerLabels(2)) {
		t.Error("two declared workers, both started, were refused")
	}
	extra := map[string]startedProcess{"worker-1": {PID: 1}, "worker-2": {PID: 2}, "worker-3": {PID: 3}}
	if sameLabels(started, workerLabels(1)) || sameLabels(map[string]startedProcess{"worker-1": {PID: 1}}, workerLabels(2)) || sameLabels(extra, workerLabels(2)) {
		t.Error("a started set other than the declared one was accepted")
	}
	records := parseLogText(recoveryLog + `stream    | {"msg":"a conversion job was queued","job":80,"spec":"s5","playback":"pb-8","start":0,"output_version":8}` + "\n")
	if got := outputVersions(records, map[string]bool{"pb-1": true, "pb-other": true}); len(got) != 1 || got[0] != "7" {
		t.Errorf("one engine's jobs read as %v, want [7]", got)
	}
	if got := outputVersions(records, map[string]bool{"pb-1": true, "pb-8": true}); len(got) != 2 {
		t.Errorf("two engines' jobs read as %v, want both", got)
	}
}

func TestMediaIsTheFilmsThemselves(t *testing.T) {
	states := map[string]fileState{
		"Cold 1 (2026).mkv": {Sum: "aa"}, "Cold 2 (2026).mkv": {Sum: "bb"}, "Cold 2 (2026).fr.srt": {Sum: "cc"},
		"Other (2026).mkv": {Sum: "dd"},
	}
	first, err := mediaDigest(states, []string{"Cold 2", "Cold 1"})
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := mediaDigest(states, []string{"Cold 1", "Cold 2"}); again != first {
		t.Errorf("the same films in another order digest to %s and %s", first, again)
	}
	// The same names over other bytes are other media.
	changed := map[string]fileState{"Cold 1 (2026).mkv": {Sum: "aa"}, "Cold 2 (2026).mkv": {Sum: "ee"}}
	if other, _ := mediaDigest(changed, []string{"Cold 1", "Cold 2"}); other == first {
		t.Error("films of other content digested alike")
	}
	if _, err := mediaDigest(states, []string{"Cold 3"}); err == nil {
		t.Error("a film with no original was given a digest")
	}
	twice := map[string]fileState{"Cold 1 (2026).mkv": {Sum: "aa"}, "v2/Cold 1 (2026).mp4": {Sum: "ab"}}
	if _, err := mediaDigest(twice, []string{"Cold 1"}); err == nil {
		t.Error("a film with two originals was given a digest")
	}
}

func TestWorkerCapsMustBeWhatWasDeclared(t *testing.T) {
	for _, each := range []struct {
		caps     map[string]string
		declared string
		want     string
	}{
		{map[string]string{"worker-1": "2.00", "worker-2": "2.00"}, "2.00", "2.00"},
		{map[string]string{"worker-1": "2.00", "worker-2": "2.00"}, "undeclared", "2.00"},
		{map[string]string{"worker-1": "uncapped", "worker-2": "uncapped"}, "2.00", ""},
		{map[string]string{"worker-1": "2.00", "worker-2": "3.00"}, "2.00", ""},
		{map[string]string{"worker-1": "2.00", "worker-2": "3.00"}, "undeclared", ""},
		{map[string]string{"worker-1": "2.00", "worker-2": "unknown"}, "2.00", ""},
	} {
		if got := capsAsDeclared(each.caps, each.declared); got != each.want {
			t.Errorf("caps %v declared %s: %q, want %q", each.caps, each.declared, got, each.want)
		}
	}
	// This test's own process: its cap is read from the kernel, whatever it is.
	if got := cgroupCores(os.Getpid()); got == "unknown" {
		t.Errorf("this process's cgroup cap could not be read")
	}
}

func TestOnlyADevserverLogProvesTheRigOff(t *testing.T) {
	for name, each := range map[string]struct {
		log         string
		rig, notRig bool
	}{
		"a deployment's own log": {`{"msg":"transcode started","job":1}`, false, false},
		"a devserver, rig off":   {recoveryLog, false, true},
		"a devserver, rig on":    {"worker-1 pid=4 start=9 rig-slow-worker: on\n", true, false},
	} {
		rig, notRig := rigEvidence(each.log)
		if rig != each.rig || notRig != each.notRig {
			t.Errorf("%s: rig %t, not rig %t; want %t, %t", name, rig, notRig, each.rig, each.notRig)
		}
	}
	if got, note := deploymentVerdict(runOptions{}, "pass"); got != unverifiedVerdict || !strings.Contains(note, "measured pass") {
		t.Errorf("a pass with no proof the rig is off: %s (%q), want %s keeping the measured verdict", got, note, unverifiedVerdict)
	}
	if got, _ := deploymentVerdict(runOptions{NotRig: true}, "miss"); got != "miss" {
		t.Errorf("a miss on a devserver without the rig: %s, want miss", got)
	}
	if problems := runProblems(report{Gates: []gateRow{{ID: "g3-recovery", Verdict: unverifiedVerdict}}}, false); len(problems) != 1 {
		t.Errorf("an unverified verdict made problems %v, want it to keep the run from exiting clean", problems)
	}
}

func TestPickedSoundIsTheOnePlaying(t *testing.T) {
	version := titleVersion{Tracks: []trackInfo{{ID: "a0", Kind: "audio", Language: "eng"}, {ID: "a1", Kind: "audio", Language: "fre"}}}
	french := library.NormalizeLanguage("fre")
	if got := uniqueLanguage(version, "a1"); got != french {
		t.Errorf("the picked French track's language is %q, want %q", got, french)
	}
	same := titleVersion{Tracks: []trackInfo{{ID: "a0", Kind: "audio", Language: "fre"}, {ID: "a1", Kind: "audio", Language: "fr"}}}
	if got := uniqueLanguage(same, "a1"); got != "" {
		t.Errorf("a language two tracks share was taken as telling: %q", got)
	}
	if !playsPicked([]string{"fre"}, french) || !playsPicked([]string{"fr"}, french) || playsPicked([]string{"eng"}, french) || playsPicked(nil, french) || playsPicked([]string{"fre"}, "") {
		t.Error("the playing track's language is not compared with the pick's")
	}
}

func TestPublishedValuesAreNormalized(t *testing.T) {
	for target, want := range map[string]string{
		"http://localhost:8420": "loopback", "http://127.0.0.1:8420": "loopback", "http://[::1]:1": "loopback",
		"https://10.1.2.3": "private-address", "https://films.example.test": "named-host", "https://8.8.8.8": "public-address",
	} {
		if got := networkClass(target); got != want {
			t.Errorf("%s: %q, want %q", target, got, want)
		}
	}
	for text, want := range map[string]string{"": "undeclared", "2.72": "2.72", "1": "1.00", " 0.5 ": "0.50", "uncapped": "uncapped"} {
		if got, err := normalizeCores(text); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", text, got, err, want)
		}
	}
	for _, text := range []string{"2 cores on films-host", "-1", "0", "NaN", "Inf"} {
		if got, err := normalizeCores(text); err == nil {
			t.Errorf("%q was published as %q, want it refused", text, got)
		}
	}
}

func TestPickTracksChoosesSoundAndInFileText(t *testing.T) {
	version := titleVersion{Tracks: []trackInfo{
		{ID: "a0", Kind: "audio"},
		{ID: "a1", Kind: "audio"},
		{ID: "s-beside", Kind: "subtitle", Text: true, Beside: true},
		{ID: "s-inside", Kind: "subtitle", Text: true},
		{ID: "s-image", Kind: "subtitle"},
	}}
	audio, subtitle, err := pickTracks(version)
	if err != nil {
		t.Fatal(err)
	}
	if audio != "a1" || subtitle != "s-inside" {
		t.Errorf("picks are %q/%q, want the last (not the default) sound and the in-file text", audio, subtitle)
	}
	besideOnly := titleVersion{Tracks: []trackInfo{{ID: "a0", Kind: "audio"}, {ID: "s-beside", Kind: "subtitle", Text: true, Beside: true}}}
	if _, _, err := pickTracks(besideOnly); err == nil {
		t.Error("a film with only a beside subtitle was accepted for picking")
	}
}

func TestGateValidationForRecoveryAndSustain(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "server.log")
	base := runOptions{
		Target: "http://localhost:8420", TokenFile: filepath.Join(t.TempDir(), "tv.token"),
		Out: filepath.Join(t.TempDir(), "out"), Starts: 1, ResumeTrials: 1, Timeout: time.Minute,
	}
	set := base
	set.Gates = []string{"g2"}
	set.defaults()
	set.Workers = 2
	set.FilmsDir = t.TempDir()
	if err := set.validate(); err == nil {
		t.Error("the sustain gate stands without the log that proves its streams cold")
	}
	set.Logs = []string{logFile}
	noFilms := set
	noFilms.FilmsDir = ""
	if err := noFilms.validate(); err == nil {
		t.Error("the sustain gate stands without the films that identify its media")
	}
	if err := set.validate(); err != nil {
		t.Errorf("a declared sustain run is refused: %v", err)
	}
	set = base
	set.Gates = []string{"g3"}
	set.Logs = []string{logFile}
	set.defaults()
	if err := set.validate(); err == nil {
		t.Error("the recovery gate stands without a kill mode: an empty flag must never kill by pid")
	}
	set.KillMode = "devserver"
	if err := set.validate(); err != nil {
		t.Errorf("a devserver recovery run is refused: %v", err)
	}
	remote := set
	remote.Target = "https://films.example.test"
	if err := remote.validate(); err == nil {
		t.Error("devserver kills were allowed against a target off this host")
	}
	set.KillMode = "command"
	if err := set.validate(); err == nil {
		t.Error("command mode stands without --kill-command")
	}
	set.KillCommand = "kubectl delete pod {pod}"
	if err := set.validate(); err != nil {
		t.Errorf("a command recovery run is refused: %v", err)
	}
}

func TestRigVerdictIsNeverAGateVerdict(t *testing.T) {
	for _, each := range []struct {
		samples, failures int
		want              string
	}{{3, 0, "rig-validated"}, {10, 0, "rig-validated"}, {3, 1, "rig-failed"}, {0, 0, "rig-failed"}} {
		if got := rigVerdict(each.samples, each.failures); got != each.want {
			t.Errorf("%d samples, %d failures: %s, want %s", each.samples, each.failures, got, each.want)
		}
	}
}

// A playback on separate streams has a sound job beside its picture job, logged alike but for its kind, in either
// order. The kill and the cold re-encode check are the picture's.
func TestTheKillAndTheColdCheckArePicturesNotSounds(t *testing.T) {
	queued := func(job, kind string) string {
		return `stream    | {"msg":"a conversion job was queued","job":` + job + `,"spec":"s` + job + `","playback":"pb-1","start":0,"kind":"` + kind + `"}` + "\n"
	}
	started := func(job, copied string) string {
		return `worker-1  | {"msg":"transcode started","job":` + job + `,"worker":"w1","spec":"s` + job + `","helper":false,"copy":` + copied + `}` + "\n"
	}
	picture, sound := queued("41", "muxed")+started("41", "false"), queued("42", "audio")+started("42", "true")
	for name, log := range map[string]string{"sound asked first": sound + picture, "sound asked last": picture + sound} {
		records := parseLogText(log)
		if holder := currentHolder(records, "pb-1"); holder.JobID != "41" {
			t.Errorf("%s: the holder to kill is job %q, want the picture's 41", name, holder.JobID)
		}
		if why := coldReencode(records, "pb-1"); why != "" {
			t.Errorf("%s: a cold picture re-encode reads %q", name, why)
		}
	}
}
