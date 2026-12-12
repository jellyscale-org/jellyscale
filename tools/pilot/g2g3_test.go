// The recovery and sustain gates' own arithmetic, proved without a
// deployment: the log's job-claim records naming the holder, the pid a
// capped worker runs under, the buckets a trial falls in, and the ratio
// two sustain runs are read against. Nothing here measures a duration
// against a bound.
package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const holderLog = `
worker-2 pid=4101
worker-1 pid=4102
worker-2  | {"time":"2026-12-12T00:00:01Z","level":"INFO","msg":"a conversion job was queued","job":42,"replica":"stream-abc","spec":"deadbeef","playback":"pb-1","state":"queued","start":0}
worker-1  | {"time":"2026-12-12T00:00:03Z","level":"INFO","msg":"transcode started","job":42,"worker":"uuid-host","spec":"deadbeef","helper":false,"state":"active"}
worker-2  | {"time":"2026-12-12T00:00:04Z","level":"INFO","msg":"transcode started","job":42,"worker":"uuid-helper","spec":"deadbeef","helper":true,"state":"active"}
stream    | {"time":"2026-12-12T00:00:20Z","level":"WARN","msg":"a conversion is falling behind real time; its playback ends if it stays behind","playback":"pb-1","job":42}
api       | {"time":"2026-12-12T00:00:30Z","level":"WARN","msg":"a conversion fell behind real time and its playback ended","playback":"pb-1","job":42}
time=2026-12-12T00:00:40Z level=INFO msg="transcode started" job=99 worker=uuid-text helper=false state=active
`

func TestLogRecordsNameTheHolderAndItsTakeover(t *testing.T) {
	records := parseLogText(holderLog)
	holder := holderForPlayback(records, "pb-1")
	if !holder.Found || holder.JobID != 42 || holder.Worker != "uuid-host" || holder.Label != "worker-1" {
		t.Fatalf("holder is %+v, want job 42 on uuid-host at worker-1 (never the helper)", holder)
	}
	if got := holderForPlayback(records, "pb-other"); got.Found {
		t.Errorf("an unqueued playback found a holder: %+v", got)
	}
	if got := takeoverWorker(records, 42, "uuid-host"); got != "" {
		t.Errorf("takeover before any second host start is %q, want none (the helper start is not one)", got)
	}
	withTakeover := holderLog + `worker-2  | {"time":"2026-12-12T00:01:00Z","level":"INFO","msg":"transcode started","job":42,"worker":"uuid-survivor","helper":false,"state":"active"}` + "\n"
	if got := takeoverWorker(parseLogText(withTakeover), 42, "uuid-host"); got != "uuid-survivor" {
		t.Errorf("takeover is %q, want the surviving host", got)
	}
	withFailure := withTakeover + `worker-2  | {"time":"2026-12-12T00:01:10Z","level":"ERROR","msg":"transcode failed","job":42,"worker":"uuid-survivor"}` + "\n"
	if !jobFailedInLog(parseLogText(withFailure), 42) {
		t.Error("the job's failure record was not found")
	}
	if got := countFallingBehind(holderLog); got != 2 {
		t.Errorf("falling-behind warnings counted %d, want both wordings", got)
	}
	pids := workerPIDs(holderLog)
	if pids["worker-1"] != 4102 || pids["worker-2"] != 4101 {
		t.Errorf("pids are %v, want the devserver pid= lines by label", pids)
	}
	// A text-handler line (a collected deployment log) cuts the same way.
	foundText := false
	for _, record := range records {
		if record.Msg == msgJobStarted && record.Fields["job"] == "99" && record.Fields["worker"] == "uuid-text" {
			foundText = true
		}
	}
	if !foundText {
		t.Error("a text-format started record was not read")
	}
	// A respawned worker prints a second pid= line; the latest is its pid.
	respawned := holderLog + "worker-1 pid=4200\n"
	if got := workerPIDs(respawned)["worker-1"]; got != 4200 {
		t.Errorf("pid after a respawn is %d, want the newest line's", got)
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
	if audio != "a0" || subtitle != "s-inside" {
		t.Errorf("picks are %q/%q, want the first sound and the in-file text (a beside subtitle cannot be picked)", audio, subtitle)
	}
	besideOnly := titleVersion{Tracks: []trackInfo{
		{ID: "a0", Kind: "audio"},
		{ID: "s-beside", Kind: "subtitle", Text: true, Beside: true},
	}}
	if _, _, err := pickTracks(besideOnly); err == nil {
		t.Error("a film with only a beside subtitle was accepted for picking")
	}
}

func TestWorkerProcessUnwrapsItsScope(t *testing.T) {
	entries := []procEntry{
		{PID: 100, PPID: 1, Cmdline: []string{"systemd-run", "--user", "--scope", "-p", "CPUQuota=100%", "--", "/tmp/jellyscale", "worker", "--config", "c"}, children: []int{101}},
		{PID: 101, PPID: 100, Cmdline: []string{"/tmp/jellyscale", "worker", "--config", "c"}, Utime: 300, Stime: 100, children: []int{102}},
		{PID: 102, PPID: 101, Cmdline: []string{"ffmpeg", "-i", "film.mkv"}, Utime: 500, Stime: 100},
		{PID: 200, PPID: 1, Cmdline: []string{"/tmp/jellyscale", "api"}, children: []int{201}},
		{PID: 201, PPID: 200, Cmdline: []string{"worker"}, Utime: 9, Stime: 9},
	}
	if got := workerProcess(entries, 100); got != 101 {
		t.Errorf("the scope client's worker is %d, want its jellyscale child 101", got)
	}
	if got := workerProcess(entries, 101); got != 101 {
		t.Errorf("an uncapped worker resolves to itself, got %d", got)
	}
	if got := workerProcess(entries, 200); got != 0 {
		t.Errorf("the api resolved to worker %d, want none", got)
	}
	tree := descendants(entries, 101)
	if len(tree) != 2 || tree[0] != 102 || tree[1] != 101 {
		t.Errorf("descendants are %v, want ffmpeg before its worker", tree)
	}
	if got := cpuTicks(entries, 101); got != 1000 {
		t.Errorf("tree cpu is %d ticks, want the worker's and its ffmpeg's", got)
	}
}

func TestKillCommandNamesTheHolder(t *testing.T) {
	holder := jobHolder{JobID: 42, Worker: "uuid-host", Label: "worker-1", Found: true}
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

func TestClassifyRecoverySortsItsBuckets(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	writeLog := func(text string) runOptions {
		if err := os.WriteFile(logPath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return runOptions{Logs: []string{logPath}}
	}
	holder := jobHolder{JobID: 42, Worker: "uuid-host", Found: true}
	ok := recoverOutcome{Resumed: true, RecoveredMs: 1200, SelectedAudio: "a0", SelectedSub: "s0",
		Delivery: "hls", DriftMs: 300, CueCovers: true, CueMatches: true}
	if reason, recovered, _ := classifyRecovery(runOptions{}, ok, holder, "a0", "s0"); reason != "" || recovered != 1200 {
		t.Errorf("a confirmed resume classified %q/%d, want clean at 1200", reason, recovered)
	}
	drifted := ok
	drifted.DriftMs = 1001
	if reason, _, _ := classifyRecovery(runOptions{}, drifted, holder, "a0", "s0"); reason != "position-drift" {
		t.Errorf("a drifted place classified %q, want position-drift", reason)
	}
	silent := ok
	silent.SelectedAudio = "a1"
	if reason, _, _ := classifyRecovery(runOptions{}, silent, holder, "a0", "s0"); reason != "audio-mismatch" {
		t.Errorf("a substituted sound classified %q, want audio-mismatch", reason)
	}
	noCue := ok
	noCue.CueMatches = false
	if reason, _, _ := classifyRecovery(runOptions{}, noCue, holder, "a0", "s0"); reason != "subtitle-mismatch" {
		t.Errorf("a mismatched cue classified %q, want subtitle-mismatch", reason)
	}
	if reason, _, _ := classifyRecovery(runOptions{}, recoverOutcome{Resumed: false, Reason: "player-error", Delivery: "hls"}, jobHolder{}, "a0", "s0"); reason != "player-error" {
		t.Errorf("a trial that never queued classified %q, want its own player-error, not a capacity bucket", reason)
	}
	stalled := recoverOutcome{Resumed: false, Reason: "no-resume", Delivery: "hls"}
	alone := writeLog(holderLog)
	if reason, _, _ := classifyRecovery(alone, stalled, holder, "a0", "s0"); reason != "no-spare-capacity" {
		t.Errorf("a job nobody retook classified %q, want no-spare-capacity", reason)
	}
	tookOver := writeLog(holderLog + `worker-2  | {"time":"2026-12-12T00:01:00Z","level":"INFO","msg":"transcode started","job":42,"worker":"uuid-survivor","helper":false}` + "\n")
	if reason, _, _ := classifyRecovery(tookOver, stalled, holder, "a0", "s0"); reason != "no-resume" {
		t.Errorf("a retook job that never resumed classified %q, want no-resume", reason)
	}
	failed := writeLog(holderLog +
		`worker-2  | {"time":"2026-12-12T00:01:00Z","level":"INFO","msg":"transcode started","job":42,"worker":"uuid-survivor","helper":false}` + "\n" +
		`worker-2  | {"time":"2026-12-12T00:01:10Z","level":"ERROR","msg":"transcode failed","job":42,"worker":"uuid-survivor"}` + "\n")
	if reason, _, _ := classifyRecovery(failed, stalled, holder, "a0", "s0"); reason != "source-unreachable" {
		t.Errorf("a retook job that failed classified %q, want source-unreachable", reason)
	}
	file := ok
	file.Delivery = "file"
	if reason, _, _ := classifyRecovery(runOptions{}, file, holder, "a0", "s0"); reason != "not-hls" {
		t.Errorf("a file delivery classified %q, want not-hls: it has no worker to kill", reason)
	}
}

func TestBottleneckDecisionReadsItsSignals(t *testing.T) {
	pct := func(value float64) *float64 { return &value }
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"saturated and behind", bottleneckDecision(pct(92), 0.92, 0.4, 3), "cpu-bound"},
		{"behind only", bottleneckDecision(pct(40), 0.4, 0.4, 2), "falling behind"},
		{"client only", bottleneckDecision(pct(30), 0.3, 2.5, 0), "client-bound"},
		{"quiet", bottleneckDecision(pct(30), 0.3, 0.3, 0), "undetermined: workers at"},
		{"unmeasured", bottleneckDecision(nil, 0, 0.2, 0), "unmeasured"},
	}
	for _, each := range cases {
		if !strings.Contains(each.got, each.want) {
			t.Errorf("%s: %q, want it to contain %q", each.name, each.got, each.want)
		}
	}
	if cores, ok := parseCapCores("2.72"); !ok || cores != 2.72 {
		t.Errorf("cap 2.72 read as %v/%v", cores, ok)
	}
	if _, ok := parseCapCores("undeclared"); ok {
		t.Error("an undeclared cap read as a number")
	}
}

func TestSustainRowCountsAndRatios(t *testing.T) {
	set := runOptions{Workers: 2, WorkerCPU: "1", MaxStreams: 16}
	stats := sustainStats{Sustaining: 9, Attempted: 10, FailKind: "rebuffer", StepRebuffers: 2}
	baseline := gateRow{ID: "g2-sustain"}
	five := 5
	one := 1
	baseline.Sustaining, baseline.Workers = &five, &one

	row := buildSustainRow(set, stats, baseline, true, "cpu workers 90.0% of cap", 3, 4, 1)
	if row.Attempts != 10 || row.OK != 9 {
		t.Errorf("attempts/ok are %d/%d, want the ten tried streams and nine sustained", row.Attempts, row.OK)
	}
	if len(row.Failed) != 1 || row.Failed[0].Reason != "rebuffer" || row.Failed[0].Count != 1 {
		t.Errorf("failed is %+v, want the rebuffering step once", row.Failed)
	}
	if row.Verdict != "pass" || row.Ratio == nil || *row.Ratio < 1.79 || *row.Ratio > 1.81 {
		t.Errorf("9 against 5 reads %s/%v, want pass at the 1.8 line", row.Verdict, row.Ratio)
	}
	stats.Sustaining = 8
	if row := buildSustainRow(set, stats, baseline, true, "", 0, 1, 1); row.Verdict != "miss" {
		t.Errorf("8 against 5 reads %s, want miss below 1.8", row.Verdict)
	}
	if row := buildSustainRow(set, stats, gateRow{}, false, "", 0, 1, 1); row.Verdict != "no-gate" || row.Ratio != nil {
		t.Errorf("without a baseline the row reads %s/%v, want no-gate and no ratio", row.Verdict, row.Ratio)
	}
	held := stats
	held.HoldRebuffers = 1
	row = buildSustainRow(set, held, baseline, true, "", 0, 1, 1)
	foundHold := false
	for _, each := range row.Failed {
		if each.Reason == "rebuffer-during-hold" {
			foundHold = true
		}
	}
	if !foundHold {
		t.Errorf("a hold rebuffer was not counted beside the sustained streams: %+v", row.Failed)
	}

	// The baseline is read back out of an earlier run's file.
	path := filepath.Join(t.TempDir(), "results.json")
	encoded, err := json.Marshal(report{Gates: []gateRow{baseline}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := loadBaseline(path)
	if err != nil || !found || loaded.Sustaining == nil || *loaded.Sustaining != 5 {
		t.Errorf("baseline loaded as %+v found=%v err=%v, want the stored count", loaded, found, err)
	}
	noGatePath := filepath.Join(t.TempDir(), "other.json")
	encoded, _ = json.Marshal(report{Gates: []gateRow{{ID: "g1-direct"}}})
	if err := os.WriteFile(noGatePath, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBaseline(noGatePath); err == nil {
		t.Error("a baseline file with no sustain count was accepted")
	}
}

func TestGateValidationForRecoveryAndSustain(t *testing.T) {
	base := runOptions{
		Target: "http://localhost:8420", TokenFile: filepath.Join(t.TempDir(), "tv.token"),
		Out: filepath.Join(t.TempDir(), "out"), Starts: 1, ResumeTrials: 1, Timeout: time.Minute,
	}
	set := base
	set.Gates = []string{"g9"}
	set.defaults()
	if err := set.validate(); err == nil {
		t.Error("an unknown gate name stands")
	}
	set = base
	set.Gates = []string{"g2"}
	set.defaults()
	if err := set.validate(); err == nil {
		t.Error("the sustain gate stands without a declared worker count")
	}
	set.Workers = 2
	if err := set.validate(); err != nil {
		t.Errorf("a declared sustain run is refused: %v", err)
	}
	set = base
	set.Gates = []string{"g3"}
	set.defaults()
	if err := set.validate(); err == nil {
		t.Error("the recovery gate stands without the log that names the holder")
	}
	set.Logs = []string{filepath.Join(t.TempDir(), "server.log")}
	if err := set.validate(); err != nil {
		t.Errorf("a recovery run with its log is refused: %v", err)
	}
}
