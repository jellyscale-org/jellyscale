//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// joinLine is the report's line for a joined title.
var joinLine = regexp.MustCompile(`^Titles .+ are one (film|show): .+ is joined into .+\.$`)

// TestFilmsThatTurnOutToBeOneFilmJoinUnderTheOlder checks that two titles of one
// film join under the older, and that a rename back does not undo the join.
func TestFilmsThatTurnOutToBeOneFilmJoinUnderTheOlder(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Join Film (2001).mkv", content("join-old", 4096)),
		put("films", "Joinfilm (2001) {tmdb-55}.mkv", content("join-new", 4096)),
		startWorker(),
		remember("old", "films", "Join Film (2001).mkv"),
		remember("new", "films", "Joinfilm (2001) {tmdb-55}.mkv"),
		rename("films", "Joinfilm (2001) {tmdb-55}.mkv", "Join Film (2001) {tmdb-55}.mkv"),
		scanNow(),
		expectLines("Titles {old} and {new} are one film: {new} is joined into {old}."),
		expectMerged("new", "old"),
		expectFilmNames("Join Film|2001|"),
		expectSameTitle("old", "films", "Join Film (2001) {tmdb-55}.mkv"),
		rename("films", "Join Film (2001) {tmdb-55}.mkv", "Joinfilm (2001) {tmdb-55}.mkv"),
		scanNow(),
		expectMerged("new", "old"),
		expectFilmNames("Join Film|2001|"),
		expectSameTitle("old", "films", "Joinfilm (2001) {tmdb-55}.mkv"),
	)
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
