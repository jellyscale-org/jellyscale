//go:build integration

package main_test

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/remotehint"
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

func TestAPIRemoteDiscoveryHintsAndMetrics(t *testing.T) {
	database := servertest.NewDatabase(t)
	token := "0123456789abcdef0123456789abcdef0123456789abcdef"
	env := append(servertest.Env(database.Password),
		"JELLYSCALE_IDENTITY_CLIENT_SECRET=test-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"JELLYSCALE_DISCOVERY_HINT_TOKEN="+token,
	)
	servertest.StartServing(t, database)

	lines := append(servertest.Settings(t, database, "127.0.0.1:0"),
		"made.location = made",
		"location.made.kind = disk", "location.made.path = "+t.TempDir(),
		"location.films.kind = disk", "location.films.path = "+t.TempDir(),
		"metricsListen = 127.0.0.1:0",
	)
	cfgPath := servertest.ConfigFile(t, lines)
	api := servertest.Start(t, env, "api", "--config", cfgPath)
	base := "http://" + api.Await(t, "the listening line", servertest.ListenedLine)[1]
	api.Await(t, "api ready", regexp.MustCompile(`(?m)^Ready: jellyscale api`))

	post := func(endpoint, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+remotehint.Prefix+endpoint, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(remotehint.VersionHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	if resp := post("heartbeat", `{"location":"films","health":"healthy","watchCount":19}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d, want 200", resp.StatusCode)
	}
	if resp := post("hints", `{"location":"films","hints":[{"folder":"Films/Remote Film (2025)"}]}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("hints status = %d, want 202", resp.StatusCode)
	}
	if contract := servertest.Get(t, base, "/api/v1/contract"); contract.Status != http.StatusOK || bytes.Contains(contract.Body, []byte("/operator/v1/discovery")) {
		t.Fatalf("viewer contract unexpectedly changed or unavailable: status=%d", contract.Status)
	}

	out, code := servertest.Run(t, env, "scan", "status", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("scan status exited %d:\n%s", code, out)
	}
	if !strings.Contains(out, "Remote watcher: healthy (19 directories watched, last heard ") {
		t.Fatalf("scan status missing remote watcher line:\n%s", out)
	}

	metricsBody := scrapeMetrics(t, api)
	wantMetrics(t, metricsBody,
		`jellyscale_discovery_hint_requests_total{endpoint="heartbeat",result="accepted"} 1`,
		`jellyscale_discovery_hint_requests_total{endpoint="hints",result="accepted"} 1`,
		`jellyscale_discovery_hints_accepted_total{location="films"} 1`,
	)
	if strings.Contains(metricsBody, token) || strings.Contains(metricsBody, "Remote Film") {
		t.Fatalf("api /metrics leaked token or folder path")
	}
}
