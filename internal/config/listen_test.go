package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// metricsListen is off where the file does not set it, and read where it does.
func TestMetricsListenIsOffUnlessSet(t *testing.T) {
	if cfg, err := readWith(t); err != nil || cfg.MetricsListen != "" {
		t.Errorf("unset: metricsListen %q (%v), want off", cfg.MetricsListen, err)
	}
	if cfg, err := readWith(t, "metricsListen = 127.0.0.1:9091"); err != nil || cfg.MetricsListen != "127.0.0.1:9091" {
		t.Errorf("set: metricsListen %q (%v), want 127.0.0.1:9091", cfg.MetricsListen, err)
	}
}

// A metricsListen that is no host and port is refused with what it must be.
func TestABadMetricsListenIsRefused(t *testing.T) {
	for _, value := range []string{"9091", "127.0.0.1", "127.0.0.1:99999", "127.0.0.1:http"} {
		_, err := readWith(t, "metricsListen = "+value)
		if err == nil || !strings.Contains(err.Error(), "setting metricsListen at line 10") || !strings.Contains(err.Error(), "a host and port") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func readListenAndMetrics(t *testing.T, listen, metrics string) (Config, error) {
	t.Helper()
	lines := []string{
		"listen = " + listen, "database.host = 127.0.0.1", "database.port = 5432", "database.name = jellyscale",
		"database.user = jellyscale", "identity.clientId = jellyscale", "identity.operatorGroup = operators",
		"identity.issuer = https://id.example.test", "publicAddress = https://films.example.test",
		"metricsListen = " + metrics,
	}
	path := filepath.Join(t.TempDir(), "jellyscale.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return Read(path)
}

// /metrics never shares the client address, in whatever form it is written:
// every role reads the one file, so the refusal is here for all of them.
func TestMetricsListenEqualToListenIsRefused(t *testing.T) {
	for _, row := range []struct{ listen, metrics string }{
		{"127.0.0.1:8420", "127.0.0.1:8420"},
		{"127.0.0.1:8420", "0.0.0.0:8420"},
		{"127.0.0.1:8420", ":8420"},
		{"0.0.0.0:8420", "127.0.0.1:8420"},
		// Aliases of one address: localhost resolves to 127.0.0.1 and ::1,
		// 127.1 is 127.0.0.1 written short, and a wildcard covers a name
		// exactly as it covers an address.
		{"localhost:8420", "127.0.0.1:8420"},
		{"127.0.0.1:8420", "localhost:8420"},
		{"localhost:8420", "[::1]:8420"},
		{"[::1]:8420", "localhost:8420"},
		{"LOCALHOST:8420", "127.0.0.1:8420"},
		{"127.1:8420", "127.0.0.1:8420"},
		{"localhost:8420", "0.0.0.0:8420"},
		{"0.0.0.0:8420", "localhost:8420"},
		{"[::]:8420", "localhost:8420"},
		{"localhost:8420", "[::]:8420"},
	} {
		_, err := readListenAndMetrics(t, row.listen, row.metrics)
		if err == nil || !strings.Contains(err.Error(), "setting metricsListen at line 10") || !strings.Contains(err.Error(), "must differ from listen") {
			t.Errorf("listen %s, metricsListen %s: %v, want refused as the same address", row.listen, row.metrics, err)
		}
	}
	// Another port, another host, or port 0 on both (each takes a free port):
	// different sockets, so accepted.
	for _, row := range []struct{ listen, metrics string }{
		{"127.0.0.1:8420", "127.0.0.1:9091"},
		{"127.0.0.1:8420", "127.0.0.2:8420"},
		{"127.0.0.1:0", "127.0.0.1:0"},
		{"localhost:8420", "127.0.0.1:9091"},
		{"127.0.0.1:8420", "localhost:9091"},
	} {
		if cfg, err := readListenAndMetrics(t, row.listen, row.metrics); err != nil || cfg.MetricsListen != row.metrics {
			t.Errorf("listen %s, metricsListen %s: %v, want accepted", row.listen, row.metrics, err)
		}
	}
}
