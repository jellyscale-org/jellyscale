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
	entries := alone(places, titles, nil, hiddenAt)
	got := map[string]int64{}
	for _, entry := range entries {
		got[entry.TitleID] = entry.PositionMs
	}
	if len(got) != 2 || got["film-revived"] != 2000 || got["special"] != 1500 {
		t.Fatalf("alone() = %v, want only film-revived=2000 and special=1500", got)
	}
}

func TestResolvedMarksKeepsNewestAcrossJoins(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	titles := map[string]collection.Placed{
		"film-kept":  {Kept: "film-kept", Kind: "film"},
		"film-alias": {Kept: "film-kept", Kind: "film"},
	}
	got := resolvedMarks([]markEntry{
		{titleID: "film-alias", watched: true, markedAt: t1},
		{titleID: "film-kept", watched: false, markedAt: t2},
	}, titles)
	if m := got["film-kept"]; m.watched || !m.markedAt.Equal(t2) {
		t.Errorf("resolvedMarks[film-kept] = %+v, want watched=false at %v", m, t2)
	}
	// Tie favors the kept title's own row.
	got = resolvedMarks([]markEntry{
		{titleID: "film-alias", watched: true, markedAt: t2},
		{titleID: "film-kept", watched: false, markedAt: t2},
	}, titles)
	if m := got["film-kept"]; m.watched || !m.markedAt.Equal(t2) {
		t.Errorf("resolvedMarks tie = %+v, want kept row watched=false", m)
	}
}

func TestResolvedOverridesKeepsNewestAcrossJoins(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	titles := map[string]collection.Placed{
		"show-kept":  {Kept: "show-kept", Kind: "show"},
		"show-alias": {Kept: "show-kept", Kind: "show"},
		"ep-alias":   {Kept: "ep-kept", Kind: "episode"},
	}
	got := resolvedOverrides([]continueOverride{
		{showID: "show-alias", episodeID: "ep-old", at: t1, markedAt: t1},
		{showID: "show-kept", episodeID: "ep-alias", at: t1, markedAt: t2},
	}, titles)
	ov := got["show-kept"]
	if ov.episodeID != "ep-kept" || !ov.markedAt.Equal(t2) {
		t.Errorf("resolvedOverrides = %+v, want episodeID=ep-kept markedAt=%v", ov, t2)
	}
}

func TestAloneRespectsWatchedMarks(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	titles := map[string]collection.Placed{
		"marked-watched":   {Kept: "marked-watched", Kind: "film", Listed: true},
		"marked-unwatched": {Kept: "marked-unwatched", Kind: "film", Listed: true},
		"restarted":        {Kept: "restarted", Kind: "film", Listed: true},
		"equal-time":       {Kept: "equal-time", Kind: "film", Listed: true},
	}
	places := []held{
		{titleID: "marked-watched", positionMs: 1000, movedAt: t1},
		{titleID: "marked-unwatched", positionMs: 1000, movedAt: t1},
		{titleID: "restarted", positionMs: 2500, movedAt: t3},
		{titleID: "equal-time", positionMs: 1500, movedAt: t2},
	}
	marks := map[string]markEntry{
		"marked-watched":   {titleID: "marked-watched", watched: true, markedAt: t2},
		"marked-unwatched": {titleID: "marked-unwatched", watched: false, markedAt: t2},
		"restarted":        {titleID: "restarted", watched: false, markedAt: t2},
		"equal-time":       {titleID: "equal-time", watched: true, markedAt: t2},
	}
	entries := alone(places, titles, marks, nil)
	if len(entries) != 1 || entries[0].TitleID != "restarted" || entries[0].PositionMs != 2500 {
		t.Fatalf("alone() = %+v, want only restarted@2500", entries)
	}
}

func TestEffectiveState(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	ptrTime := func(v time.Time) *time.Time { return &v }
	ptrHeld := func(pos int64, moved time.Time, played *time.Time) *held {
		return &held{positionMs: pos, movedAt: moved, playedAt: played}
	}
	ptrMark := func(watched bool, at time.Time) *markEntry {
		return &markEntry{watched: watched, markedAt: at}
	}

	cases := []struct {
		name      string
		play      *held
		maxPlayed *time.Time
		mark      *markEntry
		want      State
	}{
		{"nothing", nil, nil, nil, State{}},
		{"part-way play", ptrHeld(5000, t1, nil), nil, nil, State{PositionMs: 5000, Watched: false}},
		{"finished play", ptrHeld(0, t1, ptrTime(t1)), ptrTime(t1), nil, State{PositionMs: 0, Watched: true}},
		{"rewatch part-way", ptrHeld(3000, t2, ptrTime(t1)), ptrTime(t1), nil, State{PositionMs: 3000, Watched: true}},
		{"mark watched clears part-way", ptrHeld(5000, t1, nil), nil, ptrMark(true, t2), State{PositionMs: 0, Watched: true}},
		{"mark unwatched clears finish", ptrHeld(0, t1, ptrTime(t1)), ptrTime(t1), ptrMark(false, t2), State{PositionMs: 0, Watched: false}},
		{"mark unwatched clears part-way", ptrHeld(5000, t1, nil), nil, ptrMark(false, t2), State{PositionMs: 0, Watched: false}},
		{"late report ignored on mark tie", ptrHeld(5000, t2, nil), nil, ptrMark(true, t2), State{PositionMs: 0, Watched: true}},
		{"open playback updates position keeping watched mark", ptrHeld(4000, t2, nil), nil, ptrMark(true, t1), State{PositionMs: 4000, Watched: true}},
		{"rewind to start keeps watched mark", ptrHeld(0, t2, nil), nil, ptrMark(true, t1), State{PositionMs: 0, Watched: true}},
		{"open playback overrides unwatched mark part-way", ptrHeld(4000, t2, ptrTime(t0)), ptrTime(t0), ptrMark(false, t1), State{PositionMs: 4000, Watched: false}},
		{"new finish overrides unwatched mark", ptrHeld(0, t3, ptrTime(t3)), ptrTime(t3), ptrMark(false, t1), State{PositionMs: 0, Watched: true}},
		{"rewatch after watched mark keeps prior finish", ptrHeld(3000, t2, ptrTime(t0)), ptrTime(t0), ptrMark(true, t1), State{PositionMs: 3000, Watched: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveState(tc.play, tc.maxPlayed, tc.mark); got != tc.want {
				t.Errorf("effectiveState = %+v, want %+v", got, tc.want)
			}
		})
	}
}
