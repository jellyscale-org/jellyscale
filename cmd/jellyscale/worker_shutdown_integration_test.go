//go:build integration

package main_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

func workerSettings(t *testing.T, db servertest.Database) []string {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	films := t.TempDir()
	made := t.TempDir()
	return []string{
		"listen = 127.0.0.1:0",
		"publicAddress = http://127.0.0.1:8420",
		"database.host = " + host,
		"database.port = " + strconv.Itoa(int(port)),
		"database.name = " + db.Name,
		"database.user = " + db.User,
		"database.tls = disable",
		"identity.issuer = http://127.0.0.1:9",
		"identity.clientId = jellyscale",
		"identity.operatorGroup = operators",
		"location.films.kind = disk",
		"location.films.path = " + films,
		"location.made.kind = disk",
		"location.made.path = " + made,
		"made.location = made",
		"metricsListen = 127.0.0.1:0",
	}
}

// Sending SIGTERM to worker while blocked inside fillTrackLanguages before
// Ready exits 0 cleanly without logging a refusal line.
func TestWorkerEarlySIGTERMWhileFillingTrackLanguagesExitsZero(t *testing.T) {
	db := servertest.NewDatabase(t)
	api, _ := servertest.StartServing(t, db)
	api.Kill()

	tx := lockTable(t, db.Name, "readings")
	process := servertest.Start(t, servertest.Env(db.Password), "worker", "--config", servertest.ConfigFile(t, workerSettings(t, db)))
	waitForLockedQuery(t, db.Name, "readings")

	process.Terminate()
	if code := process.ExitCode(t); code != 0 {
		t.Fatalf("worker exited %d on early SIGTERM, want 0:\n%s", code, process.Out().String())
	}
	if out := process.Out().String(); strings.Contains(out, servertest.RefusedLine) || strings.Contains(out, "Ready: jellyscale worker.") {
		t.Fatalf("unexpected output on early SIGTERM:\n%s", out)
	}
	_ = tx.Rollback(context.Background())
}

// Sending SIGTERM to an idle worker exits 0 cleanly, stops its metrics
// listener, and removes its transcode_nodes row promptly.
func TestWorkerGracefulShutdownRemovesRowAndStopsMetrics(t *testing.T) {
	db := servertest.NewDatabase(t)
	api, _ := servertest.StartServing(t, db)
	api.Kill()

	tmpDir := t.TempDir()
	readyFile := filepath.Join(tmpDir, "jellyscale-worker-ready")
	env := append(servertest.Env(db.Password), "TMPDIR="+tmpDir)
	process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, workerSettings(t, db)))
	metricsAddr := process.Await(t, "the metrics listening line", metricsLine)[1]
	process.Await(t, "the ready line", servertest.Text("Ready: jellyscale worker."))

	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("readiness marker %s missing once worker reported ready: %v", readyFile, err)
	}
	if res := servertest.Get(t, "http://"+metricsAddr, "/metrics"); res.Status != http.StatusOK || !strings.Contains(string(res.Body), "jellyscale_worker_draining 0") {
		t.Fatalf("GET /metrics while ready: status=%d body missing jellyscale_worker_draining 0", res.Status)
	}

	process.Terminate()
	if code := process.ExitCode(t); code != 0 {
		t.Fatalf("worker exited %d on SIGTERM, want 0:\n%s", code, process.Out().String())
	}
	if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
		t.Fatalf("readiness marker %s still exists after worker exited: %v", readyFile, err)
	}
	assertMetricsStopped(t, metricsAddr)

	conn := servertest.Connect(t, db.Name)
	defer conn.Close(context.Background())
	var count int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM transcode_nodes WHERE roles = 'worker'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("transcode_nodes still has %d worker rows after clean exit, want 0", count)
	}
}

// Sending SIGTERM to worker when Postgres TCP is blackholed still exits 0
// inside the bounded cleanup window instead of hanging in pool.Close.
func TestWorkerGracefulShutdownWithBlackholedPostgresIsBounded(t *testing.T) {
	db := servertest.NewDatabase(t)
	api, _ := servertest.StartServing(t, db)
	api.Kill()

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
			pipe := func(dst, src net.Conn) {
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
						<-stopProxy
						return
					}
					if _, err := dst.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pipe(backend, client)
			go pipe(client, backend)
		}
	}()

	proxyAddr := listener.Addr().(*net.TCPAddr)
	lines := workerSettings(t, db)
	lines = servertest.WithSetting(t, lines, "database.host", proxyAddr.IP.String())
	lines = servertest.WithSetting(t, lines, "database.port", fmt.Sprintf("%d", proxyAddr.Port))
	env := append(servertest.Env(db.Password), "HOME="+t.TempDir())
	process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, lines))
	process.Await(t, "the ready line", servertest.Text("Ready: jellyscale worker."))

	mu.Lock()
	blackhole = true
	mu.Unlock()

	process.Terminate()
	done := make(chan int, 1)
	go func() { done <- process.ExitCode(t) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("worker exited %d on SIGTERM with blackholed Postgres, want 0:\n%s", code, process.Out().String())
		}
	case <-time.After(50 * time.Second):
		t.Fatalf("worker did not exit within 50s on SIGTERM with blackholed Postgres:\n%s", process.Out().String())
	}
}
