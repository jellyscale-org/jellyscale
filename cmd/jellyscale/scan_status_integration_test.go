//go:build integration

package main_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

func TestScanStatusCommandAndWorkerWatchMetrics(t *testing.T) {
	database := servertest.NewDatabase(t)
	env := servertest.Env(database.Password)
	servertest.StartServing(t, database)

	madeDir := t.TempDir()
	watchedDir := t.TempDir()
	disabledDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(watchedDir, "Lantern Harbor (2024)"), 0o755); err != nil {
		t.Fatal(err)
	}

	lines := append(servertest.Settings(t, database, "127.0.0.1:0"),
		"made.location = made",
		"location.made.kind = disk", "location.made.path = "+madeDir,
		"location.watched.kind = disk", "location.watched.path = "+watchedDir,
		"location.disabled.kind = disk", "location.disabled.path = "+disabledDir,
		"location.disabled.watch = off",
		"scan.interval = off",
		"metricsListen = 127.0.0.1:0",
	)
	cfgPath := servertest.ConfigFile(t, lines)
	worker := servertest.Start(t, env, "worker", "--config", cfgPath)
	worker.Await(t, "the scan at start", regexp.MustCompile(`(?m)^Scan \S+ finished: `))

	var statusOut string
	servertest.WaitUntil(t, "worker persists healthy and disabled watch status", func() bool {
		out, code := servertest.Run(t, env, "scan", "status", "--config", cfgPath)
		if code != 0 {
			t.Fatalf("jellyscale scan status exited %d:\n%s", code, out)
		}
		statusOut = out
		return strings.Contains(statusOut, "Discovery mode: watching (inotify)") &&
			strings.Contains(statusOut, "Watcher health: healthy") &&
			strings.Contains(statusOut, "Watcher health: disabled")
	})

	for _, want := range []string{
		"Location watched (disk, watch = auto):",
		"Discovery mode: watching (inotify)",
		"Watcher health: healthy",
		"Last full reconciliation:",
		"Location disabled (disk, watch = off):",
		"Discovery mode: none until a requested scan",
		"Watcher health: disabled",
		"Reason: disabled by configuration",
	} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("scan status missing %q:\n%s", want, statusOut)
		}
	}
	if strings.Contains(statusOut, "events may have been missed") {
		t.Errorf("clean worker start should not report missed events:\n%s", statusOut)
	}

	body := scrapeMetrics(t, worker)
	wantMetrics(t, body,
		`jellyscale_watch_state{location="watched",state="healthy"} 1`,
		`jellyscale_watch_discovery_mode{location="watched",mode="inotify"} 1`,
		`jellyscale_watch_state{location="disabled",state="disabled"} 1`,
		`jellyscale_watch_discovery_mode{location="disabled",mode="none"} 1`,
		`jellyscale_watch_missed_events_needs_scan{location="watched"} 0`,
		`jellyscale_watch_last_reconciliation_timestamp_seconds{location="watched"}`,
	)
	if strings.Contains(body, "Lantern") || strings.Contains(body, watchedDir) || strings.Contains(body, disabledDir) {
		t.Errorf("/metrics leaked title or file path")
	}
}
