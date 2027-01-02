package main

import (
	"fmt"
	"jellyscale/internal/spec"
	"slices"
	"strconv"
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
			rec("stream", msgJobQueued, 11, "job", "1", "playback", "p1", "spec", "s1", "start", "0"),
			rec("worker-1", msgJobStarted, 12, "job", "1", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgJobQueued, 21, "job", "2", "playback", "p2", "spec", "s2", "start", "0"),
			rec("worker-1", msgJobStarted, 22, "job", "2", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgJobQueued, 31, "job", "3", "playback", "p3", "spec", "s3", "start", "0"),
			rec("worker-1", msgJobStarted, 32, "job", "3", "worker", "w1", "copy", "false", "helper", "false"),
			rec("stream", msgRefused, 40, "title", "t4", "reason", "machines-busy",
				"cause", "every worker's memory budget is taken by the conversions it runs", "fix", "add a worker, or give one a larger memory limit"),
			// The page's own teardown after the hold stops every job: never an interruption.
			rec("worker-1", "transcode interrupted", 102, "job", "1", "worker", "w1", "reason", "no viewer"),
			rec("worker-1", "transcode interrupted", 102, "job", "2", "worker", "w1", "reason", "no viewer"),
			// The page's markers: before its first stream, and after its hold
			// before it ends any playback. Their place in the slice is no matter.
			// The server blanks the asked marker version, so only the refused
			// title and the reason tell them apart from other refusals.
			rec("stream", msgRefused, 5, "title", "t1", "version", "", "reason", "version-not-found"),
			rec("stream", msgRefused, 101, "title", "t1", "version", "", "reason", "version-not-found"),
		},
	}
	return run
}

func (run saturationRun) judge() check {
	return judgeSaturation(run.stats, run.titles, run.records, 60_000)
}

// TestSaturationFindsMarkersAsTheServerLogsThem feeds the runner the marker
// lines in the shape the server writes them. The asked version is a marker id
// no title has, so resolvedIDs blanks it: the refused title and the
// version-not-found reason are all that mark the run's two boundaries. The
// line below is copied from a server.log, with only its time moved
// onto this test's clock (and its title onto this run's first ladder title).
func TestSaturationFindsMarkersAsTheServerLogsThem(t *testing.T) {
	run := cleanSaturationRun()
	markerLine := func(seconds int) logRecord {
		body := `{"time":"` + at(seconds) + `","level":"INFO","msg":"a Play was refused","title":"` + run.titles[0] + `","version":"","reason":"version-not-found","cause":"version-not-found","fix":""}`
		records := parseLogText(body)
		if len(records) != 1 {
			t.Fatalf("could not parse the server's marker line: %s", body)
		}
		return records[0]
	}
	run.records[10], run.records[11] = markerLine(5), markerLine(101)
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("the server's own marker lines read %s: %s", got.Status, got.Detail)
	}
	// Collected log files may be read in any order; the window is on the
	// server's clock, not on the order the lines were read.
	run.records[10], run.records[11] = run.records[11], run.records[10]
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("the markers read in reverse order give %s: %s", got.Status, got.Detail)
	}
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
		"a stream that moved":      func(run *saturationRun) { run.stats.Streams[0].Moves = 1 },
		"a move in the hold": func(run *saturationRun) {
			run.stats.Holds[0].OK, run.stats.Holds[0].Reason = false, "stream-moved"
		},
		"a move while stepping": func(run *saturationRun) {
			run.stats.Steps[1].OK, run.stats.Steps[1].Reason = false, "stream-moved"
		},
		"a held job stopped": func(run *saturationRun) {
			run.records = append(run.records, rec("worker-1", "transcode interrupted", 60, "job", "1", "worker", "w1"))
		},
		"a rebuffer while stepping": func(run *saturationRun) {
			run.stats.Steps[1].OK, run.stats.Steps[1].Reason = false, "rebuffer"
		},
		"a held job stopped, the page's clock an hour behind": func(run *saturationRun) {
			shiftPage(run, -time.Hour)
			run.records = append(run.records, rec("worker-1", "transcode interrupted", 60, "job", "1", "worker", "w1"))
		},
		"a stream that ended mid-film": func(run *saturationRun) {
			run.stats.Streams[1].Ended, run.stats.Streams[1].EndedAtMs = true, 70_000
			run.stats.Streams[1].How.LengthMs = 300_000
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

func TestSaturationSaysHowManyMovesItSaw(t *testing.T) {
	run := cleanSaturationRun()
	run.stats.Streams[0].Moves, run.stats.Streams[1].Moves = 2, 1
	if got := run.judge(); got.Status != "fail" || !strings.Contains(got.Detail, "stream moves: 3") {
		t.Errorf("three moves read %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationFailsOnSpeculativeWork(t *testing.T) {
	cases := map[string]logRecord{
		"a job no Play queued":           rec("worker-1", msgJobStarted, 50, "job", "9", "worker", "w1", "copy", "false", "helper", "false"),
		"a job queued for no one's Play": rec("stream", msgJobQueued, 50, "job", "9", "playback", "elsewhere", "start", "0"),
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
		"a film of unknown height":          func(run *saturationRun) { run.stats.Streams[0].How.FilmHeight = 0 },
		"no budget line":                    func(run *saturationRun) { run.records = run.records[1:] },
		"another worker's budget line only": func(run *saturationRun) { run.records[0].Label = "worker-2" },
		"no end marker":                     func(run *saturationRun) { run.records = run.records[:len(run.records)-1] },
		"no start marker":                   func(run *saturationRun) { run.records = append(run.records[:10], run.records[11:]...) },
		"no refusal line":                   func(run *saturationRun) { run.records = append(run.records[:7], run.records[8:]...) },
		"a warm stream": func(run *saturationRun) {
			run.records[5] = rec("stream", msgJobJoined, 31, "job", "3", "playback", "p3", "spec", "s3")
		},
		"unlabelled workers": func(run *saturationRun) {
			for index := range run.records {
				run.records[index].Label = ""
			}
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

// shiftPage moves every page time, as a runner whose clock is off would see them.
func shiftPage(run *saturationRun, by time.Duration) {
	ms := float64(by.Milliseconds())
	for index := range run.stats.Steps {
		run.stats.Steps[index].StartAt += ms
		run.stats.Steps[index].EndAt += ms
	}
	for index := range run.stats.Holds {
		run.stats.Holds[index].StartAt += ms
		run.stats.Holds[index].EndAt += ms
	}
}

func TestSaturationReadsTheServersClockAlone(t *testing.T) {
	for _, by := range []time.Duration{-time.Hour, time.Hour} {
		run := cleanSaturationRun()
		shiftPage(&run, by)
		if got := run.judge(); got.Status != "pass" {
			t.Errorf("with the page's clock off by %v, a clean run reads %s: %s", by, got.Status, got.Detail)
		}
	}
}

func TestSaturationPricesEachWorkerAgainstItsOwnBudget(t *testing.T) {
	run := cleanSaturationRun()
	// A second, smaller worker holds the lighter job alone: within its 900 MiB.
	run.records = append(run.records, rec("worker-2", msgBudgets, 2, "memory_mib", "900"))
	run.records[6].Label = "worker-2"
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("each job within its own worker's budget reads %s: %s", got.Status, got.Detail)
	}
	// The second 1080p job there too: 1010 MiB of 900, though the larger worker had room.
	run.records[4].Label = "worker-2"
	if got := run.judge(); got.Status != "fail" || !strings.Contains(got.Detail, "1010 MiB held of 900 MiB") {
		t.Fatalf("a job beyond its own worker's budget reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationAHelperGivenUpIsNoInterruption(t *testing.T) {
	run := cleanSaturationRun()
	// The first stream's job shares a second worker, whose helper is given up
	// for the next viewer: helpers give way, viewers' jobs never do.
	run.records = append(run.records,
		rec("worker-2", msgBudgets, 2, "memory_mib", "1900"),
		rec("worker-1", msgHelper, 13, "job", "h1", "parent", "1"),
		rec("worker-2", msgJobStarted, 14, "job", "h1", "worker", "w2", "copy", "false", "helper", "true"),
		rec("worker-2", "transcode interrupted", 31, "job", "h1", "worker", "w2", "reason", "preempted"),
	)
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("a helper given up reads %s: %s", got.Status, got.Detail)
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

func TestSaturationAFilmThatRanOutIsInsufficient(t *testing.T) {
	cases := map[string]func(*saturationRun){
		"in a step": func(run *saturationRun) {
			run.stats.Steps[2].OK, run.stats.Steps[2].Reason = false, "film-too-short"
		},
		"in the hold": func(run *saturationRun) {
			run.stats.Holds[0].OK, run.stats.Holds[0].Reason = false, "film-too-short"
		},
		"at its end": func(run *saturationRun) {
			run.stats.Streams[1].Ended, run.stats.Streams[1].EndedAtMs = true, 296_000
			run.stats.Streams[1].How.LengthMs = 300_000
		},
	}
	for name, breakIt := range cases {
		run := cleanSaturationRun()
		breakIt(&run)
		if got := run.judge(); got.Status != "not-run" || !strings.Contains(got.Detail, "film") {
			t.Errorf("a film that ran out %s reads %s: %s", name, got.Status, got.Detail)
		}
	}
}

func TestSaturationWorkBeforeTheRunIsNotSpeculative(t *testing.T) {
	run := cleanSaturationRun()
	// An earlier gate's conversion, queued, started and ended before the start marker.
	run.records = append(run.records,
		rec("stream", msgJobQueued, 3, "job", "8", "playback", "earlier", "spec", "s8", "start", "0"),
		rec("worker-1", msgJobStarted, 3, "job", "8", "worker", "w1", "copy", "false", "helper", "false"),
		rec("worker-1", "transcode ended", 4, "job", "8", "worker", "w1"),
	)
	if got := run.judge(); got.Status != "pass" {
		t.Fatalf("work before the run reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationACopyIsOffDesignNotOverBudget(t *testing.T) {
	run := cleanSaturationRun()
	// The third stream's 1080p job copies instead of re-encoding: light, and
	// not what the probe measures.
	run.stats.Streams[2].How.FilmHeight = 1080
	run.stats.Streams[0].How.FilmHeight = 2160 // Keep a fallback, so only the copy is wrong.
	run.records[0].Fields["memory_mib"] = "2900"
	run.records[6].Fields["copy"] = "true"
	got := run.judge()
	if got.Status != "not-run" || !strings.Contains(got.Detail, "not a cold re-encode (copy)") {
		t.Fatalf("a copy reads %s: %s", got.Status, got.Detail)
	}
}

func TestSaturationFlagsNeedG5AndOneDevice(t *testing.T) {
	base := runOptions{Target: "http://localhost:1", TokenFile: "/nonexistent/tv.token", Out: "/nonexistent/out", Starts: 1, ResumeTrials: 1, Timeout: time.Second, Logs: []string{"log"}}
	cases := map[string]runOptions{
		"--saturation without g5":        {Saturation: true, Gates: []string{"g1"}},
		"--saturation-titles without g5": {SaturationTitles: []string{"a", "b"}, Gates: []string{"g4"}},
		"nine titles":                    {Saturation: true, Gates: []string{"g5"}, SaturationTitles: strings.Split("a,b,c,d,e,f,g,h,i", ",")},
	}
	for name, set := range cases {
		set.Target, set.TokenFile, set.Out, set.Starts, set.ResumeTrials, set.Timeout, set.Logs = base.Target, base.TokenFile, base.Out, base.Starts, base.ResumeTrials, base.Timeout, base.Logs
		set.defaults()
		if err := set.validate(); err == nil {
			t.Errorf("%s stands, want a refusal", name)
		}
	}
	good := base
	good.Saturation, good.Gates, good.SaturationTitles = true, []string{"g5"}, strings.Split("a,b,c,d,e,f,g,h", ",")
	good.defaults()
	if err := good.validate(); err != nil {
		t.Errorf("eight titles with g5 is refused: %v", err)
	}
}

func TestSaturationPricesASoundsJobAsASound(t *testing.T) {
	run := cleanSaturationRun()
	budget := 1860 + 3*spec.LightMemory/spec.MiB
	run.records[0].Fields["memory_mib"] = strconv.FormatInt(budget, 10)
	// Each stream's sound, asked for before its picture.
	var sounds []logRecord
	for i, playback := range []string{"p1", "p2", "p3"} {
		job := "sound-" + playback
		sounds = append(sounds,
			rec("stream", msgJobQueued, 10+10*i, "job", job, "playback", playback, "spec", job, "start", "0", "kind", "audio"),
			rec("worker-1", msgJobStarted, 10+10*i, "job", job, "worker", "w1", "copy", "false", "helper", "false"))
	}
	run.records = slices.Insert(run.records, 1, sounds...)
	want := fmt.Sprintf("%d of %d MiB", budget, budget)
	if got := run.judge(); got.Status != "pass" || !strings.Contains(got.Detail, want) {
		t.Fatalf("three pictures and their sounds read %s, want a pass naming %s: %s", got.Status, want, got.Detail)
	}
}
