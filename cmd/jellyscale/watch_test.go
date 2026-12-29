package main

import "testing"

func TestWatchMapFlags(t *testing.T) {
	var maps mapFlags
	if err := maps.Set("films=/media/films"); err != nil {
		t.Fatalf("valid map failed: %v", err)
	}
	if err := maps.Set("shows=/media/shows"); err != nil {
		t.Fatalf("second valid map failed: %v", err)
	}
	if len(maps) != 2 || maps[0].Location != "films" || maps[0].Path != "/media/films" {
		t.Fatalf("unexpected parsed maps: %+v", maps)
	}
	for _, bad := range []string{
		"films",
		"= /media/films",
		"films=",
		"Films=/media/films",
		"films=relative/path",
		"films=/",
		"films=/media/films/",
		"films=/media/../other",
		"films=/duplicate",
	} {
		if err := maps.Set(bad); err == nil {
			t.Errorf("mapFlags.Set(%q) succeeded, want error", bad)
		}
	}
}
