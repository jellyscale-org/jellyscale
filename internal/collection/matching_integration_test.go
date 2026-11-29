//go:build integration

package collection_test

import (
	"slices"
	"testing"
)

// TestAFileNotSureOfIsListedAtOnceAndReported checks that a file the server
// can't be sure is the old film never takes its title: it is listed at once as a
// title of its own, the report says why, and the old title is hidden.
func TestAFileNotSureOfIsListedAtOnceAndReported(t *testing.T) {
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", "Mt Film.mkv", content("mt-a", 4096)),
		put("films", "Mt Other (2001).mkv", content("mt-other", 4096)),
		startWorker(),
		remember("old", "films", "Mt Film.mkv"),
		put("films", "Mt Film.mkv", content("mt-b", 4096)),
		scanNow(),
		remember("new", "films", "Mt Film.mkv"),
		expectNotSameTitle("old", "films", "Mt Film.mkv"),
		expectTitleState("old", true),
		expectLines(
			"Not sure of Mt Film.mkv in location films: its name matches Mt Film, but one of them has no year. It is listed as a new title, {new}.",
			"Hidden Mt Film.mkv in location films, of title {old}.",
		),
		expectTitles(film("Mt Film", -1, "", "", ""), film("Mt Other", 2001, "", "", "")),
	)
}

// TestFilmsMatchByNameOnlyWhenBothNamesHaveAYear checks that a film without a year
// is never taken for a film of the same name by its name alone.
func TestFilmsMatchByNameOnlyWhenBothNamesHaveAYear(t *testing.T) {
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", "Yr Film (2001).mkv", content("yr-a", 4096)),
		put("films", "Yr Other (2001).mkv", content("yr-other", 4096)),
		startWorker(),
		remember("old", "films", "Yr Film (2001).mkv"),
		remove("films", "Yr Film (2001).mkv"),
		put("films", "Yr Film.mkv", content("yr-b", 4096)),
		scanNow(),
		remember("new", "films", "Yr Film.mkv"),
		expectNotSameTitle("old", "films", "Yr Film.mkv"),
		expectTitleState("old", true),
		expectLines(
			"Not sure of Yr Film.mkv in location films: its name matches Yr Film, but one of them has no year. It is listed as a new title, {new}.",
			"Named without a year: Yr Film.mkv. It is listed by its name alone.",
		),
	)
}

// TestADatedAndAnUndatedShowOfOneNameAreNeverMatched checks that a show with a
// year and an undated show of the same name stay two shows, and the report says so.
func TestADatedAndAnUndatedShowOfOneNameAreNeverMatched(t *testing.T) {
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", "Sh Dated (2009)/Season 01/Sh Dated (2009) - S01E01 - One.mkv", content("sh-one", 4096)),
		startWorker(),
		put("films", "Sh Dated/Season 01/Sh Dated - S01E02 - Two.mkv", content("sh-two", 4096)),
		scanNow(),
		remember("undated", "films", "Sh Dated/Season 01/Sh Dated - S01E02 - Two.mkv"),
		expectTitlesAndShows(2,
			episode("Sh Dated", 2009, 1, 1, 1, "", "One"),
			episode("Sh Dated", -1, 1, 2, 2, "", "Two"),
		),
		expectLines("Not sure of Sh Dated/Season 01/Sh Dated - S01E02 - Two.mkv in location films: its name matches Sh Dated, but one of them has no year. It is listed as a new title, {undated}."),
	)
}

// TestNearIdenticalCopiesOfTwoFilmsAreNeverOneTitle checks that two files of one
// size, equal at both ends and different in the middle, are never taken for one
// file: the second is a title of its own.
func TestNearIdenticalCopiesOfTwoFilmsAreNeverOneTitle(t *testing.T) {
	original := content("ni-film", 200<<10)
	nearCopy := slices.Clone(original)
	nearCopy[len(nearCopy)/2] ^= 0xFF
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", "Ni Film (2001).mkv", original),
		put("films", "Ni Keep (2001).mkv", content("ni-keep", 4096)),
		startWorker(),
		remember("old", "films", "Ni Film (2001).mkv"),
		remove("films", "Ni Film (2001).mkv"),
		put("films", "Ni Copy (2001).mkv", nearCopy),
		scanNow(),
		remember("copy", "films", "Ni Copy (2001).mkv"),
		expectNotSameTitle("old", "films", "Ni Copy (2001).mkv"),
		expectTitleState("old", true),
		expectTitles(film("Ni Keep", 2001, "", "", ""), film("Ni Copy", 2001, "", "", "")),
	)
}

// TestIdenticalBytesTakeNoHistoryFromAnotherTitleOrIdentifier checks that a file
// whose bytes match two titles, or match a title that names another identifier, is
// a title of its own and takes no history from either.
func TestIdenticalBytesTakeNoHistoryFromAnotherTitleOrIdentifier(t *testing.T) {
	same := content("same-bytes", 4096)
	t.Run("the bytes of two titles", func(t *testing.T) {
		runSteps(t, newFilmsAndShelfOn(t, "disk"),
			put("films", "Ib One (2001) {tmdb-1}.mkv", same),
			put("films", "Ib Two (2001) {tmdb-2}.mkv", same),
			startWorker(),
			remember("one", "films", "Ib One (2001) {tmdb-1}.mkv"),
			remember("two", "films", "Ib Two (2001) {tmdb-2}.mkv"),
			expectTitles(film("Ib One", 2001, "", "1", ""), film("Ib Two", 2001, "", "2", "")),
			put("films", "Ib Newer (2001).mkv", same),
			scanNow(),
			remember("newer", "films", "Ib Newer (2001).mkv"),
			expectNotSameTitle("one", "films", "Ib Newer (2001).mkv"),
			expectNotSameTitle("two", "films", "Ib Newer (2001).mkv"),
			expectLines("Not sure of Ib Newer (2001).mkv in location films: its bytes match files of more than one title. It is listed as a new title, {newer}."),
		)
	})
	t.Run("the bytes of a title that names another identifier", func(t *testing.T) {
		runSteps(t, newFilmsAndShelfOn(t, "disk"),
			put("films", "Ib Solo (2001) {tmdb-7}.mkv", same),
			put("films", "Ib Keep (2001).mkv", content("ib-keep", 4096)),
			startWorker(),
			remember("solo", "films", "Ib Solo (2001) {tmdb-7}.mkv"),
			put("films", "Ib Solo Copy (2001) {tmdb-8}.mkv", same),
			scanNow(),
			remember("copy", "films", "Ib Solo Copy (2001) {tmdb-8}.mkv"),
			expectNotSameTitle("solo", "films", "Ib Solo Copy (2001) {tmdb-8}.mkv"),
			expectSameTitle("solo", "films", "Ib Solo (2001) {tmdb-7}.mkv"),
		)
	})
}
