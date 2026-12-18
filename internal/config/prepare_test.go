package config

import (
	"strings"
	"testing"
)

var twoLocations = []string{"location.films.kind = disk", "location.films.path = /films",
	"location.made.kind = disk", "location.made.path = /made", "made.location = made"}

// A films location prepares nothing unless the operator sets it, and then 1080p.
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
		t.Errorf("locations %v prepare by default, want none", prepared)
	}
	cfg, err = readWith(t, append(twoLocations, "location.films.prepare = 1080p", "made.budget = 20480")...)
	if err != nil {
		t.Fatal(err)
	}
	if films := cfg.Films(); len(films) != 1 || films[0].Prepare != "1080p" {
		t.Errorf("films locations %+v, want films preparing 1080p", films)
	}
	if prepared := cfg.Prepared(); len(prepared) != 1 || prepared[0] != "films" {
		t.Errorf("prepared locations %v, want films", prepared)
	}
	if want := int64(20480) << 20; cfg.MadeBudget != want {
		t.Errorf("MadeBudget = %d, want %d", cfg.MadeBudget, want)
	}
}

// Preparing requires made.budget so production workers never prepare unboundedly with Budget == 0.
func TestPreparingRequiresMadeBudget(t *testing.T) {
	if _, err := readWith(t, append(twoLocations, "location.films.prepare = 1080p")...); err == nil || !strings.Contains(err.Error(), "setting made.budget is missing") {
		t.Errorf("prepare without made.budget: %v, want missing made.budget error", err)
	}
	for _, bad := range []string{"0", "-100", "abc"} {
		if _, err := readWith(t, append(twoLocations, "location.films.prepare = 1080p", "made.budget = "+bad)...); err == nil || !strings.Contains(err.Error(), "setting made.budget") {
			t.Errorf("made.budget = %s: %v, want validation error", bad, err)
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
	_, err := readWith(t, append(twoLocations, "location.films.prepare = 720p", "made.budget = 20480")...)
	if err == nil || !strings.Contains(err.Error(), "setting location.films.prepare") || !strings.Contains(err.Error(), "1080p") {
		t.Errorf("720p: %v", err)
	}
	_, err = readWith(t, append(twoLocations, "location.made.prepare = 1080p", "made.budget = 20480")...)
	if err == nil || !strings.Contains(err.Error(), "applies only to a location for films") {
		t.Errorf("made location: %v", err)
	}
}

// Preparing and made.budget change no fingerprint: workers that differ only in them still agree where films are kept.
func TestPreparingChangesNoFingerprint(t *testing.T) {
	plain, err := readWith(t, twoLocations...)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := readWith(t, append(twoLocations, "location.films.prepare = 1080p", "made.budget = 20480")...)
	if err != nil {
		t.Fatal(err)
	}
	if plain.FilmsFingerprint() != prepared.FilmsFingerprint() || plain.MadeFingerprint() != prepared.MadeFingerprint() {
		t.Error("a location's prepare or made.budget setting changed a fingerprint")
	}
}
