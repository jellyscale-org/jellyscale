//go:build integration

package watchclient_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/remotehint"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/watch"
	"jellyscale/internal/watchclient"
)

type stubWatcher struct {
	run func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error
}

func (s stubWatcher) Run(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
	return s.run(ctx, emit, hooks)
}

func TestRemoteWatcherBacklogOverflowAndENOSPCWithPostgres(t *testing.T) {
	ctx := context.Background()
	testDB := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: testDB.Name, User: testDB.User, Password: testDB.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	token := "fedcba9876543210fedcba9876543210fedcba9876543210"
	handler := remotehint.New(remotehint.Config{
		Pool:           pool,
		Token:          token,
		Locations:      []string{"films"},
		ScanInterval:   5 * time.Minute,
		ScheduledScans: true,
		Log:            slog.Default(),
	})

	var blockAPI atomic.Bool
	blockAPI.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockAPI.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	client, err := watchclient.NewClient(watchclient.ClientConfig{
		BaseURL:           u,
		Token:             token,
		AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	failENOSPC := atomic.Bool{}
	failENOSPC.Store(true)

	runner := watchclient.NewRunner(watchclient.RunnerConfig{
		Client:            client,
		Mappings:          []watchclient.Mapping{{Location: "films", Path: "/media/films"}},
		MaxBacklog:        2,
		HeartbeatInterval: time.Hour,
		RetryInterval:     50 * time.Millisecond,
		RetryBase:         20 * time.Millisecond,
		RetryMax:          100 * time.Millisecond,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return stubWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				if failENOSPC.Swap(false) {
					return watch.ErrWatchLimit
				}
				hooks.OnStatus(watch.HealthHealthy, "", 9)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Wait until watcher recovered from ENOSPC and gave us emit; API is still blocked.
	var emit func(context.Context, []watch.Hint) error
	select {
	case emit = <-emitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not start after ENOSPC retry")
	}
	// Trigger backlog overflow while API is unavailable.
	_ = emit(runCtx, []watch.Hint{
		{Folder: "Cobalt Harbor (2024)"},
		{Folder: "Amber Ridge (2024)"},
		{Folder: "Silver Pine (2024)"},
	})

	// Bring API back online and verify queued hints + catch-up scan persisted.
	blockAPI.Store(false)
	servertest.WaitUntil(t, "hints and catch-up scan persisted after recovery", func() bool {
		return servertest.CountRows(t, testDB.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND external = true") == 2 &&
			servertest.CountRows(t, testDB.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'") == 1
	})

	// Verify degraded ENOSPC heartbeat persistence with a second runner.
	enospcRunner := watchclient.NewRunner(watchclient.RunnerConfig{
		Client:            client,
		Mappings:          []watchclient.Mapping{{Location: "films", Path: "/media/films"}},
		HeartbeatInterval: time.Hour,
		RetryInterval:     time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return stubWatcher{run: func(ctx context.Context, _ func(context.Context, []watch.Hint) error, _ watch.Hooks) error {
				return watch.ErrWatchLimit
			}}
		},
	})
	enospcCtx, cancelENOSPC := context.WithCancel(ctx)
	enospcDone := make(chan struct{})
	go func() {
		defer close(enospcDone)
		enospcRunner.Run(enospcCtx)
	}()
	t.Cleanup(func() {
		cancelENOSPC()
		<-enospcDone
	})

	servertest.WaitUntil(t, "degraded ENOSPC heartbeat recorded in Postgres", func() bool {
		rows, err := collection.ListWatchStatus(ctx, pool)
		if err != nil || len(rows) != 1 {
			return false
		}
		return rows[0].RemoteHealth == "degraded" &&
			rows[0].RemoteWatchCount == 0 &&
			strings.Contains(rows[0].RemoteReason, "ENOSPC") &&
			strings.Contains(rows[0].RemoteReason, "fs.inotify.max_user_watches")
	})
}

func TestRemoteWatcherSplitsLargeJSONBatchAgainstRealEndpoint(t *testing.T) {
	ctx := context.Background()
	testDB := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: testDB.Name, User: testDB.User, Password: testDB.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	token := "1234567890abcdef1234567890abcdef1234567890abcdef"
	handler := remotehint.New(remotehint.Config{
		Pool:           pool,
		Token:          token,
		Locations:      []string{"films"},
		ScanInterval:   5 * time.Minute,
		ScheduledScans: true,
		Log:            slog.Default(),
	})

	var status413 atomic.Int32
	var hintsRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		handler.ServeHTTP(rec, r)
		if r.URL.Path == remotehint.Prefix+"hints" {
			hintsRequests.Add(1)
			if rec.code == http.StatusRequestEntityTooLarge {
				status413.Add(1)
			}
		}
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	client, err := watchclient.NewClient(watchclient.ClientConfig{
		BaseURL:           u,
		Token:             token,
		AllowInsecureHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	emitCh := make(chan func(context.Context, []watch.Hint) error, 1)
	runner := watchclient.NewRunner(watchclient.RunnerConfig{
		Client:            client,
		Mappings:          []watchclient.Mapping{{Location: "films", Path: "/media/films"}},
		MaxBacklog:        200,
		HeartbeatInterval: time.Hour,
		ProbeFS:           func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(location, root string, autoMode bool, flushWindow time.Duration, log *slog.Logger) watch.Watcher {
			return stubWatcher{run: func(ctx context.Context, emit func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
				hooks.OnStatus(watch.HealthHealthy, "", 60)
				emitCh <- emit
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var emit func(context.Context, []watch.Hint) error
	select {
	case emit = <-emitCh:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not start")
	}

	// Build 60 valid folders ~1,500 bytes each (~90 KiB total JSON > 64 KiB cap).
	const totalFolders = 60
	hints := make([]watch.Hint, totalFolders)
	pad := strings.Repeat("a", 1480)
	for i := range hints {
		hints[i] = watch.Hint{Folder: fmt.Sprintf("f-%03d-%s", i, pad)}
	}
	_ = emit(runCtx, hints)

	servertest.WaitUntil(t, "all 60 long-path hints accepted without HTTP 413", func() bool {
		return servertest.CountRows(t, testDB.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND kind = 'folder' AND external = true") == totalFolders
	})
	if got := status413.Load(); got != 0 {
		t.Fatalf("saw %d HTTP 413 responses, want 0", got)
	}
	if got := hintsRequests.Load(); got < 2 {
		t.Fatalf("expected >= 2 split POST .../hints requests, got %d", got)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}
