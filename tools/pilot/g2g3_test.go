// The recovery and sustain gates' rules, proved without a deployment: which
// job a playback's holder is and who took it over, how a trial's timeline
// is classified and the gate judged, which processes may be killed, and
// when two sustain runs may be compared. Nothing here measures a duration
// against a bound.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recoveryLog is a devserver log shaped as the server writes it: the
// playback's first job, a seek's newer job (the current holder), a helper,
// and an unrelated playback's job on the same worker.
const recoveryLog = `worker-1 pid=4101 start=9001
worker-2 pid=4102 start=9002
stream    | {"level":"INFO","msg":"a conversion job was queued","job":41,"spec":"s1","playback":"pb-1","state":"queued","start":0}
worker-2  | {"level":"INFO","msg":"transcode started","job":41,"worker":"w2","spec":"s1","helper":false,"copy":false}
stream    | {"level":"INFO","msg":"a conversion job was queued","job":42,"spec":"s1","playback":"pb-1","state":"queued","start":30}
worker-1  | {"level":"INFO","msg":"transcode started","job":42,"worker":"w1","spec":"s1","helper":false,"copy":false}
worker-2  | {"level":"INFO","msg":"transcode ended","job":41,"worker":"w2"}
worker-2  | {"level":"INFO","msg":"transcode started","job":43,"worker":"w2","spec":"s1","helper":true,"copy":false}
stream    | {"level":"INFO","msg":"a conversion job was queued","job":50,"spec":"s9","playback":"pb-other","state":"queued","start":0}
worker-2  | {"level":"INFO","msg":"transcode started","job":50,"worker":"w2","spec":"s9","helper":false,"copy":true}
`

func TestCurrentHolderIsTheLatestRunningHostStart(t *testing.T) {
	records := parseLogText(recoveryLog)
	holder := currentHolder(records, "pb-1")
	if !holder.Found || holder.JobID != "42" || holder.Worker != "w1" || holder.Label != "worker-1" || holder.Spec != "s1" || holder.Copy {
		t.Fatalf("holder is %+v, want the seek's job 42 on w1 (not the first start, not the helper)", holder)
	}
	ended := parseLogText(recoveryLog + `worker-1  | {"level":"INFO","msg":"transcode ended","job":42,"worker":"w1"}` + "\n")
	if got := currentHolder(ended, "pb-1"); got.Found {
		t.Errorf("a finished job is still the holder: %+v", got)
	}
	if got := currentHolder(records, "pb-none"); got.Found {
		t.Errorf("a playback with no job found a holder: %+v", got)
	}
	// A text-handler line (a collected deployment log) cuts the same way.
	text := parseLogText(`time=x level=INFO msg="a conversion job was queued" job=7 playback=pb-t spec=st` + "\n" +
		`time=x level=INFO msg="transcode started" job=7 worker=wt spec=st helper=false copy=true` + "\n")
	if got := currentHolder(text, "pb-t"); !got.Found || got.Worker != "wt" || !got.Copy {
		t.Errorf("text-format holder is %+v, want wt copying", got)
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
worker-2  | {"msg":"transcode started","job":44,"worker":"w2","spec":"s1","helper":false,"copy":false}`, "44"},
		{"the same job started again elsewhere", `worker-2  | {"msg":"transcode started","job":42,"worker":"w2","spec":"s1","helper":false}`, "42"},
		{"the killed worker's respawn under its label", `stream    | {"msg":"a conversion job was queued","job":44,"spec":"s1","playback":"pb-1"}
worker-1  | {"msg":"transcode started","job":44,"worker":"w1-new","spec":"s1","helper":false}`, ""},
		{"a helper", `worker-2  | {"msg":"transcode started","job":45,"worker":"w2","spec":"s1","helper":true}`, ""},
		{"another playback's job", `worker-2  | {"msg":"transcode started","job":50,"worker":"w2","spec":"s9","helper":false}`, ""},
		{"a different spec", `stream    | {"msg":"a conversion job was queued","job":44,"spec":"s2","playback":"pb-1"}
worker-2  | {"msg":"transcode started","job":44,"worker":"w2","spec":"s2","helper":false}`, ""},
	}
	for _, each := range cases {
		got := takeover(parseLogText(recoveryLog+each.after+"\n"), from, "pb-1", killed)
		if got.JobID != each.want {
			t.Errorf("%s: takeover is %+v, want job %q", each.name, got, each.want)
		}
	}
	// A start logged before the kill is not a takeover of it.
	early := parseLogText(recoveryLog + `worker-2  | {"msg":"transcode started","job":42,"worker":"w2","spec":"s1","helper":false}` + "\n")
	if got := takeover(early, len(early), "pb-1", killed); got.Found {
		t.Errorf("a start before the kill counted as its takeover: %+v", got)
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
	records := parseLogText(recoveryLog + `stream    | {"msg":"a playback joined a conversion job","job":42,"playback":"pb-warm"}` + "\n")
	for playback, want := range map[string]string{"pb-1": "", "pb-other": "copy", "pb-warm": "warm", "pb-none": "warm"} {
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

// recovered is a trial that stalled after the kill at 10 000 and presented
// its next frame at 13 500, its place, sound and cue confirmed.
func recovered() (recoverOutcome, trialFacts) {
	out := recoverOutcome{
		PlaybackID: "pb-1", Delivery: "hls", PictureSent: "re-encoded", SelectedAudio: "a0", SelectedSub: "s0",
		KillAt: 10000, Stalls: []stallSpan{{StartAt: 11000, StartMedia: 40.0, ResumeAt: 13500, ResumeMedia: 40.04}},
		AudioMeasured: true, AudioAtStall: 100, AudioAfter: 900, CueCovers: true, CueMatches: true, CueText: "inside 20",
	}
	facts := trialFacts{AudioID: "a0", SubtitleID: "s0", Workers: 2,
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
		{"resumed with no takeover in the log", func(_ *recoverOutcome, f *trialFacts, _ *string) { f.Takeover = jobHolder{} }, "fail", "takeover-not-in-log"},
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
	basis := sustainBasis{Media: "hevc 1280x720", Quality: "re-encoded h264 1280x720", Settings: "page a; step 15s",
		Network: "loopback", WorkerCPU: "2.00", ClientCPU: "4.00"}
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
	for name, change := range map[string]func(*sustainBasis){
		"media":   func(b *sustainBasis) { b.Media = "hevc 1920x1080" },
		"quality": func(b *sustainBasis) { b.Quality = "re-encoded h264 640x360" },
	} {
		other := basis
		change(&other)
		if differ := other.mismatches(basis, true); len(differ) != 1 || !strings.HasPrefix(differ[0], name) {
			t.Errorf("measured %s differing: %v, want it named", name, differ)
		}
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
	for _, each := range cases {
		if got, _ := sustainVerdict(each.two, each.one, each.twoMax, each.oneMax, sustainHold); got != each.want {
			t.Errorf("%d against %d (max %t/%t): %s, want %s", each.two, each.one, each.twoMax, each.oneMax, got, each.want)
		}
	}
}

func TestBottleneckRestsOnTheFailingStep(t *testing.T) {
	base := time.Unix(1000, 0)
	samples := []cpuSample{
		{At: base, WorkerTicks: map[string]int64{"worker-1": 0, "worker-2": 0}, ClientTicks: 0},
		{At: base.Add(10 * time.Second), WorkerTicks: map[string]int64{"worker-1": 1900, "worker-2": 1800}, ClientTicks: 500},
		{At: base.Add(20 * time.Second), WorkerTicks: map[string]int64{"worker-1": 2000, "worker-2": 1900}, ClientTicks: 600},
		{At: base.Add(21 * time.Second), WorkerTicks: map[string]int64{"worker-1": 2000, "worker-2": 1900}, ClientTicks: -1},
	}
	busy := useBetween(samples, base, base.Add(10*time.Second), 2)
	if !busy.WorkersMeasured || busy.WorkerCores < 1.84 || busy.WorkerCores > 1.86 {
		t.Fatalf("use through the failing step is %+v, want 1.85 cores each", busy)
	}
	rebuffered := sustainAttempt{Count: 3, Reason: "rebuffer"}
	if got := bottleneckOf(2, 4, busy, rebuffered, true, 3); !strings.HasPrefix(got, "workers:") {
		t.Errorf("workers at 92%% of cap: %q, want workers", got)
	}
	idle := useBetween(samples, base.Add(10*time.Second), base.Add(20*time.Second), 2)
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
	whole := useBetween(samples, base, base.Add(21*time.Second), 2)
	if whole.ClientCores < 0.29 || whole.ClientCores > 0.31 {
		t.Errorf("client over the whole run is %.3f cores, want 0.30 from the samples that found it", whole.ClientCores)
	}
	oneWorker := useBetween(samples, base, base.Add(10*time.Second), 3)
	if oneWorker.WorkersMeasured {
		t.Error("workers counted measured with one of three unread")
	}
	if got := bottleneckOf(2, 0, oneWorker, rebuffered, true, 5); !strings.HasPrefix(got, "unknown:") {
		t.Errorf("unmeasured workers: %q, want unknown", got)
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
	if err := set.validate(); err == nil {
		t.Error("the sustain gate stands without the log that proves its streams cold")
	}
	set.Logs = []string{logFile}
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
