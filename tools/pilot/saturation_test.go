package main

import (
	"strings"
	"testing"
	"time"
)

// saturationRun is one probe run as the page and the log tell it: two
// 1080p streams and a third that fell back to its 480p version within a
// 1900 MiB budget, a fourth Play refused for the full budget, and the three
// held a minute. Each test breaks one thing and reads the verdict.
type saturationRun struct {
	stats   sustainStats
	titles  []string
	records []logRecord
	from    int
}

var saturationEpoch = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// at is a log time and a page time for the same moment, seconds in.
func at(seconds int) string {
	return saturationEpoch.Add(time.Duration(seconds) * time.Second).Format(time.RFC3339Nano)
}

func pageAt(seconds int) float64 {
	return float64(saturationEpoch.Add(time.Duration(seconds) * time.Second).UnixMilli())
}

func rec(label, msg string, seconds int, fields ...string) logRecord {
	record := logRecord{Label: label, Msg: msg, Fields: map[string]string{"time": at(seconds)}}
	for index := 0; index+1 < len(fields); index += 2 {
		record.Fields[fields[index]] = fields[index+1]
	}
	return record
}

func cleanSaturationRun() saturationRun {
	stream := func(id string, height int) sustainStream {
		return sustainStream{PlaybackID: id, How: streamHow{PictureSent: "re-encoded", FilmHeight: height}}
	}
	run := saturationRun{
		titles: []string{"t1", "t2", "t3", "t4"},
		stats: sustainStats{
			Steps: []sustainAttempt{
				{Count: 1, StartAt: pageAt(10), EndAt: pageAt(20), OK: true},
				{Count: 2, StartAt: pageAt(20), EndAt: pageAt(30), OK: true},
				{Count: 3, StartAt: pageAt(30), EndAt: pageAt(40), OK: true},
				{Count: 4, StartAt: pageAt(40), EndAt: pageAt(41), Reason: "play-refused-machines-busy", Action: "retry", RetryAfter: "30"},
			},
			Holds:   []sustainAttempt{{Count: 3, StartAt: pageAt(41), EndAt: pageAt(101), OK: true}},
			Streams: []sustainStream{stream("p1", 1080), stream("p2", 1080), stream("p3", 480)},
		},
		records: []logRecord{
			rec("worker-1", msgBudgets, 1, "memory_mib", "1900"),
			rec("stream", msgJobQueued, 11, "job", "1", "playback", "p1", "spec", "s1"),
			rec("worker-1", msgJobStarted, 12, "job", "1", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgJobQueued, 21, "job", "2", "playback", "p2", "spec", "s2"),
			rec("worker-1", msgJobStarted, 22, "job", "2", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgJobQueued, 31, "job", "3", "playback", "p3", "spec", "s3"),
			rec("worker-1", msgJobStarted, 32, "job", "3", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgRefused, 40, "title", "t4", "reason", "machines-busy",
				"cause", "every worker's memory budget is taken by the conversions it runs", "fix", "add a worker, or give one a larger memory limit"),
			// The page's own teardown after the hold stops every job: never an interruption.
			rec("worker-1", "transcode interrupted", 102, "job", "1", "worker", "w1", "reason", "no viewer"),
			rec("worker-1", "transcode interrupted", 102, "job", "2", "worker", "w1", "reason", "no viewer"),
		},
		from: 1,
	}
	return run
}

func (run saturationRun) judge() check {
	return judgeSaturation(run.stats, run.titles, run.records, run.from, 60_000)
}

func TestSaturationCleanRunPasses(t *testing.T) {
	got := cleanSaturationRun().judge()
	if got.Status != "pass" {
		t.Fatalf("a clean run reads %s: %s", got.Status, got.Detail)
	}
	for _, want := range []string{"3 streams", "1 on a lighter version", "1860 of 1900 MiB"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("the detail lacks %q: %s", want, got.Detail)
		}
	}
	if strings.Contains(got.Detail, "t4") || strings.Contains(got.Detail, "w1") {
		t.Errorf("the detail names a title or a worker: %s", got.Detail)
	}
}

func TestSaturationFailsOnAdmissionBeyondTheBudget(t *testing.T) {
	run := cleanSaturationRun()
	// The third job, light as it is, takes the worker past a smaller budget.
	run.records[0].Fields["memory_mib"] = "1800"
	got := run.judge()
	if got.Status != "fail" || !strings.Contains(got.Detail, "beyond its worker's memory budget: 1860 MiB held of 1800 MiB") {
		t.Fatalf("an over-budget admission reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationFailsOnAnInterruptedStream(t *testing.T) {
	cases := map[string]func(*saturationRun){
		"a rebuffer in the hold": func(run *saturationRun) {
			run.stats.Holds[0].OK, run.stats.Holds[0].Reason = false, "rebuffer"
		},
		"a stream that rebuffered": func(run *saturationRun) { run.stats.Streams[0].Rebuffers = 1 },
		"a held job stopped": func(run *saturationRun) {
			run.records = append(run.records, rec("worker-1", "transcode interrupted", 60, "job", "1", "worker", "w1"))
		},
		"a rebuffer while stepping": func(run *saturationRun) {
			run.stats.Steps[1].OK, run.stats.Steps[1].Reason = false, "rebuffer"
		},
		"a held stream ended": func(run *saturationRun) {
			run.records = append(run.records, rec("stream", msgEnded, 60, "playback", "p2", "reason", "conversion-stopped"))
		},
	}
	for name, breakIt := range cases {
		run := cleanSaturationRun()
		breakIt(&run)
		if got := run.judge(); got.Status != "fail" {
			t.Errorf("%s reads %s: %s", name, got.Status, got.Detail)
		}
	}
}

func TestSaturationFailsOnSpeculativeWork(t *testing.T) {
	cases := map[string]logRecord{
		"a job no Play queued":           rec("worker-1", msgJobStarted, 50, "job", "9", "worker", "w1", "copy", "false", "helper", "false"),
		"a job queued for no one's Play": rec("stream", msgJobQueued, 50, "job", "9", "playback", "elsewhere"),
	}
	for name, record := range cases {
		run := cleanSaturationRun()
		run.records = append(run.records, record)
		got := run.judge()
		if got.Status != "fail" || !strings.Contains(got.Detail, "no stream's Play asked for") {
			t.Errorf("%s reads %s: %s", name, got.Status, got.Detail)
		}
	}
}

func TestSaturationFailsOnARefusalOutsideTheContract(t *testing.T) {
	cases := map[string]func(*saturationRun){
		"another action":     func(run *saturationRun) { run.stats.Steps[3].Action = "reload" },
		"no Retry-After":     func(run *saturationRun) { run.stats.Steps[3].RetryAfter = "" },
		"no fix for the log": func(run *saturationRun) { run.records[7].Fields["fix"] = "" },
	}
	for name, breakIt := range cases {
		run := cleanSaturationRun()
		breakIt(&run)
		if got := run.judge(); got.Status != "fail" {
			t.Errorf("%s reads %s: %s", name, got.Status, got.Detail)
		}
	}
}

func TestSaturationShortOfTheBudgetIsNotRun(t *testing.T) {
	cases := map[string]func(*saturationRun){
		"no refusal": func(run *saturationRun) {
			run.stats.Steps = run.stats.Steps[:3]
			run.records = append(run.records[:7], run.records[8:]...)
		},
		"cores ran out first": func(run *saturationRun) {
			run.records[7].Fields["cause"] = "every worker is busy"
		},
		"scratch ran out first": func(run *saturationRun) {
			run.records[7].Fields["cause"] = "every worker's scratch space is taken by the conversions it runs"
		},
		"the first Play refused": func(run *saturationRun) {
			run.stats.Steps = []sustainAttempt{run.stats.Steps[3]}
			run.stats.Steps[0].Count = 1
			run.records[7].Fields["title"] = "t1"
		},
		"another refusal":           func(run *saturationRun) { run.stats.Steps[3].Reason = "play-refused-machines-too-slow" },
		"a short hold":              func(run *saturationRun) { run.stats.Holds[0].EndAt = pageAt(60) },
		"no hold":                   func(run *saturationRun) { run.stats.Holds = nil },
		"the player never answered": func(run *saturationRun) { run.stats.Reason = "timeout" },
		"no fallback": func(run *saturationRun) {
			for index := range run.stats.Streams {
				run.stats.Streams[index].How.FilmHeight = 480
			}
		},
		"a film of unknown height": func(run *saturationRun) { run.stats.Streams[0].How.FilmHeight = 0 },
		"no budget line":           func(run *saturationRun) { run.records = run.records[1:]; run.from = 0 },
		"no refusal line":          func(run *saturationRun) { run.records = append(run.records[:7], run.records[8:]...) },
		"a warm stream": func(run *saturationRun) {
			run.records[5] = rec("stream", msgJobJoined, 31, "job", "3", "playback", "p3", "spec", "s3")
		},
		"unlabelled workers of differing budgets": func(run *saturationRun) {
			for index := range run.records {
				run.records[index].Label = ""
			}
			run.records = append([]logRecord{rec("", msgBudgets, 0, "memory_mib", "4000")}, run.records...)
			run.from++
		},
	}
	for name, breakIt := range cases {
		run := cleanSaturationRun()
		breakIt(&run)
		if got := run.judge(); got.Status != "not-run" {
			t.Errorf("%s reads %s: %s", name, got.Status, got.Detail)
		}
	}
}

func TestSaturationUnlabelledWorkersShareOneBudget(t *testing.T) {
	run := cleanSaturationRun()
	for index := range run.records {
		run.records[index].Label = ""
	}
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("a deployment log of one budget reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationNotAskedIsNotRun(t *testing.T) {
	got, _ := probeSaturation(t.Context(), nil, runOptions{}, "", nil, nil)
	if got.Status != "not-run" || !strings.Contains(got.Detail, "--saturation") {
		t.Fatalf("an unasked probe reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationReadsATextHandlerLog(t *testing.T) {
	records := parseLogText(`time=2026-01-02T03:04:45Z level=INFO msg="a Play was refused" title=t4 version=v reason=machines-busy cause="every worker's memory budget is taken by the conversions it runs" fix="add a worker"
time=2026-01-02T03:04:06Z level=INFO msg="transcode budgets" memory_mib=1900 scratch_mib=4000`)
	if len(records) != 2 {
		t.Fatalf("read %d records, want 2", len(records))
	}
	refusal, budgets := records[0].Fields, records[1].Fields
	if refusal["title"] != "t4" || !strings.HasPrefix(refusal["cause"], memoryCause) || refusal["fix"] != "add a worker" || refusal["time"] != "2026-01-02T03:04:45Z" {
		t.Errorf("the refusal line reads %v", refusal)
	}
	if budgets["memory_mib"] != "1900" {
		t.Errorf("the budgets line reads %v", budgets)
	}
}
