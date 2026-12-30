package config

import (
	"strings"
	"testing"
)

func TestLocationPrepareSubtitlesDefaultsAndValidModes(t *testing.T) {
	cfg, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Films()[0].EffectivePrepareSubtitles(); got != "auto" {
		t.Fatalf("default EffectivePrepareSubtitles() = %q, want auto", got)
	}
	for _, mode := range []string{"auto", "on", "off"} {
		cfg, err = readWith(t, append(twoLocations, "location.films.prepareSubtitles = "+mode)...)
		if err != nil {
			t.Fatalf("prepareSubtitles = %s: %v", mode, err)
		}
		if got := cfg.Films()[0].PrepareSubtitles; got != mode {
			t.Errorf("prepareSubtitles = %s: PrepareSubtitles = %q, want %q", mode, got, mode)
		}
		if got := cfg.Films()[0].EffectivePrepareSubtitles(); got != mode {
			t.Errorf("prepareSubtitles = %s: EffectivePrepareSubtitles() = %q, want %q", mode, got, mode)
		}
	}
}

func TestLocationPrepareSubtitlesAllowedOnS3AndDoesNotRequireBudget(t *testing.T) {
	s3Films := []string{
		"location.films.kind = s3",
		"location.films.endpoint = https://objects.example.com:3900",
		"location.films.bucket = films-bucket",
		"location.films.region = garage",
		"location.made.kind = disk",
		"location.made.path = /made",
		"made.location = made",
	}
	for _, mode := range []string{"auto", "on", "off"} {
		cfg, err := readWith(t, append(s3Films, "location.films.prepareSubtitles = "+mode)...)
		if err != nil {
			t.Fatalf("s3 prepareSubtitles = %s: unexpected error: %v", mode, err)
		}
		if got := cfg.Films()[0].EffectivePrepareSubtitles(); got != mode {
			t.Errorf("s3 prepareSubtitles = %s: EffectivePrepareSubtitles() = %q", mode, got)
		}
	}
}

func TestLocationPrepareSubtitlesRefusesBadValuesAndMadeLocation(t *testing.T) {
	for _, bad := range []string{"yes", "true", "enabled", "AUTO", "ON", "OFF", "embedded"} {
		_, err := readWith(t, append(twoLocations, "location.films.prepareSubtitles = "+bad)...)
		if err == nil || !strings.Contains(err.Error(), "setting location.films.prepareSubtitles") || !strings.Contains(err.Error(), "auto, on or off") {
			t.Errorf("prepareSubtitles = %q: got %v, want rule refusal", bad, err)
		}
	}
	_, err := readWith(t, append(twoLocations, "location.made.prepareSubtitles = off")...)
	if err == nil || !strings.Contains(err.Error(), "applies only to a location for films") {
		t.Errorf("made location prepareSubtitles = off: got %v, want made location refusal", err)
	}
}

func TestLocationPrepareSubtitlesChangesNoFingerprint(t *testing.T) {
	plain, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "on", "off"} {
		withMode, err := readWith(t, append(twoLocations, "location.films.prepareSubtitles = "+mode)...)
		if err != nil {
			t.Fatal(err)
		}
		if plain.FilmsFingerprint() != withMode.FilmsFingerprint() || plain.MadeFingerprint() != withMode.MadeFingerprint() {
			t.Errorf("prepareSubtitles = %s changed a fingerprint", mode)
		}
	}
}
