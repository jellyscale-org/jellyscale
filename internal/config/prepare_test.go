package config

import (
	"strings"
	"testing"
)

var twoLocations = []string{"location.films.kind = disk", "location.films.path = /films",
	"location.made.kind = disk", "location.made.path = /made", "made.location = made"}

// A films location prepares nothing unless the operator sets it, and then 1080p, 4k-hdr, or both.
func TestAFilmsLocationPreparesOnlyWhenAsked(t *testing.T) {
	cfg, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	for _, location := range cfg.Locations {
		if location.Prepare != "" {
			t.Errorf("location %s prepares %q by default, want nothing", location.Name, location.Prepare)
		}
	}
	if prepared := cfg.Prepared(); len(prepared) != 0 {
		t.Errorf("locations %v prepare 1080p by default, want none", prepared)
	}
	if preparedHDR := cfg.PreparedHDR(); len(preparedHDR) != 0 {
		t.Errorf("locations %v prepare 4k-hdr by default, want none", preparedHDR)
	}
	for _, tc := range []struct {
		value   string
		wantSDR bool
		wantHDR bool
	}{
		{"1080p", true, false},
		{"4k-hdr", false, true},
		{"1080p,4k-hdr", true, true},
		{"4k-hdr,1080p", true, true},
	} {
		cfg, err = readWith(t, append(twoLocations, "location.films.prepare = "+tc.value, "made.budget = 20480")...)
		if err != nil {
			t.Fatalf("%s: %v", tc.value, err)
		}
		if films := cfg.Films(); len(films) != 1 || films[0].Prepare != tc.value {
			t.Errorf("%s: films locations %+v, want films preparing %q", tc.value, films, tc.value)
		}
		if got := len(cfg.Prepared()) == 1 && cfg.Prepared()[0] == "films"; got != tc.wantSDR {
			t.Errorf("%s: Prepared() = %v, want films=%v", tc.value, cfg.Prepared(), tc.wantSDR)
		}
		if got := len(cfg.PreparedHDR()) == 1 && cfg.PreparedHDR()[0] == "films"; got != tc.wantHDR {
			t.Errorf("%s: PreparedHDR() = %v, want films=%v", tc.value, cfg.PreparedHDR(), tc.wantHDR)
		}
		if want := int64(20480) << 20; cfg.MadeBudget != want {
			t.Errorf("%s: MadeBudget = %d, want %d", tc.value, cfg.MadeBudget, want)
		}
	}
}

// Preparing requires made.budget so production workers never prepare unboundedly with Budget == 0.
func TestPreparingRequiresMadeBudget(t *testing.T) {
	for _, value := range []string{"1080p", "4k-hdr", "1080p,4k-hdr"} {
		if _, err := readWith(t, append(twoLocations, "location.films.prepare = "+value)...); err == nil || !strings.Contains(err.Error(), "setting made.budget is missing") {
			t.Errorf("prepare = %s without made.budget: %v, want missing made.budget error", value, err)
		}
	}
	for _, bad := range []string{"0", "-100", "abc"} {
		if _, err := readWith(t, append(twoLocations, "location.films.prepare = 1080p", "made.budget = "+bad)...); err == nil || !strings.Contains(err.Error(), "setting made.budget") {
			t.Errorf("made.budget = %s: %v, want validation error", bad, err)
		}
		if _, err := readWith(t, append(twoLocations, "location.films.prepare = 4k-hdr", "made.budget = "+bad)...); err == nil || !strings.Contains(err.Error(), "setting made.budget") {
			t.Errorf("4k-hdr made.budget = %s: %v, want validation error", bad, err)
		}
	}
	// made.budget may also be set on its own without prepare.
	cfg, err := readWith(t, append(twoLocations, "made.budget = 4096")...)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(4096) << 20; cfg.MadeBudget != want {
		t.Errorf("standalone MadeBudget = %d, want %d", cfg.MadeBudget, want)
	}
}

// Any other value, and the made location, are refused with what they must be.
func TestABadPrepareSettingIsRefused(t *testing.T) {
	for _, bad := range []string{
		"720p", "4k", "4k-sdr", "2160p", "4K-HDR",
		"1080p,", ",4k-hdr", "1080p,1080p", "4k-hdr,4k-hdr", "1080p, 4k-hdr", "1080p,4k-hdr,720p",
	} {
		_, err := readWith(t, append(twoLocations, "location.films.prepare = "+bad, "made.budget = 20480")...)
		if err == nil || !strings.Contains(err.Error(), "setting location.films.prepare") ||
			!strings.Contains(err.Error(), "1080p") || !strings.Contains(err.Error(), "4k-hdr") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, value := range []string{"1080p", "4k-hdr"} {
		_, err := readWith(t, append(twoLocations, "location.made.prepare = "+value, "made.budget = 20480")...)
		if err == nil || !strings.Contains(err.Error(), "applies only to a location for films") {
			t.Errorf("made location (%s): %v", value, err)
		}
	}
}

// Preparing and made.budget change no fingerprint: workers that differ only in them still agree where films are kept.
func TestPreparingChangesNoFingerprint(t *testing.T) {
	plain, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"1080p", "4k-hdr", "1080p,4k-hdr"} {
		prepared, err := readWith(t, append(twoLocations, "location.films.prepare = "+value, "made.budget = 20480")...)
		if err != nil {
			t.Fatal(err)
		}
		if plain.FilmsFingerprint() != prepared.FilmsFingerprint() || plain.MadeFingerprint() != prepared.MadeFingerprint() {
			t.Errorf("prepare = %s changed a fingerprint", value)
		}
	}
}
