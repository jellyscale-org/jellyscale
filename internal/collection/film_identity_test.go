package collection

import (
	"testing"
)

func TestOwnFilmFolders(t *testing.T) {
	key := nameKey(kindFilm, "Example Film", 2001, "")
	extKey := nameKey(kindFilm, "Example Film", 2001, "Extended")
	partKey := nameKey(kindFilm, "Example Film", 2001, "Part 1")
	cases := []struct {
		name     string
		location string
		fileKey  string
		disc     bool
		readKey  string
		want     []place
	}{
		{"matching folder", "films", "Example Film (2001)/Example Film (2001).mkv", false, key, []place{{"films", "Example Film (2001)"}}},
		{"matching nested folder", "films", "Drama/Example Film (2001)/Example.Film.2001.720p.mkv", false, key, []place{{"films", "Drama/Example Film (2001)"}}},
		{"subfolder inside own folder", "films", "Example Film (2001)/4K/Example Film (2001).mkv", false, key, []place{{"films", "Example Film (2001)"}}},
		{"sibling resolution subfolders", "films", "Example Film (2001)/1080p/Example Film (2001).mkv", false, key, []place{{"films", "Example Film (2001)"}}},
		{"folder with tmdb tag", "films", "Example Film (2001) {tmdb-12}/Example Film (2001).mkv", false, key, []place{{"films", "Example Film (2001) {tmdb-12}"}}},
		{"disc folder itself", "films", "Example Film (2001)", true, key, []place{{"films", "Example Film (2001)"}}},
		{"disc inside subfolder of own folder", "films", "Example Film (2001)/4K", true, key, []place{{"films", "Example Film (2001)"}}},
		{"extended cut inside base film folder", "films", "Example Film (2001)/Example Film (2001) - Extended.mkv", false, extKey, []place{{"films", "Example Film (2001)"}}},
		{"part inside base film folder", "films", "Example Film (2001)/Example Film (2001) - Part 1.mkv", false, partKey, []place{{"films", "Example Film (2001)"}}},
		{"location root is shared", "films", "Example Film (2001).mkv", false, key, nil},
		{"genre folder is shared", "films", "Drama/Example Film (2001).mkv", false, key, nil},
		{"year folder is shared", "films", "2001/Example Film (2001).mkv", false, key, nil},
		{"different film folder", "films", "Other Film (2001)/Example Film (2001).mkv", false, key, nil},
		{"wrong year folder", "films", "Example Film (2002)/Example Film (2001).mkv", false, key, nil},
		{"undated film", "films", "Example Film/Example Film.mkv", false, nameKey(kindFilm, "Example Film", 0, ""), nil},
		{"empty read key", "films", "Example Film (2001)/movie.mkv", false, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ownFilmFolders(tc.location, tc.fileKey, tc.disc, tc.readKey)
			if len(got) != len(tc.want) {
				t.Fatalf("ownFilmFolders(%q, %q, %v, %q) = %v; want %v",
					tc.location, tc.fileKey, tc.disc, tc.readKey, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("ownFilmFolders(%q, %q, %v, %q)[%d] = %v; want %v",
						tc.location, tc.fileKey, tc.disc, tc.readKey, i, got[i], tc.want[i])
				}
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
