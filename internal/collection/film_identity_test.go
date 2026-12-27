package collection

import (
	"testing"
)

func TestOwnFilmFolder(t *testing.T) {
	key := nameKey(kindFilm, "Example Film", 2001, "")
	cases := []struct {
		name     string
		location string
		fileKey  string
		disc     bool
		readKey  string
		want     place
		wantOK   bool
	}{
		{"matching folder", "films", "Example Film (2001)/Example Film (2001).mkv", false, key, place{"films", "Example Film (2001)"}, true},
		{"matching nested folder", "films", "Drama/Example Film (2001)/Example.Film.2001.720p.mkv", false, key, place{"films", "Drama/Example Film (2001)"}, true},
		{"folder with tmdb tag", "films", "Example Film (2001) {tmdb-12}/Example Film (2001).mkv", false, key, place{"films", "Example Film (2001) {tmdb-12}"}, true},
		{"disc folder itself", "films", "Example Film (2001)", true, key, place{"films", "Example Film (2001)"}, true},
		{"location root is shared", "films", "Example Film (2001).mkv", false, key, place{}, false},
		{"genre folder is shared", "films", "Drama/Example Film (2001).mkv", false, key, place{}, false},
		{"year folder is shared", "films", "2001/Example Film (2001).mkv", false, key, place{}, false},
		{"different film folder", "films", "Other Film (2001)/Example Film (2001).mkv", false, key, place{}, false},
		{"wrong year folder", "films", "Example Film (2002)/Example Film (2001).mkv", false, key, place{}, false},
		{"cut inside base film folder", "films", "Example Film (2001)/Example Film (2001) - Director's Cut.mkv", false, nameKey(kindFilm, "Example Film", 2001, "Director's Cut"), place{}, false},
		{"undated film", "films", "Example Film/Example Film.mkv", false, nameKey(kindFilm, "Example Film", 0, ""), place{}, false},
		{"empty read key", "films", "Example Film (2001)/movie.mkv", false, "", place{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ownFilmFolder(tc.location, tc.fileKey, tc.disc, tc.readKey)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("ownFilmFolder(%q, %q, %v, %q) = (%v, %v); want (%v, %v)",
					tc.location, tc.fileKey, tc.disc, tc.readKey, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestAgreedValue(t *testing.T) {
	cases := []struct {
		name         string
		values       []string
		wantVal      string
		wantConflict bool
	}{
		{"empty", nil, "", false},
		{"all blank", []string{"", ""}, "", false},
		{"single value", []string{"", "12", ""}, "12", false},
		{"matching values", []string{"12", "12"}, "12", false},
		{"conflicting values", []string{"12", "34"}, "", true},
		{"conflicting with blank", []string{"", "12", "34"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, conflict := agreedValue(tc.values)
			if got != tc.wantVal || conflict != tc.wantConflict {
				t.Errorf("agreedValue(%v) = (%q, %v); want (%q, %v)",
					tc.values, got, conflict, tc.wantVal, tc.wantConflict)
			}
		})
	}
}

func TestFormatIDs(t *testing.T) {
	got := formatIDs([]string{"2", "", "1", "2"}, []string{"tt9", ""})
	want := "imdb-tt9, tmdb-1, tmdb-2"
	if got != want {
		t.Errorf("formatIDs() = %q; want %q", got, want)
	}
}

func TestSharesIdentifier(t *testing.T) {
	if !sharesIdentifier(&title{titleData: titleData{TMDB: "1"}}, &title{titleData: titleData{TMDB: "1"}}) {
		t.Error("expected matching TMDB IDs to share an identifier")
	}
	if !sharesIdentifier(&title{titleData: titleData{IMDb: "tt1"}}, &title{titleData: titleData{IMDb: "tt1"}}) {
		t.Error("expected matching IMDb IDs to share an identifier")
	}
	if sharesIdentifier(&title{titleData: titleData{TMDB: "1"}}, &title{titleData: titleData{TMDB: "2"}}) {
		t.Error("expected different TMDB IDs not to share an identifier")
	}
	if sharesIdentifier(&title{titleData: titleData{}}, &title{titleData: titleData{}}) {
		t.Error("expected empty IDs not to share an identifier")
	}
}
