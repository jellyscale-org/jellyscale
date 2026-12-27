//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// joinLine is the report's line for a joined title.
var joinLine = regexp.MustCompile(`^Titles .+ are one (film|show): .+ is joined into .+\.$`)

// TestFilmsThatTurnOutToBeOneFilmJoinUnderTheOlder checks that two titles of one
// film (same name and year, given the same identifier) join under the older,
// the one a scan created first, and that a rename back does not undo the join.
func TestFilmsThatTurnOutToBeOneFilmJoinUnderTheOlder(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Join Film (2001) {tmdb-55}.mkv", content("join-old", 4096)),
		startWorker(),
		remember("old", "films", "Join Film (2001) {tmdb-55}.mkv"),
		put("films", "Join.Film.2001.mkv", content("join-new", 4096)),
		scanNow(),
		remember("new", "films", "Join.Film.2001.mkv"),
		rename("films", "Join.Film.2001.mkv", "Join.Film.2001 {tmdb-55}.mkv"),
		scanNow(),
		expectLines("Titles {old} and {new} are one film: {new} is joined into {old}."),
		expectMerged("new", "old"),
		expectFilmNames("Join Film|2001|"),
		expectSameTitle("old", "films", "Join.Film.2001 {tmdb-55}.mkv"),
		rename("films", "Join.Film.2001 {tmdb-55}.mkv", "Join.Film.2001.mkv"),
		scanNow(),
		expectMerged("new", "old"),
		expectFilmNames("Join Film|2001|"),
		expectSameTitle("old", "films", "Join.Film.2001.mkv"),
	)
}

// TestMistypedIDMatchingDifferentFilmNeverMerges checks that adding an ID to a
// listed film that matches a listed film of a different name or year leaves two
// separate titles and reports why.
func TestMistypedIDMatchingDifferentFilmNeverMerges(t *testing.T) {
	t.Run("different name", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		runSteps(t, deploy,
			put("films", "Harbour Film (2001) {tmdb-55}.mkv", content("mistype-a", 4096)),
			startWorker(),
			remember("first", "films", "Harbour Film (2001) {tmdb-55}.mkv"),
			put("films", "Lantern Film (2004).mkv", content("mistype-b", 4096)),
			scanNow(),
			remember("second", "films", "Lantern Film (2004).mkv"),
			rename("films", "Lantern Film (2004).mkv", "Lantern Film (2004) {tmdb-55}.mkv"),
			scanNow(),
			expectNoLine(joinLine),
			expectNotSameTitle("first", "films", "Lantern Film (2004) {tmdb-55}.mkv"),
			expectTitles(film("Harbour Film", 2001, "", "55", ""), film("Lantern Film", 2004, "", "55", "")),
			expectLines("Not joined: {first} (Harbour Film, 2001) and {second} (Lantern Film, 2004) share identifier tmdb-55, but have different names or years. Both stay listed; check the identifier in each file's name."),
		)
	})
	t.Run("different year", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		runSteps(t, deploy,
			put("films", "Harbour Film (2001) {tmdb-55}.mkv", content("mistype-year-a", 4096)),
			startWorker(),
			remember("first", "films", "Harbour Film (2001) {tmdb-55}.mkv"),
			put("films", "Harbour Film (2008).mkv", content("mistype-year-b", 4096)),
			scanNow(),
			remember("second", "films", "Harbour Film (2008).mkv"),
			rename("films", "Harbour Film (2008).mkv", "Harbour Film (2008) {tmdb-55}.mkv"),
			scanNow(),
			expectNoLine(joinLine),
			expectNotSameTitle("first", "films", "Harbour Film (2008) {tmdb-55}.mkv"),
			expectTitles(film("Harbour Film", 2001, "", "55", ""), film("Harbour Film", 2008, "", "55", "")),
			expectLines("Not joined: {first} (Harbour Film, 2001) and {second} (Harbour Film, 2008) share identifier tmdb-55, but have different names or years. Both stay listed; check the identifier in each file's name."),
		)
	})
}

// TestFilmsWithDifferentIdentifiersAreNeverJoined checks that two files of one
// name and year, naming different identifiers, stay two titles, and that the
// report says the second is not sure.
func TestFilmsWithDifferentIdentifiersAreNeverJoined(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Join Two (2001) {tmdb-1}.mkv", content("two-a", 4096)),
		startWorker(),
		remember("first", "films", "Join Two (2001) {tmdb-1}.mkv"),
		put("films", "Join Two (2001) {tmdb-2}.mkv", content("two-b", 4096)),
		scanNow(),
		remember("second", "films", "Join Two (2001) {tmdb-2}.mkv"),
		expectNoLine(joinLine),
		expectTitles(film("Join Two", 2001, "", "1", ""), film("Join Two", 2001, "", "2", "")),
		expectLines("Not sure of Join Two (2001) {tmdb-2}.mkv in location films: its identifier names another film than Join Two. It is listed as a new title, {second}."),
	)
}

// TestACutAndItsFilmWithOneTMDBIDAreNotJoined checks that a cut and its film are
// two titles even with one identifier, and that a film and a show with one
// TMDB number are not matched.
func TestACutAndItsFilmWithOneTMDBIDAreNotJoined(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Jc Film (2001) {tmdb-5}.mkv", content("jc-film", 4096)),
		put("films", "Jc Film (2001) - Director's Cut {tmdb-5}.mkv", content("jc-cut", 4096)),
		put("films", "Tm Film (2001) {tmdb-7}.mkv", content("tm-film", 4096)),
		put("films", "Tm Show (2009) {tmdb-7}/Season 01/Tm Show (2009) - S01E01 - Pilot.mkv", content("tm-show", 4096)),
		startWorker(),
		expectNoLine(joinLine),
		expectTitles(
			film("Jc Film", 2001, "", "5", ""),
			film("Jc Film", 2001, "Director's Cut", "5", ""),
			film("Tm Film", 2001, "", "7", ""),
			episode("Tm Show", 2009, 1, 1, 1, "", "Pilot"),
		),
	)
}

// TestARenamedCutOrPartThatLosesItsLabelJoinsItsFilm checks that a cut or part
// renamed so its name drops the label is the film's version: the title joins
// the film it names, and the report says so.
func TestARenamedCutOrPartThatLosesItsLabelJoinsItsFilm(t *testing.T) {
	rows := []struct {
		name, label, unlabelled string
	}{
		{"cut", "M6 Film (2001)/M6 Film (2001) - Director's Cut.mkv", "M6 Film (2001)/M6 Film (2001).720p.mkv"},
		{"part", "M6 Film (2001)/M6 Film (2001) - Part 2.mkv", "M6 Film (2001)/M6 Film (2001).1080p.mkv"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			runSteps(t, deploy,
				put("films", "M6 Film (2001)/M6 Film (2001).mkv", content("m6-film", 4096)),
				startWorker(),
				remember("film", "films", "M6 Film (2001)/M6 Film (2001).mkv"),
				put("films", row.label, content("m6-label", 4096)),
				scanNow(),
				remember("label", "films", row.label),
				rename("films", row.label, row.unlabelled),
				scanNow(),
				expectLines("Titles {film} and {label} are one film: {label} is joined into {film}."),
				expectMerged("label", "film"),
				expectSameTitle("film", "films", row.unlabelled),
				expectVersionsOf("film", 2),
				expectFilmNames("M6 Film|2001|"),
			)
		})
	}
}
