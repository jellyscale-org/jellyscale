// The runner's own arithmetic, proved without a deployment: percentiles
// over the successes alone with failures counted beside them, a touched
// original found, a leaked credential found, and a token file kept private.
// Nothing here measures a duration against a bound; the gates do that only
// in a run, against a deployment.
package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatePercentilesCountFailuresBesideThem(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	gate := newGate("g1-direct", "direct", millis(2000))
	for _, ms := range []int64{100, 200, 300, 400, 500, 600, 700, 800, 900, 1000} {
		gate.ok(time.Duration(ms) * time.Millisecond)
	}
	gate.fail("timeout")
	gate.fail("timeout")
	gate.fail("play-refused-machines-busy")

	row := gate.row()
	if row.Attempts != 13 || row.OK != 10 {
		t.Fatalf("attempts %d ok %d, want 13 and 10", row.Attempts, row.OK)
	}
	if len(row.Failed) != 2 || row.Failed[0].Reason != "timeout" || row.Failed[0].Count != 2 {
		t.Errorf("failed is %+v, want timeout x2 first", row.Failed)
	}
	if row.FailedShare < 0.23 || row.FailedShare > 0.24 {
		t.Errorf("failed share is %v, want 3/13", row.FailedShare)
	}
	// Ten successes of 100..1000 ms: p50 is the fifth, p95 the tenth. The
	// three failures — one of them a 60 s timeout in a real run — are nowhere
	// in these numbers.
	if row.P50Ms == nil || *row.P50Ms != 500 {
		t.Errorf("p50 is %v, want 500", row.P50Ms)
	}
	if row.P95Ms == nil || *row.P95Ms != 1000 {
		t.Errorf("p95 is %v, want 1000", row.P95Ms)
	}
	if row.MaxMs == nil || *row.MaxMs != 1000 {
		t.Errorf("max is %v, want 1000: a failure's bound must never pose as a time", row.MaxMs)
	}
	if row.Verdict != "pass" {
		t.Errorf("verdict is %s, want pass", row.Verdict)
	}
}

func TestGateWithOnlyFailuresHasNoPercentiles(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	gate := newGate("g1-cold", "cold", millis(8000))
	gate.fail("timeout")
	gate.fail("play-refused-machines-busy")

	row := gate.row()
	if row.P50Ms != nil || row.P95Ms != nil || row.MaxMs != nil {
		t.Errorf("percentiles are %v/%v/%v, want none over zero successes", row.P50Ms, row.P95Ms, row.MaxMs)
	}
	if row.Verdict != "miss" {
		t.Errorf("verdict is %s, want miss: no success cannot pass a gate", row.Verdict)
	}
	ungated := newGate("g1-warm-conversion", "warm conversion", nil)
	ungated.ok(1234 * time.Millisecond)
	if got := ungated.row(); got.Verdict != "no-gate" {
		t.Errorf("an ungated row's verdict is %s, want no-gate", got.Verdict)
	}
	if got := newGate("g4-resume", "resume", millis(5000)).row(); got.Verdict != "not-run" {
		t.Errorf("an untried row's verdict is %s, want not-run", got.Verdict)
	}
}

func TestChangedOriginalsFindsATouchedFile(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.mkv")
	touched := filepath.Join(dir, "touched.mkv")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(touched, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := snapshotOriginals(dir)
	if err != nil {
		t.Fatal(err)
	}
	if changed := changedOriginals(before, before); len(changed) != 0 {
		t.Fatalf("an unchanged folder reads as changed: %v", changed)
	}
	if err := os.WriteFile(touched, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Same bytes, new time: still a touch, and the snapshot must say so.
	afterRewrite, err := snapshotOriginals(dir)
	if err != nil {
		t.Fatal(err)
	}
	if changed := changedOriginals(before, afterRewrite); len(changed) == 0 {
		t.Fatal("rewriting an original with the same bytes was not caught: its time changed")
	}
	if err := os.WriteFile(touched, []byte("afterwards"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "added.mkv"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := snapshotOriginals(dir)
	if err != nil {
		t.Fatal(err)
	}
	changed := changedOriginals(before, after)
	if !strings.Contains(strings.Join(changed, ","), "touched.mkv") {
		t.Errorf("changed is %v, want touched.mkv found", changed)
	}
	if !strings.Contains(strings.Join(changed, ","), "added.mkv") {
		t.Errorf("changed is %v, want the added original found", changed)
	}
	if strings.Contains(strings.Join(changed, ","), "keep.mkv") {
		t.Errorf("changed is %v, want the untouched original left alone", changed)
	}
}

func TestLeakScanFindsWhatMustNeverTravel(t *testing.T) {
	credential := "pilot-credential-value"
	link := "/api/stream/v1/playbacks/" + strings.Repeat("a", 43) + "/film.mkv"
	texts := map[string]string{
		"log-0":    "a clean line\n",
		"errors-0": "refused at " + link + "\n",
		"errors-1": "the credential was " + credential + "\n",
		"errors-2": "Aldervane (2026) was refused\n",
	}
	found := scanTexts(texts, []string{credential}, []string{"Aldervane (2026)"}, "errors-")
	kinds := map[string]bool{}
	for _, each := range found {
		kinds[each.Kind] = true
	}
	if !kinds["link"] {
		t.Errorf("a media link in an error was not found: %v", found)
	}
	if !kinds["credential"] {
		t.Errorf("a credential in an error was not found: %v", found)
	}
	if !kinds["title"] {
		t.Errorf("a title in a viewer-facing error was not found: %v", found)
	}
	// A title in an operator log is the refusal line's business, not a leak.
	found = scanTexts(
		map[string]string{"log-0": "Refused Aldervane (2026), machines-busy\n"},
		[]string{credential}, []string{"Aldervane (2026)"}, "errors-")
	if len(found) != 0 {
		t.Errorf("a title in an operator log line read as a leak: %v", found)
	}
	found = scanTexts(
		map[string]string{"log-0": "clean\n", "errors-0": "play-refused-machines-busy\n"},
		[]string{credential}, []string{"Aldervane (2026)"}, "errors-")
	if len(found) != 0 {
		t.Errorf("clean text read as leaking: %v", found)
	}
}

func TestTokenFileIsKeptPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "tv.token")
	if err := storeToken(path, "a-credential"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the token file is %#o, want 0600: only its owner may read a credential", info.Mode().Perm())
	}
	stored, err := loadToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if stored != "a-credential" {
		t.Errorf("the stored token reads %q, want what was stored", stored)
	}
	if err := storeToken(path, "a-newer-credential"); err != nil {
		t.Fatal(err)
	}
	stored, err = loadToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if stored != "a-newer-credential" {
		t.Errorf("replacing the token file left %q, want the newer credential alone", stored)
	}
}

func TestOnlyContractReasonsReachTheResults(t *testing.T) {
	withServedRefusals(t, []byte(servedContract))
	gate := newGate("g1-direct", "direct", millis(2000))
	gate.fail("play-refused-machines-busy")
	gate.fail("play-refused-Aldervane (2026) /api/stream/v1/playbacks/secret-value")
	gate.fail("timeout")
	row := gate.row()
	for _, each := range row.Failed {
		if strings.Contains(each.Reason, "Aldervane") || strings.Contains(each.Reason, "secret") {
			t.Errorf("a free-text reason reached the results: %q", each.Reason)
		}
	}
	kinds := map[string]int{}
	for _, each := range row.Failed {
		kinds[each.Reason] = each.Count
	}
	if kinds["play-refused-machines-busy"] != 1 {
		t.Errorf("a contract reason was not kept as itself: %v", kinds)
	}
	if kinds["play-refused-unknown"] != 1 {
		t.Errorf("a free-text reason was not reduced to unknown: %v", kinds)
	}
	if kinds["timeout"] != 1 {
		t.Errorf("a pilot timeout code was not kept: %v", kinds)
	}
	if got := sanitizeRefusal("not-signed-in"); got != "not-signed-in" {
		t.Errorf("sanitizeRefusal kept %q as %q, want itself", "not-signed-in", got)
	}
	if got := sanitizeRefusal("some server's free words"); got != "unknown" {
		t.Errorf("sanitizeRefusal admitted free text as %q, want unknown", got)
	}
}

func TestColdStartMustProveAConversion(t *testing.T) {
	gate := newGate("g1-cold-conversion", "cold", millis(8000))
	accountOutcomes(gate, []playOutcome{
		{ID: "cold-0", OK: true, Ms: 900, Delivery: "hls", How: "converted"},
		{ID: "cold-1", OK: true, Ms: 100, Delivery: "file", How: "as-it-is"},
		{ID: "cold-2", OK: true, Ms: 950, Delivery: "hls", How: "converted"},
	}, "", true)
	row := gate.row()
	if row.Attempts != 3 || row.OK != 2 {
		t.Fatalf("attempts %d ok %d, want 3 and 2: a file delivery must not count as a cold conversion", row.Attempts, row.OK)
	}
	if row.FailedShare == 0 {
		t.Errorf("the non-conversion start vanished from the failed share")
	}
	found := false
	for _, each := range row.Failed {
		if each.Reason == "not-a-conversion" {
			found = true
		}
	}
	if !found {
		t.Errorf("failed is %+v, want not-a-conversion", row.Failed)
	}
	if row.Delivery == "" {
		t.Errorf("the row publishes no delivery")
	}
	// Cold titles may not double as the direct or warm-conversion films.
	set := runOptions{Direct: "Direct Film", Conversion: "Warm Film", Starts: 1}
	byName := map[string]string{"Direct Film": "id-1", "Warm Film": "id-2", "Cold Film": "id-3"}
	set.ColdTitles = []string{"Direct Film"}
	if _, err := resolveColdTitles(byName, []string{"Cold Film"}, set); err == nil {
		t.Error("a cold title overlapping --direct was accepted")
	}
	set.ColdTitles = []string{"Cold Film"}
	set.Starts = 1
	if _, err := resolveColdTitles(byName, []string{"Cold Film"}, set); err != nil {
		t.Errorf("a clean cold title was refused: %v", err)
	}
}

func TestBoundedReadTimeoutIsInconclusive(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	if _, err := drainBounded(reader, 100*time.Millisecond); !errors.Is(err, errNoAnswer) {
		t.Errorf("a stalled drain gave %v, want errNoAnswer: a timeout must never read as a cut", err)
	}
	if err := readOneByte(reader, 100*time.Millisecond); !errors.Is(err, errNoAnswer) {
		t.Errorf("a stalled read gave %v, want errNoAnswer", err)
	}
}

func TestOriginalsCheckFailsOnZeroAndHidesNames(t *testing.T) {
	empty := t.TempDir()
	before, err := snapshotOriginals(empty)
	if err != nil {
		t.Fatal(err)
	}
	zero := originalsCheck(empty, before, func() (map[string]fileState, error) { return before, nil })
	if zero.Status != "fail" {
		t.Errorf("zero originals read as %s, want fail: nothing read proves nothing", zero.Status)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "A Real Title (1999).mkv")
	if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err = snapshotOriginals(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("afterwards"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := originalsCheck(dir, before, func() (map[string]fileState, error) { return snapshotOriginals(dir) })
	if changed.Status != "fail" {
		t.Fatalf("a touched original read as %s, want fail", changed.Status)
	}
	if strings.Contains(changed.Detail, "A Real Title") {
		t.Errorf("the check publishes a file's name: %s", changed.Detail)
	}
	if !strings.Contains(changed.Detail, "sha256") {
		t.Errorf("the check publishes no hash beside the count: %s", changed.Detail)
	}
}

func TestRunProblemsDriveTheExit(t *testing.T) {
	rep := report{
		Gates: []gateRow{
			{ID: "g1-direct", Verdict: "pass"},
			{ID: "g4-resume", Verdict: "miss"},
		},
		Checks: []check{
			{ID: "originals-unchanged", Status: "pass"},
			{ID: "hard-limit-saturation-decline", Status: "not-run"},
		},
	}
	problems := runProblems(rep, false)
	if len(problems) != 2 {
		t.Fatalf("problems are %v, want the miss and the not-run", problems)
	}
	allowed := runProblems(rep, true)
	if len(allowed) != 1 || !strings.Contains(allowed[0], "miss") {
		t.Fatalf("with not-run allowed, problems are %v, want only the miss", allowed)
	}
	clean := report{
		Gates:  []gateRow{{ID: "g1-direct", Verdict: "pass"}, {ID: "g1-warm-conversion", Verdict: "no-gate"}},
		Checks: []check{{ID: "originals-unchanged", Status: "pass"}},
	}
	if problems := runProblems(clean, false); len(problems) != 0 {
		t.Errorf("a clean run reads as having problems: %v", problems)
	}
}

func TestClientCapturesAnswerAndRefusalBodies(t *testing.T) {
	api := newClient("http://localhost:1")
	api.capture([]byte(`{"service":"jellyscale","reason":"machines-busy","action":"retry"}`))
	api.capture([]byte(`{"films":[],"next":null}`))
	if got := len(api.answerBodies()); got != 2 {
		t.Fatalf("captured %d answer bodies, want 2", got)
	}
	if got := len(api.refusalBodies()); got != 1 {
		t.Fatalf("captured %d refusal bodies, want 1", got)
	}
}

func TestAnswerBodiesScanCredentialsNotTheirOwnLinks(t *testing.T) {
	credential := "pilot-credential-value"
	link := "/api/stream/v1/playbacks/" + strings.Repeat("a", 43) + "/film.mkv"
	// A Play answer carries its link to its owner: not a leak. The same
	// link in a log or an error is.
	found := scanTexts(
		map[string]string{"body-0": `{"link":"` + link + `"}`},
		[]string{credential}, nil, "errors-")
	if len(found) != 0 {
		t.Errorf("a Play answer's own link read as a leak: %v", found)
	}
	found = scanTexts(
		map[string]string{"body-0": `{"echo":"` + credential + `"}`},
		[]string{credential}, nil, "errors-")
	if len(found) != 1 || found[0].Kind != "credential" {
		t.Errorf("a credential echoed in an answer body was not found: %v", found)
	}
	found = scanTexts(
		map[string]string{"log-0": "served " + link + "\n"},
		[]string{credential}, nil, "errors-")
	if len(found) != 1 || found[0].Kind != "link" {
		t.Errorf("a link in a log was not found: %v", found)
	}
}

func TestReportMarksReferencePlayer(t *testing.T) {
	rep := report{Target: "http://localhost:8420", StartedAt: "2026-01-01T00:00:00Z", Evidence: evidenceLabel}
	gate := newGate("g1-direct", "G1 direct play (warm)", millis(2000))
	gate.ok(250 * time.Millisecond)
	rep.Gates = append(rep.Gates, gate.row())
	markdown := rep.markdown()
	if !strings.Contains(markdown, evidenceLabel) {
		t.Errorf("the summary does not label its timings:\n%s", markdown)
	}
	if !strings.Contains(markdown, "G1 direct play (warm)") {
		t.Errorf("the summary is missing the gate:\n%s", markdown)
	}
}
