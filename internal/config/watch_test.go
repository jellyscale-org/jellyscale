package config

import (
	"strings"
	"testing"
)

func TestLocationWatchDefaultsToAutoAndAcceptsValidModes(t *testing.T) {
	cfg, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Films()[0].EffectiveWatch(); got != "auto" {
		t.Fatalf("default EffectiveWatch() = %q, want auto", got)
	}
	for _, mode := range []string{"auto", "on", "off"} {
		cfg, err = readWith(t, append(twoLocations, "location.films.watch = "+mode)...)
		if err != nil {
			t.Fatalf("watch = %s: %v", mode, err)
		}
		if got := cfg.Films()[0].Watch; got != mode {
			t.Errorf("watch = %s: Watch = %q, want %q", mode, got, mode)
		}
		if got := cfg.Films()[0].EffectiveWatch(); got != mode {
			t.Errorf("watch = %s: EffectiveWatch() = %q, want %q", mode, got, mode)
		}
	}
}

func TestLocationWatchRefusesOnForS3AndBadValuesAndMade(t *testing.T) {
	s3Films := []string{
		"location.films.kind = s3",
		"location.films.endpoint = https://objects.example.com:3900",
		"location.films.bucket = films-bucket",
		"location.films.region = garage",
		"location.made.kind = disk",
		"location.made.path = /made",
		"made.location = made",
	}
	if _, err := readWith(t, append(s3Films, "location.films.watch = on")...); err == nil || !strings.Contains(err.Error(), "cannot be on for an s3 location") {
		t.Fatalf("s3 watch = on: got %v, want s3 refusal", err)
	}
	for _, allowed := range []string{"auto", "off"} {
		cfg, err := readWith(t, append(s3Films, "location.films.watch = "+allowed)...)
		if err != nil {
			t.Fatalf("s3 watch = %s: unexpected error: %v", allowed, err)
		}
		if got := cfg.Films()[0].EffectiveWatch(); got != allowed {
			t.Errorf("s3 watch = %s: EffectiveWatch() = %q", allowed, got)
		}
	}
	for _, bad := range []string{"yes", "true", "enabled", "AUTO", "ON", "OFF", "inotify"} {
		_, err := readWith(t, append(twoLocations, "location.films.watch = "+bad)...)
		if err == nil || !strings.Contains(err.Error(), "setting location.films.watch") || !strings.Contains(err.Error(), "auto, on or off") {
			t.Errorf("watch = %q: got %v, want rule refusal", bad, err)
		}
	}
	_, err := readWith(t, append(twoLocations, "location.made.watch = off")...)
	if err == nil || !strings.Contains(err.Error(), "applies only to a location for films") {
		t.Errorf("made location watch = off: got %v, want made location refusal", err)
	}
}

func TestLocationWatchChangesNoFingerprint(t *testing.T) {
	plain, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "on", "off"} {
		withWatch, err := readWith(t, append(twoLocations, "location.films.watch = "+mode)...)
		if err != nil {
			t.Fatal(err)
		}
		if plain.FilmsFingerprint() != withWatch.FilmsFingerprint() || plain.MadeFingerprint() != withWatch.MadeFingerprint() {
			t.Errorf("watch = %s changed a fingerprint", mode)
		}
	}
}
