package config

import (
	"strings"
	"testing"
)

func TestLocationBackgroundReadLimit(t *testing.T) {
	for _, value := range []string{"off", "1", "20", "100000"} {
		cfg, err := readWith(t, append(twoLocations, "location.films.backgroundReadLimit = "+value)...)
		if err != nil {
			t.Fatalf("backgroundReadLimit = %s: %v", value, err)
		}
		if got := cfg.Films()[0].BackgroundReadLimit; got != value {
			t.Errorf("backgroundReadLimit = %s: BackgroundReadLimit = %q", value, got)
		}
	}
	for _, bad := range []string{"0", "-5", "+5", "007", "2.5", "20MB", "OFF", "100001", "on"} {
		_, err := readWith(t, append(twoLocations, "location.films.backgroundReadLimit = "+bad)...)
		if err == nil || !strings.Contains(err.Error(), "setting location.films.backgroundReadLimit") {
			t.Errorf("backgroundReadLimit = %q: got %v, want rule refusal", bad, err)
		}
	}
	_, err := readWith(t, append(twoLocations, "location.made.backgroundReadLimit = off")...)
	if err == nil || !strings.Contains(err.Error(), "applies only to a location for films") {
		t.Errorf("made location: got %v, want made location refusal", err)
	}
}
