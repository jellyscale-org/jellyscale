//go:build integration

package main_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv/servertest"
)

const shutdownRequestWait = 45 * time.Second

func randomToken(t *testing.T) (token string, hash []byte) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	return token, sum[:]
}

func lockTable(t *testing.T, dbName, table string) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	conn := servertest.Connect(t, dbName)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	return tx
}

func waitForLockedQuery(t *testing.T, dbName, fragment string) {
	t.Helper()
	ctx := context.Background()
	servertest.WaitUntil(t, "query blocked on "+fragment, func() bool {
		conn := servertest.Connect(t, dbName)
		defer conn.Close(ctx)
		var count int
		err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, "%"+fragment+"%").Scan(&count)
		return err == nil && count > 0
	})
}

func doGet(url string, headers map[string]string) (*http.Response, string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: shutdownRequestWait}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	return resp, string(buf[:n]), nil
}

func seedSignedInDevice(t *testing.T, db servertest.Database) (deviceID, profileID, token string) {
	t.Helper()
	ctx := context.Background()
	conn := servertest.Connect(t, db.Name)
	defer conn.Close(ctx)

	accountID := uuid.NewString()
	profileID = uuid.NewString()
	deviceID = uuid.NewString()
	var hash []byte
	token, hash = randomToken(t)

	if _, err := conn.Exec(ctx, `INSERT INTO accounts (id, issuer, subject, name, email, state)
		VALUES ($1::uuid, 'http://127.0.0.1:9', $2, 'Test Viewer', 'viewer@example.test', 'active')`,
		accountID, "subject-"+accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, 'Main')`,
		profileID, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'desktop', 'http://127.0.0.1:9', 'jellyscale', $4, 'Test Desktop')`,
		deviceID, accountID, profileID, hash); err != nil {
		t.Fatal(err)
	}
	return deviceID, profileID, token
}

func assertMetricsStopped(t *testing.T, addr string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err == nil {
		resp.Body.Close()
		t.Errorf("metrics listener at %s still answered %d after process exited", addr, resp.StatusCode)
	}
}

// Sending SIGTERM to api flips /readyz to 503 immediately while keeping the
// listener open to finish draining an in-flight request, shuts down the metrics
// listener, and exits 0.
func TestAPIGracefulShutdownDrainsRequestAndStopsMetrics(t *testing.T) {
	db := servertest.NewDatabase(t)
	lines := append(servertest.Settings(t, db, "127.0.0.1:0"), "metricsListen = 127.0.0.1:0")
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
	base := "http://" + process.Await(t, "the listening line", servertest.ListenedLine)[1]
	metricsAddr := process.Await(t, "the metrics listening line", metricsLine)[1]
	process.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))

	if res := servertest.Get(t, base, "/readyz"); res.Status != http.StatusOK {
		t.Fatalf("GET /readyz while ready: status %d, want 200: %s", res.Status, res.Body)
	}
	if res := servertest.Get(t, "http://"+metricsAddr, "/metrics"); res.Status != http.StatusOK {
		t.Fatalf("GET /metrics while ready: status %d, want 200", res.Status)
	}

	_, _, token := seedSignedInDevice(t, db)
	tx := lockTable(t, db.Name, "devices")

	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resp, body, err := doGet(base+"/api/v1/me", map[string]string{"Authorization": "Bearer " + token})
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{status: resp.StatusCode, body: body}
	}()

	waitForLockedQuery(t, db.Name, "devices")
	process.Terminate()
	process.Await(t, "the draining log line", servertest.Text("stopping: draining traffic"))

	if res := servertest.Get(t, base, "/readyz"); res.Status != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz after SIGTERM: status %d, want 503: %s", res.Status, res.Body)
	}

	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatalf("in-flight GET /api/v1/me failed during shutdown: %v", got.err)
	}
	if got.status != http.StatusOK {
		t.Fatalf("in-flight GET /api/v1/me: status %d, want 200: %s", got.status, got.body)
	}

	if code := process.ExitCode(t); code != 0 {
		t.Fatalf("api exited %d on SIGTERM, want 0:\n%s", code, process.Out().String())
	}
	assertMetricsStopped(t, metricsAddr)
}

// Sending SIGTERM to stream flips /readyz to 503 immediately, drains an
// in-flight playback request cleanly, removes its transcode_nodes row before
// exiting, shuts down the metrics listener, and exits 0.
func TestStreamGracefulShutdownDrainsRequestDeregistersAndStopsMetrics(t *testing.T) {
	db := servertest.NewDatabase(t)
	// The api role brings the database to the current schema revision.
	api, _ := servertest.StartServing(t, db)
	api.Kill()

	lines := append(servertest.Settings(t, db, "127.0.0.1:0"), diskLocations(t)...)
	lines = append(lines, "metricsListen = 127.0.0.1:0")
	process := servertest.StartUnder(t, servertest.Env(db.Password), []string{"prlimit", "--nofile=1024:4096", "--"},
		"stream", "--config", servertest.ConfigFile(t, lines))
	base := "http://" + process.Await(t, "the listening line", servertest.ListenedLine)[1]
	metricsAddr := process.Await(t, "the metrics listening line", metricsLine)[1]
	process.Await(t, "the stream ready line", servertest.Text("Ready: jellyscale stream."))

	if res := servertest.Get(t, base, "/readyz"); res.Status != http.StatusOK {
		t.Fatalf("GET /readyz while ready: status %d, want 200: %s", res.Status, res.Body)
	}
	if res := servertest.Get(t, "http://"+metricsAddr, "/metrics"); res.Status != http.StatusOK {
		t.Fatalf("GET /metrics while ready: status %d, want 200", res.Status)
	}

	streamNodeCount := func() int {
		ctx := context.Background()
		conn := servertest.Connect(t, db.Name)
		defer conn.Close(ctx)
		var count int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM transcode_nodes WHERE roles = 'stream'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	servertest.WaitUntil(t, "stream registered in transcode_nodes", func() bool {
		return streamNodeCount() == 1
	})

	deviceID, profileID, _ := seedSignedInDevice(t, db)
	linkSecret, linkHash := randomToken(t)
	ctx := context.Background()
	conn := servertest.Connect(t, db.Name)
	defer conn.Close(ctx)
	plan := `{"delivery":"hls","streams":{"p":{"variant":"BANDWIDTH=1000000","streamStartMs":0}}}`
	if _, err := conn.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES (gen_random_uuid(), $1, $2::uuid, $3::uuid, gen_random_uuid(), gen_random_uuid(), $4::jsonb, 0, 0, now())`,
		linkHash, deviceID, profileID, plan); err != nil {
		t.Fatal(err)
	}

	tx := lockTable(t, db.Name, "playbacks")
	target := fmt.Sprintf("%s/api/stream/v1/playbacks/%s/main.m3u8", base, linkSecret)

	type result struct {
		status int
		body   string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		resp, body, err := doGet(target, nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{status: resp.StatusCode, body: body}
	}()

	waitForLockedQuery(t, db.Name, "playbacks")
	process.Terminate()
	process.Await(t, "the draining log line", servertest.Text("stopping: draining traffic"))

	if res := servertest.Get(t, base, "/readyz"); res.Status != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz after SIGTERM: status %d, want 503: %s", res.Status, res.Body)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil {
		t.Fatalf("in-flight stream playlist request failed during shutdown: %v", got.err)
	}
	if got.status != http.StatusOK || !strings.Contains(got.body, "#EXTM3U") {
		t.Fatalf("in-flight stream playlist request: status %d, want 200 #EXTM3U: %s", got.status, got.body)
	}

	if code := process.ExitCode(t); code != 0 {
		t.Fatalf("stream exited %d on SIGTERM, want 0:\n%s", code, process.Out().String())
	}
	if count := streamNodeCount(); count != 0 {
		t.Fatalf("stream transcode_nodes rows after exit = %d, want 0", count)
	}
	assertMetricsStopped(t, metricsAddr)
}

// Sending SIGTERM while api is blocked inside fillSortFacts before Ready exits
// 0 cleanly without logging a refusal line.
func TestAPIEarlySIGTERMWhileFillingSortFactsExitsZero(t *testing.T) {
	db := servertest.NewDatabase(t)
	api, _ := servertest.StartServing(t, db)
	api.Kill()

	tx := lockTable(t, db.Name, "items")
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
	process.Await(t, "the listening line", servertest.ListenedLine)
	waitForLockedQuery(t, db.Name, "items")

	process.Terminate()
	if code := process.ExitCode(t); code != 0 {
		t.Fatalf("api exited %d on early SIGTERM, want 0:\n%s", code, process.Out().String())
	}
	if out := process.Out().String(); strings.Contains(out, servertest.RefusedLine) || strings.Contains(out, servertest.ReadyLine) {
		t.Fatalf("unexpected output on early SIGTERM:\n%s", out)
	}
	_ = tx.Rollback(context.Background())
}

// Sending SIGTERM when Postgres TCP is blackholed still exits 0 inside the
// bounded cleanup window instead of hanging in pool.Close.
func TestAPIGracefulShutdownWithBlackholedPostgresIsBounded(t *testing.T) {
	db := servertest.NewDatabase(t)
	pgHost, pgPort := servertest.PostgresAddress(t)
	pgAddr := net.JoinHostPort(pgHost, strconv.Itoa(int(pgPort)))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	stopProxy := make(chan struct{})
	t.Cleanup(func() { close(stopProxy) })

	var mu sync.Mutex
	blackhole := false
	var held []net.Conn
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})
	isBlackholed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return blackhole
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			if isBlackholed() {
				mu.Lock()
				held = append(held, client)
				mu.Unlock()
				continue
			}
			backend, err := net.Dial("tcp", pgAddr)
			if err != nil {
				_ = client.Close()
				continue
			}
			mu.Lock()
			held = append(held, client, backend)
			mu.Unlock()
			copyUnlessBlackholed := func(dst, src net.Conn) {
				buf := make([]byte, 32*1024)
				for {
					n, err := src.Read(buf)
					if err != nil {
						if err != io.EOF {
							return
						}
						return
					}
					if isBlackholed() {
						// Drop reads/writes silently without closing TCP so the
						// peer sees a blackholed socket rather than RST/FIN.
						<-stopProxy
						return
					}
					if _, err := dst.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go copyUnlessBlackholed(backend, client)
			go copyUnlessBlackholed(client, backend)
		}
	}()

	proxyAddr := listener.Addr().(*net.TCPAddr)
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	lines = servertest.WithSetting(t, lines, "database.host", proxyAddr.IP.String())
	lines = servertest.WithSetting(t, lines, "database.port", fmt.Sprintf("%d", proxyAddr.Port))
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
	process.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))

	mu.Lock()
	blackhole = true
	mu.Unlock()

	process.Terminate()
	done := make(chan int, 1)
	go func() { done <- process.ExitCode(t) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("api exited %d on SIGTERM with blackholed Postgres, want 0:\n%s", code, process.Out().String())
		}
	case <-time.After(40 * time.Second):
		t.Fatalf("api did not exit within 40s on SIGTERM with blackholed Postgres:\n%s", process.Out().String())
	}
}
