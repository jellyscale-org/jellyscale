package config

import (
	"strings"
	"testing"
)

// The account limit is a whole number of live playbacks, and 0, which means no
// limit, where the file does not set it.
func TestTheAccountLimitIsReadAsAWholeNumberOfPlaybacks(t *testing.T) {
	for value, want := range map[string]int{"1": 1, "3": 3, "250": 250, "2147483647": 2147483647} {
		cfg, err := readWith(t, "playback.accountLimit = "+value)
		if err != nil || cfg.PlaybackAccountLimit != want {
			t.Errorf("%s: limit %d (%v), want %d", value, cfg.PlaybackAccountLimit, err, want)
		}
	}
	if cfg, err := readWith(t); err != nil || cfg.PlaybackAccountLimit != 0 {
		t.Errorf("unset: limit %d (%v), want 0, no limit", cfg.PlaybackAccountLimit, err)
	}
}

// A value that is no whole number above 0 stops the role at start, naming the
// setting, its line and what it must be.
func TestABadAccountLimitIsRefused(t *testing.T) {
	for _, value := range []string{"0", "-1", "-3", "1.5", "2.0", "three", "3 streams", "1e3", "2147483648", "99999999999999999999"} {
		_, err := readWith(t, "playback.accountLimit = "+value)
		if err == nil || !strings.Contains(err.Error(), "Not started: setting playback.accountLimit at line 10") ||
			!strings.Contains(err.Error(), "a whole number of playbacks above 0") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

// The limit may be set once only, as every setting.
func TestTheAccountLimitCannotBeSetTwice(t *testing.T) {
	_, err := readWith(t, "playback.accountLimit = 2", "playback.accountLimit = 3")
	if err == nil || !strings.Contains(err.Error(), "setting playback.accountLimit is set again at line 11") {
		t.Errorf("a repeated limit: %v", err)
	}
}
