package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/playback"
)

func TestParseReadinessFlags(t *testing.T) {
	cfg, err := parseReadinessFlags([]string{
		"--config", "server.toml",
		"--profile", "web-sdr,tv-4k-hdr",
		"--device", "a.json",
		"--device", "b.json",
		"--location", "films",
		"--scope", "library",
		"--severity", "warn",
		"--category", "dv-no-base-layer,no-keyframe-index",
		"--json",
		"--limit", "10",
		"--fail-on", "warn",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.format != "json" || cfg.scope != "library" || cfg.severity != "warn" || cfg.failOn != "warn" || cfg.limit != 10 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if !slices.Equal(cfg.profiles, []string{"web-sdr", "tv-4k-hdr"}) {
		t.Fatalf("profiles = %v", cfg.profiles)
	}
	if !slices.Equal(cfg.deviceFiles, []string{"a.json", "b.json"}) {
		t.Fatalf("deviceFiles = %v", cfg.deviceFiles)
	}
	if !slices.Equal(cfg.categories, []string{"dv-no-base-layer", "no-keyframe-index"}) {
		t.Fatalf("categories = %v", cfg.categories)
	}

	for name, args := range map[string][]string{
		"missing config":    {},
		"conflicting json":  {"--config", "a.toml", "--json", "--format", "text"},
		"bad format":        {"--config", "a.toml", "--format", "xml"},
		"bad scope":         {"--config", "a.toml", "--scope", "unknown"},
		"bad severity":      {"--config", "a.toml", "--severity", "fatal"},
		"bad fail-on":       {"--config", "a.toml", "--fail-on", "info"},
		"negative limit":    {"--config", "a.toml", "--limit", "-1"},
		"unknown category":  {"--config", "a.toml", "--category", "does-not-exist"},
		"trailing argument": {"--config", "a.toml", "extra"},
	} {
		if _, err := parseReadinessFlags(args); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLoadCustomReadinessDevicesDeduplicatesNames(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	p1 := filepath.Join(dir1, "web-sdr.json")
	p2 := filepath.Join(dir2, "web-sdr.json")
	const body = `{"delivery":["file"],"file":{"containers":["mp4"]},"video":[],"audio":[]}`
	if err := os.WriteFile(p1, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadCustomReadinessDevices([]string{p1, p2}, map[string]bool{"web-sdr": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0].Name != "web-sdr-2" || got[1].Name != "web-sdr-3" {
		t.Fatalf("unexpected custom names: %+v", got)
	}
}

func TestWriteReadinessReportSanitizesAndTruncates(t *testing.T) {
	year := 2026
	report := playback.ReadinessReport{
		GeneratedAt:       time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC),
		Scope:             playback.ReadinessScopeAll,
		ItemsScanned:      2,
		VersionsEvaluated: 2,
		CopiesEvaluated:   2,
		Transient: playback.ReadinessTransient{
			OutputVersion:        10,
			LiveWorkers:          2,
			BusyWorkers:          1,
			LatestScanID:         7,
			LatestScanState:      "finished",
			LatestScanNotesCount: 4,
		},
		Profiles: []playback.ReadinessProfileSummary{
			{Profile: "web-sdr", TotalVersions: 2, DirectPlay: 1, LiveReencodeBlocked: 1},
		},
		Summary: playback.ReadinessSummary{
			Total: 2, Errors: 1, Warnings: 1,
			ByCategory: map[string]int{
				playback.CatFileUnreadable:        1,
				playback.CatClusterTooSlowTonemap: 1,
			},
		},
		Findings: []playback.ReadinessFinding{
			{
				Scope: playback.ReadinessScopeLibrary, Category: playback.CatFileUnreadable,
				Severity: playback.ReadinessSeverityError, Title: "Bad\x1b[31m\tTitle", Year: &year,
				Summary: "unreadable\nstream",
			},
			{
				Scope: playback.ReadinessScopeCluster, Category: playback.CatClusterTooSlowTonemap,
				Severity: playback.ReadinessSeverityError, Title: "Slow Title", Profiles: []string{"web-sdr"},
				Summary: "cores are short",
			},
		},
	}

	var textBuf bytes.Buffer
	if err := writeReadinessReport(&textBuf, report, "text", 1); err != nil {
		t.Fatal(err)
	}
	text := textBuf.String()
	for _, want := range []string{
		"1. Transient Cluster & Background Snapshot",
		"jellyscale scan report --config FILE",
		"2. Intrinsic File / Container / Track Issues",
		"3. Profile Compatibility Matrix & Structural Cluster Limits",
		"Showing 1 of 2 findings",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\x1b[31m") || strings.Contains(text, "\tTitle") {
		t.Errorf("text output contains unsanitized control runes:\n%q", text)
	}

	var jsonBuf bytes.Buffer
	if err := writeReadinessReport(&jsonBuf, report, "json", 1); err != nil {
		t.Fatal(err)
	}
	var decoded readinessJSONOutput
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(decoded.Findings) != 1 || decoded.OmittedFindings != 1 || decoded.Summary.Total != 2 {
		t.Fatalf("unexpected JSON truncation: len=%d omitted=%d total=%d",
			len(decoded.Findings), decoded.OmittedFindings, decoded.Summary.Total)
	}

	// Verify --limit preserves higher-severity cluster errors ahead of lower-severity library warnings.
	ordered := report
	ordered.Findings = []playback.ReadinessFinding{
		{
			Scope: playback.ReadinessScopeCluster, Category: playback.CatClusterTooSlowTonemap,
			Severity: playback.ReadinessSeverityError, Title: "Cluster Error Title", Profiles: []string{"web-sdr"},
			Summary: "cores are short",
		},
		{
			Scope: playback.ReadinessScopeLibrary, Category: playback.CatNoKeyframeIndex,
			Severity: playback.ReadinessSeverityWarn, Title: "Library Warn Title",
			Summary: "no keyframe index",
		},
	}
	var limitBuf bytes.Buffer
	if err := writeReadinessReport(&limitBuf, ordered, "text", 1); err != nil {
		t.Fatal(err)
	}
	limitText := limitBuf.String()
	if !strings.Contains(limitText, "Cluster Error Title") || strings.Contains(limitText, "Library Warn Title") {
		t.Fatalf("text --limit 1 dropped higher-severity cluster error:\n%s", limitText)
	}
}
