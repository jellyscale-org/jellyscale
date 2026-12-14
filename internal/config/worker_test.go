package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readWith(t *testing.T, extra ...string) (Config, error) {
	t.Helper()
	lines := append([]string{
		"listen = 127.0.0.1:0", "database.host = 127.0.0.1", "database.port = 5432", "database.name = jellyscale",
		"database.user = jellyscale", "identity.clientId = jellyscale", "identity.operatorGroup = operators",
		"identity.issuer = https://id.example.test", "publicAddress = https://films.example.test",
	}, extra...)
	path := filepath.Join(t.TempDir(), "jellyscale.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return Read(path)
}

// A worker's memory and scratch are set in whole MiB, and are 0 where not set.
func TestAWorkersMemoryAndScratchAreReadInMiB(t *testing.T) {
	cfg, err := readWith(t, "worker.memory = 4096", "worker.scratch = 2048")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerMemory != 4096<<20 || cfg.WorkerScratch != 2048<<20 {
		t.Errorf("memory %d and scratch %d, want 4096 and 2048 MiB in bytes", cfg.WorkerMemory, cfg.WorkerScratch)
	}
	if cfg, err := readWith(t); err != nil || cfg.WorkerMemory != 0 || cfg.WorkerScratch != 0 {
		t.Errorf("unset: memory %d and scratch %d (%v), want 0", cfg.WorkerMemory, cfg.WorkerScratch, err)
	}
}

// A value that is no whole number of MiB above 0 is refused with what it must be.
func TestABadWorkerMemoryIsRefused(t *testing.T) {
	for _, value := range []string{"0", "-1", "4Gi", "1.5"} {
		_, err := readWith(t, "worker.memory = "+value)
		if err == nil || !strings.Contains(err.Error(), "setting worker.memory at line 10") || !strings.Contains(err.Error(), "a whole number of MiB above 0") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

// A worker's cores are reference cores, fractions too, and 0 where not set.
func TestAWorkersCoresAreReadInReferenceCores(t *testing.T) {
	cfg, err := readWith(t, "worker.cores = 2.5")
	if err != nil || cfg.WorkerCores != 2.5 {
		t.Errorf("cores %v (%v), want 2.5", cfg.WorkerCores, err)
	}
	if cfg, err := readWith(t); err != nil || cfg.WorkerCores != 0 {
		t.Errorf("unset: cores %v (%v), want 0", cfg.WorkerCores, err)
	}
}

// A value that is no finite number above 0 is refused with what it must be.
func TestBadWorkerCoresAreRefused(t *testing.T) {
	for _, value := range []string{"0", "-1", "NaN", "Inf", "+Inf", "4 cores", "1e300"} {
		_, err := readWith(t, "worker.cores = "+value)
		if err == nil || !strings.Contains(err.Error(), "setting worker.cores at line 10") || !strings.Contains(err.Error(), "reference cores above 0") {
			t.Errorf("%q: %v", value, err)
		}
	}
}
