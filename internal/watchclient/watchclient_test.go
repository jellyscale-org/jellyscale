package watchclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/watch"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseServerURLAndNewClientSecurity(t *testing.T) {
	if _, err := ParseServerURL("http://jellyscale.example.org", false); err == nil {
		t.Fatal("plain http:// must be refused without opt-in")
	}
	u, err := ParseServerURL("http://127.0.0.1:8420/", true)
	if err != nil {
		t.Fatalf("http:// with opt-in failed: %v", err)
	}
	if u.String() != "http://127.0.0.1:8420" {
		t.Fatalf("trimmed URL = %q, want no trailing slash", u.String())
	}
	u, err = ParseServerURL("https://jellyscale.example.org/sub/", false)
	if err != nil {
		t.Fatalf("https:// with prefix failed: %v", err)
	}
	if u.String() != "https://jellyscale.example.org/sub" {
		t.Fatalf("trimmed prefix URL = %q", u.String())
	}
	for _, bad := range []string{
		"",
		"ftp://jellyscale.example.org",
		"https://",
		"https://:8420",
		"https://user:pass@jellyscale.example.org",
		"https://jellyscale.example.org?token=abc",
		"https://jellyscale.example.org#frag",
		"https://jellyscale.example.org/bad path",
	} {
		if _, err := ParseServerURL(bad, true); err == nil {
			t.Errorf("ParseServerURL(%q) succeeded, want error", bad)
		}
	}

	httpURL, _ := url.Parse("http://127.0.0.1:8420")
	if _, err := NewClient(ClientConfig{BaseURL: httpURL, Token: testToken}); err == nil {
		t.Fatal("NewClient must refuse plain http:// when AllowInsecureHTTP is false")
	}
	if _, err := NewClient(ClientConfig{BaseURL: httpURL, Token: "", AllowInsecureHTTP: true}); err == nil {
		t.Fatal("NewClient must refuse empty token")
	}
	if _, err := NewClient(ClientConfig{BaseURL: httpURL, Token: "bad token with space", AllowInsecureHTTP: true}); err == nil {
		t.Fatal("NewClient must refuse token with whitespace")
	}

	// Verify redirects are refused so Authorization is never forwarded.
	redirectHits := atomic.Int32{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	redirURL, _ := url.Parse(redirector.URL)
	client, err := NewClient(ClientConfig{
		BaseURL:           redirURL,
		Token:             testToken,
		AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SendHeartbeat(context.Background(), "films", "healthy", "", 1); err == nil {
		t.Fatal("redirect response must not succeed")
	}
	if got := redirectHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d requests; Authorization may have leaked", got)
	}

	// Verify 200 OK non-JSON HTML proxy pages and empty bodies fail heartbeat validation.
	for _, body := range []string{"<html>ok</html>", "", "{}"} {
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		}))
		badURL, _ := url.Parse(badSrv.URL)
		badClient, err := NewClient(ClientConfig{BaseURL: badURL, Token: testToken, AllowInsecureHTTP: true})
		if err != nil {
			badSrv.Close()
			t.Fatal(err)
		}
		if err := badClient.SendHeartbeat(context.Background(), "films", "healthy", "", 1); err == nil {
			badSrv.Close()
			t.Fatalf("SendHeartbeat accepted invalid 200 body %q", body)
		}
		badSrv.Close()
	}
}

func TestValidateFolderPathAndSanitizeReason(t *testing.T) {
	for _, valid := range []string{"", "Films", "Shows/Cobalt Harbor (2024)/Season 01"} {
		if !ValidateFolderPath(valid) {
			t.Errorf("ValidateFolderPath(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"/abs",
		"trailing/",
		"../escape",
		"a/../b",
		"a/./b",
		"a//b",
		`a\b`,
		"bad\nname",
		strings.Repeat("a", MaxFolderBytes+1),
		string([]byte{0xff, 0xfe}),
	} {
		if ValidateFolderPath(invalid) {
			t.Errorf("ValidateFolderPath(%q) = true, want false", invalid)
		}
	}
	got := sanitizeReason("line1\nline2\t" + strings.Repeat("é", 200))
	if len(got) > MaxReasonBytes {
		t.Fatalf("sanitizeReason len = %d > %d", len(got), MaxReasonBytes)
	}
	if strings.ContainsAny(got, "\n\t\x00") {
		t.Fatalf("sanitizeReason left control chars: %q", got)
	}
}

func TestClientRefusalsNeverLeakToken(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantSubstr string
		wantRetry  bool
	}{
		{"unauthorized", http.StatusUnauthorized, `{"reason":"unauthorized","action":"check-credentials"}`, "401", false},
		{"forbidden", http.StatusForbidden, `{"reason":"forbidden"}`, "403", false},
		{"unknown location", http.StatusNotFound, `{"reason":"unknown-location"}`, "unknown-location", false},
		{"disabled", http.StatusNotFound, `{"reason":"disabled"}`, "disabled", false},
		{"version mismatch", http.StatusConflict, `{"reason":"unsupported-version","supportedVersion":2}`, "version 2", false},
		{"invalid path", http.StatusBadRequest, `{"reason":"invalid-path","index":1}`, "index 1", false},
		{"rate limited", http.StatusTooManyRequests, `{"reason":"rate-limited"}`, "429", true},
		{"unavailable", http.StatusServiceUnavailable, `{"reason":"unavailable"}`, "503", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotVer, gotCT string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotVer = r.Header.Get(VersionHeader)
				gotCT = r.Header.Get("Content-Type")
				if tc.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "7")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			u, _ := url.Parse(srv.URL)
			client, err := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.SendHints(context.Background(), "films", []WireHint{{Folder: "A"}, {Folder: "B"}})
			if err == nil {
				t.Fatal("expected error")
			}
			if gotAuth != "Bearer "+testToken || gotVer != "1" || gotCT != "application/json" {
				t.Fatalf("unexpected headers auth=%q ver=%q ct=%q", gotAuth, gotVer, gotCT)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantSubstr) {
				t.Errorf("error %q missing %q", msg, tc.wantSubstr)
			}
			if strings.Contains(msg, testToken) {
				t.Errorf("error leaked credential: %q", msg)
			}
			if IsRetryable(err) != tc.wantRetry {
				t.Errorf("IsRetryable = %v, want %v", IsRetryable(err), tc.wantRetry)
			}
			if tc.status == http.StatusTooManyRequests {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.RetryAfter != 7*time.Second {
					t.Errorf("RetryAfter = %v, want 7s", apiErr)
				}
			}
		})
	}
}

type fakeWatcher struct {
	run func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error
}

func (f fakeWatcher) Run(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
	return f.run(ctx, emit, hooks)
}

func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			match := true
			for k, v := range labels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					match = false
					break
				}
			}
			if match {
				if m.Gauge != nil {
					return m.Gauge.GetValue(), true
				}
				if m.Counter != nil {
					return m.Counter.GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func waitForCondition(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		<-ticker.C
	}
}

func TestRunnerBacklogRetryOverflowAndIndependentCatchUpBackoff(t *testing.T) {
	var (
		mu             sync.Mutex
		hintsAttempts  int
		hintsReceived  []WireHint
		catchUpReasons []string
		catchUp429Once bool
		failHints      = true
		heartbeats     []struct {
			health string
			count  int
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(CapabilitiesHeader, CapabilityOpenFiles)
		switch r.URL.Path {
		case Prefix + "catch-up":
			var body struct {
				Location string `json:"location"`
				Reason   string `json:"reason"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			if !catchUp429Once {
				catchUp429Once = true
				mu.Unlock()
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"reason":"rate-limited"}`))
				return
			}
			catchUpReasons = append(catchUpReasons, body.Reason)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued","scanQueued":true,"protocolVersion":1}`))
		case Prefix + "hints":
			var body struct {
				Location string     `json:"location"`
				Hints    []WireHint `json:"hints"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			hintsAttempts++
			if failHints {
				mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"reason":"unavailable"}`))
				return
			}
			hintsReceived = append(hintsReceived, body.Hints...)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(body.Hints), "protocolVersion": 1})
		case Prefix + "heartbeat":
			var body struct {
				Health     string `json:"health"`
				WatchCount int    `json:"watchCount"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			heartbeats = append(heartbeats, struct {
				health string
				count  int
			}{body.Health, body.WatchCount})
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"recorded","protocolVersion":1}`))
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	client, err := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	var logBuf bytes.Buffer
	runner := NewRunner(RunnerConfig{
		Client:            client,
		Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
		MaxBacklog:        2,
		HeartbeatInterval: time.Hour,
		RetryBase:         25 * time.Millisecond,
		RetryMax:          100 * time.Millisecond,
		Log:               slog.New(slog.NewJSONHandler(&logBuf, nil)),
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 42)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()

	emit := <-emitCh
	// Wait until the initial heartbeat is sent and initial catch-up hit 429.
	waitForCondition(t, "initial heartbeat", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(heartbeats) >= 1 && catchUp429Once
	})

	// Emit 4 hints into a backlog capped at 2:
	// - "FolderA" twice (coalesced; NeedsStability OR'd from OpenFiles)
	// - "FolderB" kept
	// - "FolderC" dropped (overflow triggers catch-up)
	_ = emit(ctx, []watch.Hint{
		{Location: "films", Folder: "FolderA", OpenFiles: []string{"part.mkv"}},
		{Location: "films", Folder: "FolderA", NeedsStability: false},
		{Location: "films", Folder: "FolderB"},
		{Location: "films", Folder: "FolderC"},
	})

	// First hints attempt fails with 503; verify retry metric and backlog kept.
	waitForCondition(t, "first failed hints attempt", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return hintsAttempts >= 1
	})

	// Bring hints endpoint back online; backlog must deliver FolderA (NeedsStability=true) and FolderB.
	mu.Lock()
	failHints = false
	mu.Unlock()

	waitForCondition(t, "hints delivered after recovery", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(hintsReceived) == 2
	})
	waitForCondition(t, "catch-up delivered after 429 retry", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(catchUpReasons) >= 1
	})

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if hintsReceived[0].Folder != "FolderA" || hintsReceived[0].OpenFiles == nil || len(*hintsReceived[0].OpenFiles) != 1 || (*hintsReceived[0].OpenFiles)[0] != "part.mkv" {
		t.Errorf("FolderA = %+v, want preserved OpenFiles=[part.mkv] when later hint has nil OpenFiles", hintsReceived[0])
	}
	if hintsReceived[1].Folder != "FolderB" || hintsReceived[1].NeedsStability {
		t.Errorf("FolderB = %+v, want NeedsStability=false", hintsReceived[1])
	}
	if dropped, ok := metricValue(t, reg, "jellyscale_remote_watch_hints_dropped_total", map[string]string{"location": "films", "reason": "backlog_overflow"}); !ok || dropped != 1 {
		t.Errorf("backlog_overflow dropped = %v (present=%v), want 1", dropped, ok)
	}
	if retried, ok := metricValue(t, reg, "jellyscale_remote_watch_hints_retried_total", map[string]string{"location": "films"}); !ok || retried < 2 {
		t.Errorf("hints_retried_total = %v (present=%v), want >= 2", retried, ok)
	}
	if strings.Contains(logBuf.String(), testToken) || strings.Contains(logBuf.String(), "FolderA") {
		t.Errorf("logs leaked token or folder name: %s", logBuf.String())
	}
}

func TestRunnerDropsSingleBadHintByIndex(t *testing.T) {
	var (
		mu       sync.Mutex
		accepted []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != Prefix+"hints" {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued","scanQueued":true}`))
			return
		}
		var body struct {
			Hints []WireHint `json:"hints"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for i, h := range body.Hints {
			if h.Folder == "Bad" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"reason": "invalid-path", "index": i})
				return
			}
		}
		mu.Lock()
		for _, h := range body.Hints {
			accepted = append(accepted, h.Folder)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(body.Hints)})
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	runner := NewRunner(RunnerConfig{
		Client:            client,
		Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
		HeartbeatInterval: time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 1)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()
	emit := <-emitCh
	_ = emit(ctx, []watch.Hint{{Folder: "Bad"}, {Folder: "Good"}})
	waitForCondition(t, "Good accepted after Bad dropped", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(accepted) == 1 && accepted[0] == "Good"
	})
	cancel()
	<-done

	if dropped, ok := metricValue(t, reg, "jellyscale_remote_watch_hints_dropped_total", map[string]string{"location": "films", "reason": "rejected"}); !ok || dropped != 1 {
		t.Errorf("rejected dropped = %v (present=%v), want 1", dropped, ok)
	}
}

func TestRunnerENOSPCAndOverflowAndUnsupported(t *testing.T) {
	t.Run("ENOSPC reports degraded then recovers with catch-up", func(t *testing.T) {
		var (
			mu             sync.Mutex
			hearts         []string
			reasons        []string
			catchUpReasons []string
			attempt        atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case Prefix + "heartbeat":
				var body struct {
					Health     string `json:"health"`
					Reason     string `json:"reason"`
					WatchCount int    `json:"watchCount"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				hearts = append(hearts, body.Health)
				reasons = append(reasons, body.Reason)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"recorded"}`))
			case Prefix + "catch-up":
				var body struct {
					Reason string `json:"reason"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				catchUpReasons = append(catchUpReasons, body.Reason)
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"queued"}`))
			}
		}))
		defer srv.Close()

		u, _ := url.Parse(srv.URL)
		client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
		var logBuf bytes.Buffer
		runner := NewRunner(RunnerConfig{
			Client:            client,
			Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
			RetryInterval:     20 * time.Millisecond,
			HeartbeatInterval: time.Hour,
			Log:               slog.New(slog.NewJSONHandler(&logBuf, nil)),
			ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
			NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
				return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
					if attempt.Add(1) == 1 {
						return watch.ErrWatchLimit
					}
					hooks.OnStatus(watch.HealthHealthy, "", 12)
					<-ctx.Done()
					return ctx.Err()
				}}
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runner.Run(ctx)
		}()
		waitForCondition(t, "degraded then healthy heartbeat and catch-up", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(hearts) >= 2 && hearts[0] == watch.HealthDegraded && hearts[1] == watch.HealthHealthy && len(catchUpReasons) == 1
		})
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(reasons[0], "max_user_watches") {
			t.Errorf("degraded reason = %q, want max_user_watches guidance", reasons[0])
		}
		if catchUpReasons[0] != "watcher restarted after ENOSPC" {
			t.Errorf("catchUp reason = %q, want watcher restarted after ENOSPC", catchUpReasons[0])
		}
		if !strings.Contains(logBuf.String(), "sysctl -w fs.inotify.max_user_watches") {
			t.Errorf("logs missing sysctl guidance:\n%s", logBuf.String())
		}
	})

	t.Run("overflow rebuilds and requests catch-up after rebuild", func(t *testing.T) {
		var (
			mu             sync.Mutex
			events         []string
			catchUpReasons []string
			attempt        atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == Prefix+"catch-up" {
				var body struct {
					Reason string `json:"reason"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				catchUpReasons = append(catchUpReasons, body.Reason)
				events = append(events, "catch-up:"+body.Reason)
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"status":"queued"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"recorded"}`))
		}))
		defer srv.Close()

		u, _ := url.Parse(srv.URL)
		client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
		runner := NewRunner(RunnerConfig{
			Client:            client,
			Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
			HeartbeatInterval: time.Hour,
			ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
			NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
				return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
					n := attempt.Add(1)
					if n == 1 {
						hooks.OnStatus(watch.HealthHealthy, "", 5)
						waitForCondition(t, "initial catch-up", func() bool {
							mu.Lock()
							defer mu.Unlock()
							return len(catchUpReasons) == 1
						})
						hooks.OnOverflow()
						return watch.ErrOverflow
					}
					mu.Lock()
					events = append(events, "rebuilt")
					mu.Unlock()
					hooks.OnStatus(watch.HealthHealthy, "", 5)
					<-ctx.Done()
					return ctx.Err()
				}}
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runner.Run(ctx)
		}()
		waitForCondition(t, "overflow catch-up after rebuild", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(catchUpReasons) == 2
		})
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(events, ","); got != "catch-up:watcher started,rebuilt,catch-up:inotify queue overflow" {
			t.Errorf("event order = %q, want catch-up after rebuild", got)
		}
	})

	t.Run("unsupported filesystem sends periodic heartbeats", func(t *testing.T) {
		var heartCount atomic.Int32
		var lastHealth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == Prefix+"heartbeat" {
				var body struct {
					Health string `json:"health"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastHealth.Store(body.Health)
				heartCount.Add(1)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"recorded"}`))
		}))
		defer srv.Close()

		u, _ := url.Parse(srv.URL)
		client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
		runner := NewRunner(RunnerConfig{
			Client:            client,
			Mappings:          []Mapping{{Location: "films", Path: "/mnt/nfs"}},
			HeartbeatInterval: 20 * time.Millisecond,
			ProbeFS: func(string) watch.Capability {
				return watch.Capability{Watchable: false, FSType: "nfs", Reason: "nfs mount detected via statfs"}
			},
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runner.Run(ctx)
		}()
		waitForCondition(t, "at least 2 unsupported heartbeats", func() bool {
			return heartCount.Load() >= 2
		})
		cancel()
		<-done
		if lastHealth.Load() != watch.HealthUnsupported {
			t.Errorf("lastHealth = %v, want unsupported", lastHealth.Load())
		}
	})
}

func TestRunner413SplitsAndSingleOversizedDropsWithCatchUp(t *testing.T) {
	var (
		mu             sync.Mutex
		accepted       []string
		catchUpReasons []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(CapabilitiesHeader, CapabilityOpenFiles)
		if r.URL.Path == Prefix+"catch-up" {
			var body struct {
				Reason string `json:"reason"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			catchUpReasons = append(catchUpReasons, body.Reason)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued"}`))
			return
		}
		if r.URL.Path == Prefix+"heartbeat" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"recorded"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 120 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"reason":"body-too-large"}`))
			return
		}
		var body struct {
			Hints []WireHint `json:"hints"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		for _, h := range body.Hints {
			accepted = append(accepted, h.Folder)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(body.Hints)})
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	runner := NewRunner(RunnerConfig{
		Client:            client,
		Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
		HeartbeatInterval: time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 1)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()
	emit := <-emitCh
	oversized := strings.Repeat("x", 150)
	_ = emit(ctx, []watch.Hint{
		{Folder: "A-" + strings.Repeat("a", 20)},
		{Folder: "B-" + strings.Repeat("b", 20)},
		{Folder: oversized},
	})
	waitForCondition(t, "small hints accepted and oversized dropped with catch-up", func() bool {
		mu.Lock()
		defer mu.Unlock()
		dropped, ok := metricValue(t, reg, "jellyscale_remote_watch_hints_dropped_total", map[string]string{"location": "films", "reason": "rejected"})
		return len(accepted) == 2 && ok && dropped == 1 && len(catchUpReasons) >= 2
	})
	cancel()
	<-done
}

func TestRunnerCatchUpGenerationAndBatchOverflow(t *testing.T) {
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var (
		mu      sync.Mutex
		reasons []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(CapabilitiesHeader, CapabilityOpenFiles)
		if r.URL.Path == Prefix+"catch-up" {
			var body struct {
				Reason string `json:"reason"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reasons = append(reasons, body.Reason)
			n := len(reasons)
			mu.Unlock()
			if n == 1 {
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-releaseFirst
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"recorded"}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
	hooksCh := make(chan watch.Hooks, 1)
	runner := NewRunner(RunnerConfig{
		Client:            client,
		Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
		HeartbeatInterval: time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 3)
				hooksCh <- hooks
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	reg := prometheus.NewRegistry()
	reg.MustRegister(runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()

	hooks := <-hooksCh
	<-firstEntered
	// Fire batch overflow while the initial SendCatchUp is still in flight.
	hooks.OnBatchOverflow()
	close(releaseFirst)

	waitForCondition(t, "second catch-up sent after in-flight batch overflow", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reasons) == 2
	})
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if reasons[0] != "watcher started" || reasons[1] != "watcher batch overflow" {
		t.Errorf("catch-up reasons = %v, want [watcher started, watcher batch overflow]", reasons)
	}
	if ov, ok := metricValue(t, reg, "jellyscale_remote_watch_overflows_total", map[string]string{"location": "films"}); !ok || ov != 1 {
		t.Errorf("overflows_total = %v (present=%v), want 1", ov, ok)
	}
}

func TestRunnerLegacyServerHoldsOpenFilesWithoutWireExtension(t *testing.T) {
	var (
		mu       sync.Mutex
		received []WireHint
		rawSeen  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Intentionally omit CapabilitiesHeader to simulate an older api.
		if r.URL.Path == Prefix+"hints" {
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Hints []WireHint `json:"hints"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			rawSeen = append(rawSeen, string(raw))
			received = append(received, body.Hints...)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": len(body.Hints)})
			return
		}
		if r.URL.Path == Prefix+"catch-up" {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"recorded"}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	client, _ := NewClient(ClientConfig{BaseURL: u, Token: testToken, AllowInsecureHTTP: true})
	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	runner := NewRunner(RunnerConfig{
		Client:            client,
		Mappings:          []Mapping{{Location: "films", Path: "/media/films"}},
		HeartbeatInterval: time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return fakeWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 1)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()
	emit := <-emitCh

	// Open file keeps OpenFolder held while CleanFolder proceeds without openFiles JSON.
	_ = emit(ctx, []watch.Hint{
		{Folder: "OpenFolder", OpenFiles: []string{"copy.mkv"}},
		{Folder: "CleanFolder"},
	})
	waitForCondition(t, "clean folder delivered while open folder held", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) == 1 && received[0].Folder == "CleanFolder"
	})
	if strings.Contains(rawSeen[0], "openFiles") || strings.Contains(rawSeen[0], "openOnly") {
		t.Fatalf("legacy server received unsupported open-file field: %s", rawSeen[0])
	}

	// Closing copy.mkv releases OpenFolder.
	_ = emit(ctx, []watch.Hint{{Folder: "OpenFolder", OpenFiles: []string{}}})
	waitForCondition(t, "open folder released after close", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) == 2 && received[1].Folder == "OpenFolder"
	})
	cancel()
	<-done
}
