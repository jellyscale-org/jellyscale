//go:build integration

package main_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/remotehint"
	"jellyscale/internal/testenv/servertest"
)

func TestWatchCLISecurityAndRefusals(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef0123456789abcdef"
	dir := t.TempDir()

	t.Run("refuses plain http without opt-in", func(t *testing.T) {
		out, code := servertest.Run(t, []string{"JELLYSCALE_DISCOVERY_HINT_TOKEN=" + token},
			"watch", "--server", "http://127.0.0.1:8420", "--map", "films="+dir)
		if code == 0 {
			t.Fatalf("expected non-zero exit for plain http without opt-in:\n%s", out)
		}
		if !strings.Contains(out, "--allow-insecure-http") {
			t.Errorf("output missing --allow-insecure-http guidance:\n%s", out)
		}
		if strings.Contains(out, token) {
			t.Errorf("output leaked token:\n%s", out)
		}
	})

	t.Run("refuses unknown --token flag without echoing secret", func(t *testing.T) {
		out, code := servertest.Run(t, nil,
			"watch", "--server", "https://jellyscale.example.org", "--map", "films="+dir, "--token="+token)
		if code == 0 {
			t.Fatalf("expected non-zero exit for --token flag:\n%s", out)
		}
		if strings.Contains(out, token) {
			t.Errorf("output leaked token passed to --token:\n%s", out)
		}
	})

	t.Run("reports auth, unknown location, and version refusals cleanly", func(t *testing.T) {
		cases := []struct {
			name       string
			status     int
			body       string
			wantSubstr string
		}{
			{"auth 401", http.StatusUnauthorized, `{"reason":"unauthorized","action":"check-credentials"}`, "401"},
			{"unknown location 404", http.StatusNotFound, `{"reason":"unknown-location","action":"check-configuration"}`, "unknown-location"},
			{"version mismatch 409", http.StatusConflict, `{"reason":"unsupported-version","supportedVersion":2}`, "version 2"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(srv.Close)

				proc := servertest.Start(t, []string{"JELLYSCALE_DISCOVERY_HINT_TOKEN=" + token},
					"watch", "--server", srv.URL, "--allow-insecure-http", "--map", "films="+dir)
				proc.Await(t, "refusal log", regexp.MustCompile(`"msg":"remote discovery request refused"`))
				proc.Terminate()
				if code := proc.ExitCode(t); code != 0 {
					t.Errorf("watch exited %d on SIGTERM, want 0:\n%s", code, proc.Out().String())
				}
				out := proc.Out().String()
				if !strings.Contains(out, tc.wantSubstr) {
					t.Errorf("output missing %q:\n%s", tc.wantSubstr, out)
				}
				if strings.Contains(out, token) {
					t.Errorf("output leaked token:\n%s", out)
				}
			})
		}
	})
}

func TestWatchEndToEndSettleCopyRestartAndStatus(t *testing.T) {
	database := servertest.NewDatabase(t)
	token := "abcdef0123456789abcdef0123456789abcdef0123456789"
	dbEnv := servertest.Env(database.Password)
	apiEnv := append(servertest.Env(database.Password),
		"JELLYSCALE_IDENTITY_CLIENT_SECRET=test-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"JELLYSCALE_DISCOVERY_HINT_TOKEN="+token,
	)
	// Remote watcher receives ONLY the hint token (no database env vars).
	watchEnv := []string{"JELLYSCALE_DISCOVERY_HINT_TOKEN=" + token}

	servertest.StartServing(t, database)

	madeDir := t.TempDir()
	filmsDir := t.TempDir()

	lines := append(servertest.Settings(t, database, "127.0.0.1:0"),
		"made.location = made",
		"location.made.kind = disk", "location.made.path = "+madeDir,
		"location.films.kind = disk", "location.films.path = "+filmsDir,
		"location.films.watch = off",
		"scan.interval = off",
		"metricsListen = 127.0.0.1:0",
	)
	cfgPath := servertest.ConfigFile(t, lines)

	api := servertest.Start(t, apiEnv, "api", "--config", cfgPath)
	apiBase := "http://" + api.Await(t, "api listening", servertest.ListenedLine)[1]
	api.Await(t, "api ready", regexp.MustCompile(`(?m)^Ready: jellyscale api`))

	worker := servertest.Start(t, dbEnv, "worker", "--config", cfgPath)
	worker.Await(t, "worker start scan", regexp.MustCompile(`(?m)^Scan \S+ finished: `))

	watcher := servertest.Start(t, watchEnv,
		"watch",
		"--server", apiBase,
		"--allow-insecure-http",
		"--map", "films="+filmsDir,
		"--flush-window", "150ms",
		"--heartbeat-interval", "1s",
		"--metrics-listen", "127.0.0.1:0",
	)
	watcher.Await(t, "watcher started", regexp.MustCompile(`(?m)^Watching 1 location\(s\)`))

	// Verify scan status displays live remote watcher health and startup catch-up
	// recorded missed-events because scan.interval = off.
	var statusOut string
	servertest.WaitUntil(t, "remote watcher healthy heartbeat and startup catch-up", func() bool {
		out, code := servertest.Run(t, dbEnv, "scan", "status", "--config", cfgPath)
		if code != 0 {
			t.Fatalf("scan status exited %d:\n%s", code, out)
		}
		statusOut = out
		return strings.Contains(out, "Remote watcher: healthy") &&
			strings.Contains(out, "Missed events:")
	})
	if !strings.Contains(statusOut, "1 directories watched") {
		t.Errorf("scan status missing watch count:\n%s", statusOut)
	}

	// Create the film folder and wait for the watcher to register its watch
	// before opening the file so we test direct IN_CREATE/IN_CLOSE_WRITE
	// open-writer protection end to end.
	filmFolder := filepath.Join(filmsDir, "Cobalt Harbor (2024)")
	if err := os.MkdirAll(filmFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	servertest.WaitUntil(t, "watcher adds watch for new film folder", func() bool {
		out, code := servertest.Run(t, dbEnv, "scan", "status", "--config", cfgPath)
		return code == 0 && strings.Contains(out, "2 directories watched")
	})

	filmPath := filepath.Join(filmFolder, "Cobalt Harbor (2024).mkv")
	f, err := os.OpenFile(filmPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("partial-header")); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}

	// Complete a separate control film and wait until it flows all the way
	// through watch -> api -> worker -> titles; the still-open copy must not
	// have emitted a hint or appeared in titles.
	controlFolder := filepath.Join(filmsDir, "Amber Ridge (2024)")
	if err := os.MkdirAll(controlFolder, 0o755); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controlFolder, "Amber Ridge (2024).mkv"), []byte("complete-control-film"), 0o644); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	servertest.WaitUntil(t, "control film appears in items while first copy stays open", func() bool {
		return servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Amber Ridge'") == 1
	})
	if n := servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Cobalt Harbor'"); n != 0 {
		_ = f.Close()
		t.Fatalf("in-progress copy appeared in items before close (rows=%d)", n)
	}
	if n := servertest.CountRows(t, database.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = 'Cobalt Harbor (2024)'"); n != 0 {
		_ = f.Close()
		t.Fatalf("in-progress copy emitted scan_hints before close (rows=%d)", n)
	}

	// Complete the copy and measure latency until the title appears in Jellyscale.
	if _, err := f.Write([]byte("-completed-payload")); err != nil {
		t.Fatal(err)
	}
	closedAt := time.Now()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	servertest.WaitUntil(t, "completed film appears in items", func() bool {
		return servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Cobalt Harbor'") == 1
	})
	t.Logf("end-to-end watch->api->worker title discovery latency: %s", time.Since(closedAt).Round(time.Millisecond))

	// Check metrics expose bounded watcher counters with zero titles, paths, or credentials.
	body := scrapeMetrics(t, watcher)
	wantMetrics(t, body,
		`jellyscale_remote_watch_state{location="films",state="healthy"} 1`,
		`jellyscale_remote_watch_directories{location="films"} 3`,
		`jellyscale_remote_watch_hints_sent_total{location="films"} 2`,
		`jellyscale_remote_watch_requests_total{endpoint="hints",result="accepted"} 2`,
		`jellyscale_remote_watch_requests_total{endpoint="catch-up",result="accepted"} 1`,
		`jellyscale_remote_watch_requests_total{endpoint="heartbeat",result="accepted"}`,
	)
	for _, secret := range []string{"Cobalt Harbor", "Amber Ridge", filmsDir, token, remotehint.VersionHeader} {
		if strings.Contains(body, secret) {
			t.Errorf("/metrics leaked %q", secret)
		}
	}

	// Clean SIGTERM shutdown exits 0.
	watcher.Terminate()
	if code := watcher.ExitCode(t); code != 0 {
		t.Errorf("watch exited %d on SIGTERM, want 0:\n%s", code, watcher.Out().String())
	}

	// Verify restart requests catch-up against api (using a clean scheduled-scans config).
	schedDB := servertest.NewDatabase(t)
	schedEnv := append(servertest.Env(schedDB.Password),
		"JELLYSCALE_IDENTITY_CLIENT_SECRET=test-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"JELLYSCALE_DISCOVERY_HINT_TOKEN="+token,
	)
	servertest.StartServing(t, schedDB)
	schedLines := append(servertest.Settings(t, schedDB, "127.0.0.1:0"),
		"made.location = made",
		"location.made.kind = disk", "location.made.path = "+t.TempDir(),
		"location.films.kind = disk", "location.films.path = "+filmsDir,
		"location.films.watch = off",
		"scan.interval = 5m",
	)
	schedAPI := servertest.Start(t, schedEnv, "api", "--config", servertest.ConfigFile(t, schedLines))
	schedBase := "http://" + schedAPI.Await(t, "sched api listening", servertest.ListenedLine)[1]
	schedAPI.Await(t, "sched api ready", regexp.MustCompile(`(?m)^Ready: jellyscale api`))

	restarted := servertest.Start(t, watchEnv,
		"watch", "--server", schedBase, "--allow-insecure-http", "--map", "films="+filmsDir)
	servertest.WaitUntil(t, "restarted watcher queues catch-up scan", func() bool {
		return servertest.CountRows(t, schedDB.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'") == 1
	})
	restarted.Terminate()
	if code := restarted.ExitCode(t); code != 0 {
		t.Errorf("restarted watch exited %d on SIGTERM, want 0:\n%s", code, restarted.Out().String())
	}
}

func TestWatchOpenWriterProtectionSiblingCloseAndSettleWindow(t *testing.T) {
	database := servertest.NewDatabase(t)
	token := "fedcba9876543210fedcba9876543210fedcba9876543210"
	dbEnv := servertest.Env(database.Password)
	apiEnv := append(servertest.Env(database.Password),
		"JELLYSCALE_IDENTITY_CLIENT_SECRET=test-client-secret",
		"JELLYSCALE_IDENTITY_SEAL_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"JELLYSCALE_DISCOVERY_HINT_TOKEN="+token,
	)
	watchEnv := []string{"JELLYSCALE_DISCOVERY_HINT_TOKEN=" + token}

	servertest.StartServing(t, database)

	madeDir := t.TempDir()
	filmsDir := t.TempDir()
	lines := append(servertest.Settings(t, database, "127.0.0.1:0"),
		"made.location = made",
		"location.made.kind = disk", "location.made.path = "+madeDir,
		"location.films.kind = disk", "location.films.path = "+filmsDir,
		"location.films.watch = off",
		"scan.interval = off",
	)
	cfgPath := servertest.ConfigFile(t, lines)

	api := servertest.Start(t, apiEnv, "api", "--config", cfgPath)
	apiBase := "http://" + api.Await(t, "api listening", servertest.ListenedLine)[1]
	api.Await(t, "api ready", regexp.MustCompile(`(?m)^Ready: jellyscale api`))

	worker := servertest.Start(t, dbEnv, "worker", "--config", cfgPath)
	worker.Await(t, "worker start scan", regexp.MustCompile(`(?m)^Scan \S+ finished: `))

	// Use production default flush window (500ms).
	watcher := servertest.Start(t, watchEnv,
		"watch",
		"--server", apiBase,
		"--allow-insecure-http",
		"--map", "films="+filmsDir,
		"--heartbeat-interval", "1s",
	)
	watcher.Await(t, "watcher started", regexp.MustCompile(`(?m)^Watching 1 location\(s\)`))

	folderA := filepath.Join(filmsDir, "Harbor Copy (2024)")
	folderB := filepath.Join(filmsDir, "Settle Window (2024)")
	for _, dir := range []string{folderA, folderB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	servertest.WaitUntil(t, "watcher adds both film folders", func() bool {
		out, code := servertest.Run(t, dbEnv, "scan", "status", "--config", cfgPath)
		return code == 0 && strings.Contains(out, "3 directories watched")
	})

	// 2A: Video opened & stalled FIRST, then sibling SRT closes in the same folder.
	fileA, err := os.OpenFile(filepath.Join(folderA, "Harbor Copy (2024).mkv"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileA.Write([]byte("partial-open-a")); err != nil {
		_ = fileA.Close()
		t.Fatal(err)
	}
	if err := fileA.Sync(); err != nil {
		_ = fileA.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folderA, "Harbor Copy (2024).en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0o644); err != nil {
		_ = fileA.Close()
		t.Fatal(err)
	}

	// 2B: Sibling SRT closes FIRST and lands in scan_hints; video is opened
	// AFTER the hint row exists, inside the 1.5s DefaultHintSettle window.
	if err := os.WriteFile(filepath.Join(folderB, "Settle Window (2024).en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0o644); err != nil {
		_ = fileA.Close()
		t.Fatal(err)
	}
	servertest.WaitUntil(t, "sibling hint for 2B exists in scan_hints before video opens", func() bool {
		return servertest.CountRows(t, database.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = 'Settle Window (2024)'") == 1
	})
	fileB, err := os.OpenFile(filepath.Join(folderB, "Settle Window (2024).mkv"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = fileA.Close()
		t.Fatal(err)
	}
	if _, err := fileB.Write([]byte("partial-open-b")); err != nil {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatal(err)
	}
	if err := fileB.Sync(); err != nil {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatal(err)
	}

	// Wait until BOTH sibling hints have been processed by the worker (the hint
	// rows are either deleted or hold active open markers after DefaultHintSettle)
	// AND a separate completed control film appears in items.
	controlDir := filepath.Join(filmsDir, "Beacon Film (2024)")
	if err := os.MkdirAll(controlDir, 0o755); err != nil {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controlDir, "Beacon Film (2024).mkv"), []byte("complete-beacon"), 0o644); err != nil {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatal(err)
	}
	servertest.WaitUntil(t, "control film discovered and both sibling hints settled", func() bool {
		beaconReady := servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Beacon Film'") == 1
		aObserved := servertest.CountRows(t, database.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = 'Harbor Copy (2024)' AND jsonb_path_exists(COALESCE(observed, '{}'::jsonb), '$.*.open ? (@ == true)')") == 1
		bObserved := servertest.CountRows(t, database.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = 'Settle Window (2024)' AND jsonb_path_exists(COALESCE(observed, '{}'::jsonb), '$.*.open ? (@ == true)')") == 1
		return beaconReady && aObserved && bObserved
	})

	// Wait past DefaultHintSettle + stability check to confirm neither open video is committed.
	settleTimer := time.NewTimer(2500 * time.Millisecond)
	<-settleTimer.C
	if n := servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Harbor Copy'"); n != 0 {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatalf("2A: still-open film appeared in items after sibling close (rows=%d)", n)
	}
	if n := servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Settle Window'"); n != 0 {
		_ = fileA.Close()
		_ = fileB.Close()
		t.Fatalf("2B: still-open film opened during settle window appeared in items (rows=%d)", n)
	}

	// Close both writers and verify both films appear promptly.
	if err := fileA.Close(); err != nil {
		_ = fileB.Close()
		t.Fatal(err)
	}
	if err := fileB.Close(); err != nil {
		t.Fatal(err)
	}
	servertest.WaitUntil(t, "both films appear after writers close", func() bool {
		return servertest.CountRows(t, database.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name IN ('Harbor Copy', 'Settle Window')") == 2
	})

	watcher.Terminate()
	if code := watcher.ExitCode(t); code != 0 {
		t.Errorf("watch exited %d on SIGTERM, want 0:\n%s", code, watcher.Out().String())
	}
}
