// The runner's own arithmetic, proved without a deployment: percentiles
// over the successes alone with failures counted beside them, a touched
// original found, a leaked credential found, and a token file kept private.
// Nothing here measures a duration against a bound; the gates do that only
// in a run, against a deployment.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatePercentilesCountFailuresBesideThem(t *testing.T) {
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
