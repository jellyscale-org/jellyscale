package config

import (
	"strings"
	"testing"
	"time"
)

func TestScanIntervalDefaultsAndValidValues(t *testing.T) {
	cfg, err := readWith(t)
	if err != nil {
		t.Fatal(err)
	}
	interval, enabled := cfg.EffectiveScanInterval()
	if !enabled || interval != DefaultScanInterval || DefaultScanInterval != 15*time.Minute {
		t.Fatalf("unset: got (%v, %v), want (%v, true)", interval, enabled, 15*time.Minute)
	}

	for value, want := range map[string]time.Duration{
		"1s":   time.Second,
		"30s":  30 * time.Second,
		"5m":   5 * time.Minute,
		"1h":   time.Hour,
		"168h": 168 * time.Hour,
	} {
		cfg, err := readWith(t, "scan.interval = "+value)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", value, err)
		}
		got, enabled := cfg.EffectiveScanInterval()
		if !enabled || got != want {
			t.Errorf("%s: got (%v, %v), want (%v, true)", value, got, enabled, want)
		}
	}

	cfg, err = readWith(t, "scan.interval = off")
	if err != nil {
		t.Fatal(err)
	}
	if got, enabled := cfg.EffectiveScanInterval(); enabled || got != 0 {
		t.Errorf("off: got (%v, %v), want (0, false)", got, enabled)
	}
}

func TestBadScanIntervalIsRefused(t *testing.T) {
	for _, value := range []string{"0", "0s", "-5m", "500ms", "169h", "15", "always", "on"} {
		_, err := readWith(t, "scan.interval = "+value)
		if err == nil || !strings.Contains(err.Error(), "Not started: setting scan.interval at line 10") ||
			!strings.Contains(err.Error(), "off or a duration between 1s and 168h") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func TestScanIntervalCannotBeSetTwice(t *testing.T) {
	_, err := readWith(t, "scan.interval = 5m", "scan.interval = 10m")
	if err == nil || !strings.Contains(err.Error(), "setting scan.interval is set again at line 11") {
		t.Errorf("repeated scan.interval: %v", err)
	}
}
