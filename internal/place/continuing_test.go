package place

import (
	"testing"
	"time"

	"jellyscale/internal/collection"
)

func TestHideTarget(t *testing.T) {
	titles := map[string]collection.Placed{
		"film-alias": {Kept: "film-kept", Kind: "film", Listed: true},
		"show-alias": {Kept: "show-kept", Kind: "show", Listed: true},
		"regular-ep": {Kept: "regular-ep", Kind: "episode", ShowID: "show-kept", Season: 2, Listed: true},
		"special-ep": {Kept: "special-ep", Kind: "episode", ShowID: "show-kept", Season: 0, Listed: true},
		"season-row": {Kept: "season-row", Kind: "season", Listed: true},
	}
	cases := []struct {
		id   string
		want string
	}{
		{"film-alias", "film-kept"},
		{"show-alias", "show-kept"},
		{"regular-ep", "show-kept"},
		{"REGULAR-EP", "show-kept"},
		{"special-ep", "special-ep"},
		{"season-row", ""},
		{"unknown-id", ""},
	}
	for _, tc := range cases {
		if got := hideTarget(titles, tc.id); got != tc.want {
			t.Errorf("hideTarget(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}

func TestResolvedHiddenKeepsLatestAcrossJoins(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	titles := map[string]collection.Placed{
		"film-old": {Kept: "film-old", Kind: "film"},
		"film-new": {Kept: "film-old", Kind: "film"},
	}
	got := resolvedHidden([]hiddenEntry{
		{titleID: "film-old", hiddenAt: t1},
		{titleID: "film-new", hiddenAt: t2},
	}, titles)
	if !got["film-old"].Equal(t2) {
		t.Errorf("resolvedHidden[film-old] = %v, want %v", got["film-old"], t2)
	}
}

func TestAloneRespectsHiddenAt(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	titles := map[string]collection.Placed{
		"film-hidden":  {Kept: "film-hidden", Kind: "film", Listed: true},
		"film-equal":   {Kept: "film-equal", Kind: "film", Listed: true},
		"film-revived": {Kept: "film-revived", Kind: "film", Listed: true},
		"special":      {Kept: "special", Kind: "episode", ShowID: "show-1", Season: 0, Listed: true},
		"regular":      {Kept: "regular", Kind: "episode", ShowID: "show-1", Season: 1, Listed: true},
	}
	places := []held{
		{titleID: "film-hidden", positionMs: 1000, movedAt: t1},
		{titleID: "film-equal", positionMs: 1000, movedAt: t2},
		{titleID: "film-revived", positionMs: 2000, movedAt: t3},
		{titleID: "special", positionMs: 1500, movedAt: t1},
		{titleID: "regular", positionMs: 1500, movedAt: t1},
	}
	// Hiding the show must not hide its part-way special.
	hiddenAt := map[string]time.Time{
		"film-hidden":  t2,
		"film-equal":   t2,
		"film-revived": t2,
		"show-1":       t3,
	}
	entries := alone(places, titles, hiddenAt)
	got := map[string]int64{}
	for _, entry := range entries {
		got[entry.TitleID] = entry.PositionMs
	}
	if len(got) != 2 || got["film-revived"] != 2000 || got["special"] != 1500 {
		t.Fatalf("alone() = %v, want only film-revived=2000 and special=1500", got)
	}
}
