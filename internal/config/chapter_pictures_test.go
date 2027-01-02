package config

import (
	"strings"
	"testing"
)

// Pictures are made for films on disk or a share unless the operator says off,
// and for object storage only when the operator says on.
func TestLocationChapterPictures(t *testing.T) {
	s3Films := []string{
		"location.films.kind = s3",
		"location.films.endpoint = https://objects.example.com:3900",
		"location.films.bucket = films-bucket",
		"location.films.region = garage",
		"location.made.kind = disk",
		"location.made.path = /made",
		"made.location = made",
	}
	for _, each := range []struct {
		kind    string
		lines   []string
		setting string
		want    bool
	}{
		{"disk", twoLocations, "", true},
		{"disk", twoLocations, "auto", true},
		{"disk", twoLocations, "off", false},
		{"disk", twoLocations, "on", true},
		{"s3", s3Films, "", false},
		{"s3", s3Films, "auto", false},
		{"s3", s3Films, "off", false},
		{"s3", s3Films, "on", true},
	} {
		lines := each.lines
		if each.setting != "" {
			lines = append(lines[:len(lines):len(lines)], "location.films.chapterPictures = "+each.setting)
		}
		cfg, err := readWith(t, lines...)
		if err != nil {
			t.Fatalf("%s %q: %v", each.kind, each.setting, err)
		}
		if got := cfg.Films()[0].MakesChapterPictures(); got != each.want {
			t.Errorf("%s with chapterPictures %q: %v, want %v", each.kind, each.setting, got, each.want)
		}
	}
	for _, refused := range []string{"location.films.chapterPictures = yes", "location.made.chapterPictures = off"} {
		if _, err := readWith(t, append(twoLocations[:len(twoLocations):len(twoLocations)], refused)...); err == nil || !strings.Contains(err.Error(), "chapterPictures") {
			t.Errorf("%s: %v, want it refused", refused, err)
		}
	}
}
