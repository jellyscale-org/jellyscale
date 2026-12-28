package collection

import (
	"strings"
	"testing"
	"time"
)

func testFilmCatalogue(now time.Time) *catalogue {
	known := newCatalogue(now)
	known.found = &listing{
		declared:   map[string]bool{"films": true},
		answered:   map[string]bool{"films": true},
		untouched:  map[string][]string{},
		unreadable: map[string][]string{},
	}
	return known
}

func TestScheduledGraceDefersTwoVersionHalfRenameAndAllowsNewFilm(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	known := testFilmCatalogue(t0)
	known.scheduled = true
	known.grace = 60 * time.Minute

	filmA := known.newTitle(titleData{
		Kind: kindFilm, Name: "Lantern Harbor", Year: 2004,
		NameKey: nameKey(kindFilm, "Lantern Harbor", 2004, ""), Season: -1, First: -1, Last: -1,
	})
	row1 := &row{ID: "r1", rowData: rowData{
		Title: filmA.ID, Location: "films", Key: "Lantern Harbor (2004).mkv",
		Token: "tok1", Size: 1000, Identity: "id-a1", ReadKey: filmA.NameKey, State: statePresent,
	}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-time.Hour)}
	row1Stored := row1.rowData
	row1.stored = &row1Stored
	known.addRow(row1)

	row2 := &row{ID: "r2", rowData: rowData{
		Title: filmA.ID, Location: "films", Key: "Lantern Harbor (2004) 4K.mkv",
		Token: "tok2", Size: 2000, Identity: "id-a2", ReadKey: filmA.NameKey, State: statePresent,
	}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-50 * time.Minute)}
	row2Stored := row2.rowData
	row2.stored = &row2Stored
	known.addRow(row2)
	known.reindex()

	// Rename only version 1 mid-rename, leave version 2 alone, and add a new yearless film.
	known.found.files = []*foundFile{
		{
			video:    video{Key: "Beacon Cove (2004).mkv", Size: 1000, Token: "tok1"},
			Location: "films", Identity: "id-a1",
			read: reading{Kind: kindFilm, Name: "Beacon Cove", Year: 2004},
		},
		{
			video:    video{Key: "Lantern Harbor (2004) 4K.mkv", Size: 2000, Token: "tok2"},
			Location: "films", Identity: "id-a2",
			read: reading{Kind: kindFilm, Name: "Lantern Harbor", Year: 2004},
		},
		{
			video:    video{Key: "Quiet Pine.mkv", Size: 3000, Token: "tok3"},
			Location: "films", Identity: "id-new",
			read: reading{Kind: kindFilm, Name: "Quiet Pine", Year: 0},
		},
	}

	known.follow(nil)

	if filmA.Name != "Lantern Harbor" || filmA.Year != 2004 {
		t.Fatalf("filmA was renamed within grace: got %q (%d)", filmA.Name, filmA.Year)
	}
	if row1.Title != filmA.ID || row2.Title != filmA.ID {
		t.Fatalf("versions split within grace: row1.Title=%s row2.Title=%s want %s", row1.Title, row2.Title, filmA.ID)
	}
	if len(known.notes) == 0 || !strings.Contains(known.notes[0].line, "Deferred rename, split, or join") ||
		!strings.Contains(known.notes[0].line, "Beacon Cove (2004).mkv in location films") ||
		!strings.Contains(known.notes[0].line, "Lantern Harbor (2004) 4K.mkv in location films") {
		t.Fatalf("expected deferred note naming file paths, got notes=%v", known.notes)
	}
	foundNew := false
	for _, owner := range known.live(kindFilm) {
		if owner.Name == "Quiet Pine" && owner.Year == 0 {
			foundNew = true
		}
	}
	if !foundNew {
		t.Fatal("newly added yearless film was not listed immediately")
	}
	if known.pendingKept[filmA.ID] != t0 {
		t.Fatalf("pendingKept[%s]=%v, want %v", filmA.ID, known.pendingKept[filmA.ID], t0)
	}
}

func TestScheduledGracePreventsMidSwapConflictingIDAttachment(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	known := testFilmCatalogue(t0)
	known.scheduled = true
	known.grace = 60 * time.Minute

	filmA := known.newTitle(titleData{
		Kind: kindFilm, Name: "Northwind", Year: 2001, TMDB: "100",
		NameKey: nameKey(kindFilm, "Northwind", 2001, ""), Season: -1, First: -1, Last: -1,
	})
	filmB := known.newTitle(titleData{
		Kind: kindFilm, Name: "Southwind", Year: 2002, TMDB: "200",
		NameKey: nameKey(kindFilm, "Southwind", 2002, ""), Season: -1, First: -1, Last: -1,
	})
	for _, pair := range []struct {
		id, key, tok, ident string
		t                   *title
	}{
		{"r1", "Northwind (2001) {tmdb-100}.mkv", "t1", "id-1", filmA},
		{"r2", "Southwind (2002) {tmdb-200}.mkv", "t2", "id-2", filmB},
	} {
		r := &row{ID: pair.id, rowData: rowData{
			Title: pair.t.ID, Location: "films", Key: pair.key, Token: pair.tok, Size: 1000,
			Identity: pair.ident, ReadKey: pair.t.NameKey, State: statePresent,
		}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-time.Hour)}
		s := r.rowData
		r.stored = &s
		known.addRow(r)
	}
	known.reindex()

	// Mid-swap: filmA moved to tmp.mkv, filmB moved to filmA's path with filmA's TMDB ID.
	known.found.files = []*foundFile{
		{
			video: video{Key: "tmp.mkv", Size: 1000, Token: "t1"}, Location: "films", Identity: "id-1",
			read: reading{Kind: kindFilm, Name: "tmp", Year: 0},
		},
		{
			video: video{Key: "Northwind (2001) {tmdb-100}.mkv", Size: 1000, Token: "t2"}, Location: "films", Identity: "id-2",
			read: reading{Kind: kindFilm, Name: "Northwind", Year: 2001, TMDB: "100"},
		},
	}

	decided := known.follow(nil)
	known.decideMissing(&decided)

	if filmA.MergedInto != "" || filmB.MergedInto != "" {
		t.Fatalf("titles merged during mid-swap: A=%q B=%q", filmA.MergedInto, filmB.MergedInto)
	}
	if len(known.rowsOf[filmA.ID]) != 1 {
		t.Fatalf("filmB's file was attached to filmA during mid-swap: %d rows", len(known.rowsOf[filmA.ID]))
	}
	if filmA.Name != "Northwind" || filmB.Name != "Southwind" {
		t.Fatalf("titles renamed during mid-swap: A=%q B=%q", filmA.Name, filmB.Name)
	}
	for _, r := range known.rowsOf[filmB.ID] {
		if r.State != statePresent {
			t.Fatalf("filmB file state after mid-swap scan = %q, want present", r.State)
		}
	}
	if lines := strings.Join(known.waitingLines(), "\n"); strings.Contains(lines, "--gone") {
		t.Fatalf("deferred row emitted --gone prompt:\n%s", lines)
	}
}

func TestScheduledGraceDefersEpisodeNoteNamesFilePath(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	known := testFilmCatalogue(t0)
	known.scheduled = true
	known.grace = 60 * time.Minute

	show := known.newTitle(titleData{Kind: kindShow, Name: "Harbor Watch", Year: 2010, NameKey: showKey("Harbor Watch", 2010), Season: -1, First: -1, Last: -1})
	season := known.newTitle(titleData{Kind: kindSeason, Parent: show.ID, Season: 1, First: -1, Last: -1})
	ep := known.newTitle(titleData{Kind: kindEpisode, Parent: season.ID, Name: "Pilot", Season: 1, First: 1, Last: 1})
	r := &row{ID: "re1", rowData: rowData{
		Title: ep.ID, Location: "films", Key: "Harbor Watch (2010)/Season 01/Harbor Watch - S01E01 - Pilot.mkv",
		Token: "tok", Size: 1000, Identity: "ep-1", ReadKey: episodeKey(show.NameKey, 1, 1, 1), State: statePresent,
	}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-time.Hour)}
	s := r.rowData
	r.stored = &s
	known.addRow(r)
	known.reindex()

	known.heldByGrace(ep)
	if len(known.notes) == 0 || strings.Contains(known.notes[0].line, "()") ||
		!strings.Contains(known.notes[0].line, "Harbor Watch - S01E01 - Pilot.mkv in location films") {
		t.Fatalf("unexpected episode deferral note: %v", known.notes)
	}
}

func TestWaitsReportsTrueForDeferredByGrace(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	known := testFilmCatalogue(t0)
	filmA := known.newTitle(titleData{
		Kind: kindFilm, Name: "Lantern Ridge", Year: 2005,
		NameKey: nameKey(kindFilm, "Lantern Ridge", 2005, ""), Season: -1, First: -1, Last: -1,
	})
	r := &row{ID: "rw1", rowData: rowData{
		Title: filmA.ID, Location: "films", Key: "Lantern Ridge (2005).mkv",
		Token: "tok", Size: 1000, Identity: "rw-id", ReadKey: filmA.NameKey, State: statePresent,
	}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-time.Hour), deferredByGrace: true}
	s := r.rowData
	r.stored = &s
	known.addRow(r)
	known.reindex()

	if !known.waits(filmA) {
		t.Fatal("waits() returned false for a title with a deferredByGrace row")
	}
}

func TestGradualLossAcrossScheduledScansHoldsRestAndMarksLocationAway(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	known := testFilmCatalogue(t0)
	known.scheduled = true

	// 4 files already hidden since the last requested scan, 6 remaining (2 missing now, 4 present).
	for i := 1; i <= 10; i++ {
		f := known.newTitle(titleData{
			Kind: kindFilm, Name: "Sample", Year: 2000 + i,
			NameKey: nameKey(kindFilm, "Sample", 2000+i, ""), Season: -1, First: -1, Last: -1,
		})
		r := &row{ID: "r" + string(rune('0'+i)), rowData: rowData{
			Title: f.ID, Location: "films", Key: "Sample " + string(rune('0'+i)) + ".mkv",
			Token: "tok", Size: 1000, Identity: "id-" + string(rune('0'+i)), ReadKey: f.NameKey, State: statePresent,
		}, finishedState: statePresent, finishedLocation: "films", addedAt: t0.Add(-time.Hour)}
		if i <= 4 {
			r.State = stateHidden
			r.finishedState = stateHidden
			r.finishedLocation = ""
			r.lostSinceRequest = true
			r.lostLocation = "films"
		}
		s := r.rowData
		r.stored = &s
		known.addRow(r)
		if i >= 7 {
			known.found.files = append(known.found.files, &foundFile{
				video: video{Key: r.Key, Size: 1000, Token: "tok"}, Location: "films", Identity: r.Identity,
				read: reading{Kind: kindFilm, Name: f.Name, Year: f.Year},
			})
		}
	}
	known.reindex()

	away := known.awayLocations(nil)
	if !away["films"] {
		t.Fatal("expected films to be marked away when gradual loss reaches 6 of 10")
	}
	decided := known.judgeMissing(nil, away)
	lines := known.decideMissing(&decided)
	for i := 4; i < 6; i++ {
		if known.rows[i].State != stateHeld {
			t.Errorf("row %d state=%q, want held", i+1, known.rows[i].State)
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "2 of 10 files of location films are not found in any location (4 more were already hidden since the last requested scan, 6 of 10 lost in all).") {
		t.Fatalf("unexpected summary lines:\n%s", joined)
	}
}
