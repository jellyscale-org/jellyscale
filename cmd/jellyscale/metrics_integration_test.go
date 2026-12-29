//go:build integration

package main_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// metricsLine matches the metrics listener's start line, with the address it
// bound. metricsListen = 127.0.0.1:0 takes a free port, and this is how a
// check learns it.
var metricsLine = regexp.MustCompile(`"msg":"serving metrics","addr":"([^"]+)"`)

// scrapeMetrics awaits the metrics line of a process started with
// metricsListen set and reads its /metrics.
func scrapeMetrics(t *testing.T, process *servertest.Process) string {
	t.Helper()
	addr := process.Await(t, "the metrics listening line", metricsLine)[1]
	answer := servertest.Get(t, "http://"+addr, "/metrics")
	if answer.Status != http.StatusOK {
		t.Fatalf("GET /metrics on the metrics address: status %d, want 200: %s", answer.Status, answer.Body)
	}
	return string(answer.Body)
}

func wantMetrics(t *testing.T, body string, names ...string) {
	t.Helper()
	for _, name := range names {
		if !strings.Contains(body, name) {
			t.Errorf("/metrics does not carry %s:\n%.2000s", name, body)
		}
	}
}

func wantNoMetrics(t *testing.T, body string, names ...string) {
	t.Helper()
	for _, name := range names {
		if strings.Contains(body, name) {
			t.Errorf("/metrics unexpectedly carries %s", name)
		}
	}
}

func diskLocations(t *testing.T) []string {
	t.Helper()
	return []string{
		"made.location = made",
		"location.made.kind = disk", "location.made.path = " + t.TempDir(),
		"location.films.kind = disk", "location.films.path = " + t.TempDir(),
	}
}

// With metricsListen set, each role serves /metrics on its own listener, with
// its own metrics beside the pool's and the Go runtime's; the client port
// never answers /metrics. Removing a role's serveMetrics call fails its
// subtest: the metrics line never comes.
func TestRolesServeMetricsWhenMetricsListenIsSet(t *testing.T) {
	database := servertest.NewDatabase(t)
	env := servertest.Env(database.Password)
	// The api role brings the database to the current migrations.
	servertest.StartServing(t, database)

	t.Run("api", func(t *testing.T) {
		lines := append(servertest.Settings(t, database, "127.0.0.1:0"), "metricsListen = 127.0.0.1:0")
		process := servertest.Start(t, env, "api", "--config", servertest.ConfigFile(t, lines))
		body := scrapeMetrics(t, process)
		wantMetrics(t, body,
			"jellyscale_db_pool_max_connections", "jellyscale_db_outage_active ",
			"jellyscale_playbacks_active{", "go_goroutines", "jellyscale_copy_fallbacks_total")
		wantNoMetrics(t, body,
			"jellyscale_segment_requests_refused_total",
			"jellyscale_transcode_jobs_hardware_total")
		client := "http://" + process.Await(t, "the listening line", servertest.ListenedLine)[1]
		if answer := servertest.Get(t, client, "/metrics"); answer.Status == http.StatusOK {
			t.Errorf("GET /metrics on the client address answered 200")
		}
	})

	t.Run("stream", func(t *testing.T) {
		lines := append(servertest.Settings(t, database, "127.0.0.1:0"), diskLocations(t)...)
		lines = append(lines, "metricsListen = 127.0.0.1:0")
		process := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:4096", "--"},
			"stream", "--config", servertest.ConfigFile(t, lines))
		body := scrapeMetrics(t, process)
		wantMetrics(t, body,
			"jellyscale_db_pool_max_connections", "jellyscale_db_outage_active ",
			"jellyscale_playbacks_active{", "go_goroutines",
			"jellyscale_transcode_jobs_started_total", "jellyscale_copy_fallbacks_total",
			`jellyscale_segment_requests_refused_total{reason="unavailable"}`,
			`jellyscale_segment_requests_refused_total{reason="playback_ended"}`,
			`jellyscale_segment_requests_refused_total{reason="stopped"}`)
		wantNoMetrics(t, body,
			"jellyscale_transcode_jobs_hardware_total",
			`reason="request_timed_out"`)
		client := "http://" + process.Await(t, "the listening line", servertest.ListenedLine)[1]
		if answer := servertest.Get(t, client, "/metrics"); answer.Status == http.StatusOK {
			t.Errorf("GET /metrics on the client address answered 200")
		}
	})

	t.Run("worker", func(t *testing.T) {
		lines := append(servertest.Settings(t, database, "127.0.0.1:0"), diskLocations(t)...)
		lines = append(lines, "metricsListen = 127.0.0.1:0")
		process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, lines))
		// The scan at start lists the films location through the store, so
		// its counters have series by the time it finishes.
		process.Await(t, "the scan at start", regexp.MustCompile(`(?m)^Scan \S+ finished: `))
		body := scrapeMetrics(t, process)
		wantMetrics(t, body,
			"jellyscale_db_pool_max_connections", "jellyscale_db_outage_active ",
			"jellyscale_playbacks_active{", "go_goroutines",
			"jellyscale_store_requests_total{", "jellyscale_transcode_cores ",
			"jellyscale_transcode_memory_budget_bytes ", "jellyscale_transcode_memory_busy_bytes ",
			"jellyscale_transcode_scratch_budget_bytes ", "jellyscale_transcode_scratch_busy_bytes ",
			"jellyscale_transcode_store_budget_bytes ",
			"jellyscale_transcode_queue_depth ",
			`jellyscale_transcode_jobs_hardware_total{decode="cpu",encode="copy",kind="audio"}`,
			`jellyscale_transcode_jobs_hardware_total{decode="vaapi",encode="cpu",kind="reencode"}`,
			`jellyscale_transcode_jobs_running_by_hardware{decode="cpu",encode="copy",kind="audio"}`)
		wantNoMetrics(t, body,
			"jellyscale_segment_requests_refused_total")
	})
}

// Without metricsListen nothing is served: each role starts, says it is
// ready, and never opens the metrics listener.
func TestRolesServeNoMetricsWhenMetricsListenIsUnset(t *testing.T) {
	database := servertest.NewDatabase(t)
	env := servertest.Env(database.Password)
	servertest.StartServing(t, database)

	refuses := func(t *testing.T, process *servertest.Process, ready string) {
		t.Helper()
		process.Await(t, "the ready line", servertest.Text(ready))
		if strings.Contains(process.Out().String(), `"serving metrics"`) {
			t.Errorf("with no metricsListen the role opened a metrics listener:\n%s", process.Out().String())
		}
	}

	t.Run("api", func(t *testing.T) {
		lines := servertest.Settings(t, database, "127.0.0.1:0")
		refuses(t, servertest.Start(t, env, "api", "--config", servertest.ConfigFile(t, lines)), servertest.ReadyLine)
	})

	t.Run("stream", func(t *testing.T) {
		lines := append(servertest.Settings(t, database, "127.0.0.1:0"), diskLocations(t)...)
		process := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:4096", "--"},
			"stream", "--config", servertest.ConfigFile(t, lines))
		refuses(t, process, "Ready: jellyscale stream.")
	})

	t.Run("worker", func(t *testing.T) {
		lines := append(servertest.Settings(t, database, "127.0.0.1:0"), diskLocations(t)...)
		process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, lines))
		refuses(t, process, "Ready: jellyscale worker.")
	})
}
