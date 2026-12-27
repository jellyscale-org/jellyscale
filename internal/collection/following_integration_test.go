//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

var splitLine = regexp.MustCompile(`^Split `)

// TestTitlesFollowTheirFiles runs the review's cases of a title that follows
// its files through labels, copies and identifiers. Each row is one scenario.
func TestTitlesFollowTheirFiles(t *testing.T) {
	rows := []identityRow{
		{"a copy under another name, the original removed: one title, named as the copy", []op{
			put("films", "Fo Film (2001).mkv", content("fo", 4096)),
			put("films", "Fo Other (2001).mkv", content("fo-other", 4096)),
			startWorker(),
			remember("film", "films", "Fo Film (2001).mkv"),
			copyTo("films", "Fo Film (2001).mkv", "films", "Fo Copy Name (2001).mkv"),
			scanNow(),
			remove("films", "Fo Film (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fo Copy Name (2001).mkv"),
			expectTitles(film("Fo Copy Name", 2001, "", "", ""), film("Fo Other", 2001, "", "", "")),
		}},
		{"with a second version, a copy under the same name keeps the title's name and stays in it", []op{
			put("films", "Fo Two (2001)/Fo Two (2001).mkv", content("fo-two-a", 4096)),
			put("films", "Fo Two (2001)/Fo.Two.2001.720p.mkv", content("fo-two-b", 4096)),
			startWorker(),
			remember("film", "films", "Fo Two (2001)/Fo Two (2001).mkv"),
			copyTo("films", "Fo Two (2001)/Fo Two (2001).mkv", "films", "Fo Two (2001)/Fo Two (2001) [copy].mkv"),
			scanNow(),
			remove("films", "Fo Two (2001)/Fo Two (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fo Two (2001)/Fo Two (2001) [copy].mkv"),
			expectTitles(film("Fo Two", 2001, "", "", "")),
			expectVersionsOf("film", 2),
		}},
		{"two versions labelled Extended and Director's Cut before one scan: the old ID is the cut of the file added first", []op{
			put("films", "Fb Cut (2001)/Fb Cut (2001).mkv", content("fb-a", 4096)),
			startWorker(),
			remember("cut", "films", "Fb Cut (2001)/Fb Cut (2001).mkv"),
			put("films", "Fb Cut (2001)/Fb Cut.2001.720p.mkv", content("fb-b", 4096)),
			scanNow(),
			expectVersionsOf("cut", 2),
			rename("films", "Fb Cut (2001)/Fb Cut (2001).mkv", "Fb Cut (2001)/Fb Cut (2001) - Extended.mkv"),
			rename("films", "Fb Cut (2001)/Fb Cut.2001.720p.mkv", "Fb Cut (2001)/Fb Cut (2001) - Director's Cut.mkv"),
			scanNow(),
			expectSameTitle("cut", "films", "Fb Cut (2001)/Fb Cut (2001) - Extended.mkv"),
			expectNotSameTitle("cut", "films", "Fb Cut (2001)/Fb Cut (2001) - Director's Cut.mkv"),
			expectTitles(
				film("Fb Cut", 2001, "Extended", "", ""),
				film("Fb Cut", 2001, "Director's Cut", "", ""),
			),
		}},
		{"two versions both labelled Extended before one scan: one title, the old ID", []op{
			put("films", "Fb2 Cut (2001) {tmdb-22}.mkv", content("fb2-a", 4096)),
			put("films", "Fb2.Cut.2001.720p {tmdb-22}.mkv", content("fb2-b", 4096)),
			startWorker(),
			remember("cut", "films", "Fb2 Cut (2001) {tmdb-22}.mkv"),
			expectVersionsOf("cut", 2),
			rename("films", "Fb2 Cut (2001) {tmdb-22}.mkv", "Fb2 Cut (2001) - Extended {tmdb-22}.mkv"),
			rename("films", "Fb2.Cut.2001.720p {tmdb-22}.mkv", "Fb2.Cut.2001.Extended.720p {tmdb-22}.mkv"),
			scanNow(),
			expectSameTitle("cut", "films", "Fb2 Cut (2001) - Extended {tmdb-22}.mkv"),
			expectSameTitle("cut", "films", "Fb2.Cut.2001.Extended.720p {tmdb-22}.mkv"),
			expectTitles(film("Fb2 Cut", 2001, "Extended", "22", "")),
			expectVersionsOf("cut", 2),
		}},
		{"two versions with different names grouped by one identifier: kept through a rescan, then renamed alike: nothing splits", []op{
			put("films", "Fc One (2001) {tmdb-9}.mkv", content("fc-a", 4096)),
			put("films", "Fc Two (2001) {tmdb-9}.mkv", content("fc-b", 4096)),
			startWorker(),
			remember("film", "films", "Fc One (2001) {tmdb-9}.mkv"),
			expectTitles(film("Fc One", 2001, "", "9", "")),
			scanNow(),
			expectSameTitle("film", "films", "Fc Two (2001) {tmdb-9}.mkv"),
			expectTitles(film("Fc One", 2001, "", "9", "")),
			rename("films", "Fc One (2001) {tmdb-9}.mkv", "Fc Named (2001) {tmdb-9}.mkv"),
			rename("films", "Fc Two (2001) {tmdb-9}.mkv", "Fc Named (2001) {tmdb-9}.720p.mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fc Named (2001) {tmdb-9}.mkv"),
			expectSameTitle("film", "films", "Fc Named (2001) {tmdb-9}.720p.mkv"),
			expectTitles(film("Fc Named", 2001, "", "9", "")),
			expectNoLine(splitLine),
		}},
		{"two versions with different names grouped by one identifier, moved keeping their names: nothing splits", []op{
			put("films", "Fc One (2001) {tmdb-9}.mkv", content("fc-a", 4096)),
			put("films", "Fc Two (2001) {tmdb-9}.mkv", content("fc-b", 4096)),
			startWorker(),
			remember("film", "films", "Fc One (2001) {tmdb-9}.mkv"),
			rename("films", "Fc One (2001) {tmdb-9}.mkv", "Fc One (2001)/Fc One (2001) {tmdb-9}.mkv"),
			rename("films", "Fc Two (2001) {tmdb-9}.mkv", "Fc Two (2001)/Fc Two (2001) {tmdb-9}.mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fc One (2001)/Fc One (2001) {tmdb-9}.mkv"),
			expectSameTitle("film", "films", "Fc Two (2001)/Fc Two (2001) {tmdb-9}.mkv"),
			expectVersionsOf("film", 2),
			expectTitles(film("Fc One", 2001, "", "9", "")),
			expectNoLine(splitLine),
		}},
		{"one of two identical copies labelled: identical bytes are never parted", []op{
			put("films", "Fd Film (2001).mkv", content("fd", 4096)),
			put("films", "Fd.Film.2001.720p.mkv", content("fd", 4096)),
			put("films", "Fd Other (2001).mkv", content("fd-other", 4096)),
			startWorker(),
			remember("film", "films", "Fd Film (2001).mkv"),
			rename("films", "Fd.Film.2001.720p.mkv", "Fd Film (2001) - Director's Cut.mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fd Film (2001).mkv"),
			expectSameTitle("film", "films", "Fd Film (2001) - Director's Cut.mkv"),
			expectNoLine(splitLine),
			expectTitles(film("Fd Film", 2001, "", "", ""), film("Fd Other", 2001, "", "", "")),
		}},
		{"both identical copies labelled alike beside another version: they leave together", []op{
			put("films", "Fe2 Film (2001)/Fe2 Film (2001).mkv", content("fe2", 4096)),
			put("films", "Fe2 Film (2001)/Fe2.Film.2001.720p.mkv", content("fe2", 4096)),
			put("films", "Fe2 Film (2001)/Fe2 Film (2001) 1080p.mkv", content("fe2-other", 4096)),
			startWorker(),
			remember("film", "films", "Fe2 Film (2001)/Fe2 Film (2001).mkv"),
			remember("other", "films", "Fe2 Film (2001)/Fe2 Film (2001) 1080p.mkv"),
			rename("films", "Fe2 Film (2001)/Fe2 Film (2001).mkv", "Fe2 Film (2001)/Fe2 Film (2001) - Extended.mkv"),
			rename("films", "Fe2 Film (2001)/Fe2.Film.2001.720p.mkv", "Fe2 Film (2001)/Fe2.Film.2001.Extended.720p.mkv"),
			scanNow(),
			remember("ext", "films", "Fe2 Film (2001)/Fe2 Film (2001) - Extended.mkv"),
			expectSameTitle("ext", "films", "Fe2 Film (2001)/Fe2.Film.2001.Extended.720p.mkv"),
			expectNotSameTitle("ext", "films", "Fe2 Film (2001)/Fe2 Film (2001) 1080p.mkv"),
			expectSameTitle("other", "films", "Fe2 Film (2001)/Fe2 Film (2001) 1080p.mkv"),
			expectLines(
				"Split Fe2 Film (2001)/Fe2 Film (2001) - Extended.mkv in location films from title {film}: it now reads as title {ext}.",
				"Split Fe2 Film (2001)/Fe2.Film.2001.Extended.720p.mkv in location films from title {film}: it now reads as title {ext}.",
			),
			expectTitles(film("Fe2 Film", 2001, "", "", ""), film("Fe2 Film", 2001, "Extended", "", "")),
		}},
		{"one version replaced in place, the other renamed to another film: the title keeps its ID", []op{
			put("films", "Fe Film (2001)/Fe Film (2001).mkv", content("fe-a", 4096)),
			put("films", "Fe Film (2001)/Fe.Film.2001.720p.mkv", content("fe-b", 4096)),
			startWorker(),
			remember("film", "films", "Fe Film (2001)/Fe Film (2001).mkv"),
			put("films", "Fe Film (2001)/Fe Film (2001).mkv", content("fe-c", 4096)),
			rename("films", "Fe Film (2001)/Fe.Film.2001.720p.mkv", "Fe Film (2001)/Fe Other (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Fe Film (2001)/Fe Film (2001).mkv"),
			expectTitles(film("Fe Film", 2001, "", "", ""), film("Fe Other", 2001, "", "", "")),
		}},
		{"two new files reading one episode of an undated show are versions of it", []op{
			put("films", "Un Show/Season 01/Un Show - S01E01 - One.mkv", content("un-a", 4096)),
			put("films", "Un Show/Season 01/Un Show - S01E01 - One 720p.mkv", content("un-b", 4096)),
			startWorker(),
			remember("episode", "films", "Un Show/Season 01/Un Show - S01E01 - One.mkv"),
			expectTitles(episode("Un Show", -1, 1, 1, 1, "", "One")),
			expectVersionsOf("episode", 2),
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runSteps(t, newFilmsAndShelfOn(t, "disk"), row.steps...)
		})
	}
}

// TestRenumberedEpisodesKeepTheirOwnHistory runs the review's renumbering
// cases. Renaming never joins two episodes of different content: a duplicate
// stays listed, with its own title, and the report names it while both are
// listed.
func TestRenumberedEpisodesKeepTheirOwnHistory(t *testing.T) {
	const (
		second   = "Re Show (2009)/Season 01/Re Show (2009) - S01E02 - Second.mkv"
		third    = "Re Show (2009)/Season 01/Re Show (2009) - S01E03 - Third.mkv"
		thirdNew = "Re Show (2009)/Season 01/Re Show (2009) - S01E03 - Second.mkv"
		fourth   = "Re Show (2009)/Season 01/Re Show (2009) - S01E04 - Third.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", second, content("re-second", 4096)),
		put("films", third, content("re-third", 4096)),
		startWorker(),
		remember("second", "films", second),
		remember("third", "films", third),
		rename("films", second, thirdNew),
		scanNow(),
		expectSameTitle("second", "films", thirdNew),
		expectSameTitle("third", "films", third),
		expectDuplicateLine("Re Show", 1, 3, thirdNew, third),
		expectTitles(episode("Re Show", 2009, 1, 3, 3, "", "Second"), episode("Re Show", 2009, 1, 3, 3, "", "Third")),
		rename("films", third, fourth),
		scanNow(),
		expectSameTitle("second", "films", thirdNew),
		expectSameTitle("third", "films", fourth),
		expectNoLine(regexp.MustCompile(`^Re Show has two listed episodes`)),
		expectTitles(episode("Re Show", 2009, 1, 3, 3, "", "Second"), episode("Re Show", 2009, 1, 4, 4, "", "Third")),
	)
}

// TestAWorseDuplicateArrivingLaterAttachesToTheListedEpisode reaches two listed
// episodes of one number by renumbering, removes one, and checks that a better
// version of the other attaches to it while the removed one stays hidden.
func TestAWorseDuplicateArrivingLaterAttachesToTheListedEpisode(t *testing.T) {
	const (
		alpha          = "Re Two (2009)/Season 01/Re Two (2009) - S01E03 - Alpha.mkv"
		beta           = "Re Two (2009)/Season 01/Re Two (2009) - S01E04 - Beta.mkv"
		betaRenumbered = "Re Two (2009)/Season 01/Re Two (2009) - S01E03 - Beta.mkv"
		better         = "Re Two (2009)/Season 01/Re Two (2009) - S01E03 - Better.mkv"
	)
	noDuplicate := regexp.MustCompile(`^Re Two has two listed episodes`)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", alpha, content("re2-alpha", 4096)),
		put("films", beta, content("re2-beta", 4096)),
		startWorker(),
		remember("alpha", "films", alpha),
		remember("beta", "films", beta),
		expectTitles(episode("Re Two", 2009, 1, 3, 3, "", "Alpha"), episode("Re Two", 2009, 1, 4, 4, "", "Beta")),
		rename("films", beta, betaRenumbered),
		scanNow(),
		expectDuplicateLine("Re Two", 1, 3, betaRenumbered, alpha),
		expectTitles(episode("Re Two", 2009, 1, 3, 3, "", "Alpha"), episode("Re Two", 2009, 1, 3, 3, "", "Beta")),
		remove("films", betaRenumbered),
		scanNow(),
		expectTitleState("beta", true),
		expectNoLine(noDuplicate),
		put("films", better, content("re2-better", 4096)),
		scanNow(),
		expectSameTitle("alpha", "films", better),
		expectTitleState("beta", true),
		expectNoLine(noDuplicate),
	)
}

// TestAnEpisodeRenamedOutOfAnotherIsANewEpisodeAndNeverJoinsIt starts with two
// versions of one episode, which are one title, and renames one of them to the
// number of a listed episode. The renamed file is a new episode, and the listed
// one is untouched.
func TestAnEpisodeRenamedOutOfAnotherIsANewEpisodeAndNeverJoinsIt(t *testing.T) {
	const (
		versionOne = "Re Three (2009)/Season 01/Re Three (2009) - S01E02 - One.mkv"
		versionTwo = "Re Three (2009)/Season 01/Re Three (2009) - S01E02 - Two.mkv"
		movedOne   = "Re Three (2009)/Season 01/Re Three (2009) - S01E03 - One.mkv"
		third      = "Re Three (2009)/Season 01/Re Three (2009) - S01E03 - Three.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", versionOne, content("re3-a", 4096)),
		put("films", versionTwo, content("re3-b", 4096)),
		put("films", third, content("re3-c", 4096)),
		startWorker(),
		remember("e2", "films", versionOne),
		remember("e3", "films", third),
		expectTitles(episode("Re Three", 2009, 1, 2, 2, "", "One"), episode("Re Three", 2009, 1, 3, 3, "", "Three")),
		expectVersionsOf("e2", 2),
		rename("films", versionOne, movedOne),
		scanNow(),
		expectSameTitle("e3", "films", third),
		expectSameTitle("e2", "films", versionTwo),
		expectNotSameTitle("e2", "films", movedOne),
		expectNotSameTitle("e3", "films", movedOne),
		expectDuplicateLine("Re Three", 1, 3, movedOne, third),
	)
}

// TestAShowMovedToARenamedFolderInTwoHalvesEndsAsOneShowUnderTheOlderID moves a
// show's two episodes to a renamed folder, one at a time, with a scan between.
func TestAShowMovedToARenamedFolderInTwoHalvesEndsAsOneShowUnderTheOlderID(t *testing.T) {
	const (
		oldOne = "Half Show (2009)/Season 01/Half Show (2009) - S01E01 - One.mkv"
		oldTwo = "Half Show (2009)/Season 01/Half Show (2009) - S01E02 - Two.mkv"
		newOne = "Renamed Half (2009)/Season 01/Renamed Half (2009) - S01E01 - One.mkv"
		newTwo = "Renamed Half (2009)/Season 01/Renamed Half (2009) - S01E02 - Two.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", oldOne, content("hh-one", 4096)),
		put("films", oldTwo, content("hh-two", 4096)),
		startWorker(),
		rememberShow("show", "films", oldOne),
		rename("films", oldOne, newOne),
		scanNow(),
		rename("films", oldTwo, newTwo),
		scanNow(),
		expectShowOf("show", "films", newOne),
		expectShowOf("show", "films", newTwo),
		expectTitles(episode("Renamed Half", 2009, 1, 1, 1, "", "One"), episode("Renamed Half", 2009, 1, 2, 2, "", "Two")),
	)
}

// TestAShowRenamedIntoAnotherShowJoinsIt checks that a show whose files are renamed
// to another show's name joins it under the older, the one a scan created first.
// Two episodes with the same numbers in the joined show stay two, and the report names them.
func TestAShowRenamedIntoAnotherShowJoinsIt(t *testing.T) {
	const (
		alphaOne = "Sj Alpha (2009)/Season 01/Sj Alpha (2009) - S01E01 - One.mkv"
		betaOne  = "Sj Beta (2009)/Season 01/Sj Beta (2009) - S01E01 - Other.mkv"
		joined   = "Sj Alpha (2009)/Season 01/Sj Alpha (2009) - S01E01 - Other.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", alphaOne, content("sj-a", 4096)),
		startWorker(),
		rememberShow("alpha", "films", alphaOne),
		put("films", betaOne, content("sj-b", 4096)),
		scanNow(),
		rememberShow("beta", "films", betaOne),
		expectTitles(episode("Sj Alpha", 2009, 1, 1, 1, "", "One"), episode("Sj Beta", 2009, 1, 1, 1, "", "Other")),
		rename("films", betaOne, joined),
		scanNow(),
		expectLines("Titles {alpha} and {beta} are one show: {beta} is joined into {alpha}."),
		expectMerged("beta", "alpha"),
		expectTitles(episode("Sj Alpha", 2009, 1, 1, 1, "", "One"), episode("Sj Alpha", 2009, 1, 1, 1, "", "Other")),
		expectDuplicateLine("Sj Alpha", 1, 1, alphaOne, joined),
	)
}

// TestAShowKeepsItsIDAcrossFolderRenames checks that a show keeps its ID when its
// folder is renamed, and that a later episode in the new folder joins it.
func TestAShowKeepsItsIDAcrossFolderRenames(t *testing.T) {
	const (
		oldOne = "Sf Show (2009)/Season 01/Sf Show (2009) - S01E01 - One.mkv"
		newOne = "Sf Renamed (2009)/Season 01/Sf Renamed (2009) - S01E01 - One.mkv"
		newTwo = "Sf Renamed (2009)/Season 01/Sf Renamed (2009) - S01E02 - Two.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", oldOne, content("sf-one", 4096)),
		startWorker(),
		rememberShow("show", "films", oldOne),
		rename("films", oldOne, newOne),
		scanNow(),
		expectShowOf("show", "films", newOne),
		put("films", newTwo, content("sf-two", 4096)),
		scanNow(),
		expectShowOf("show", "films", newTwo),
		expectTitles(episode("Sf Renamed", 2009, 1, 1, 1, "", "One"), episode("Sf Renamed", 2009, 1, 2, 2, "", "Two")),
	)
}

// TestAMisfiledEpisodeMovesOrSplitsWithItsShowFolder checks where a show comes
// from: the folder above the season folder. A misfiled episode moved into its
// show moves as one file; a version moved out of a stays version splits off.
func TestAMisfiledEpisodeMovesOrSplitsWithItsShowFolder(t *testing.T) {
	const (
		first    = "Mf Show (2009)/Season 01/Mf Show (2009) - S01E01 - One.mkv"
		misfiled = "Mf Other (2009)/Season 01/Mf Show (2009) - S01E02 - Misfiled.mkv"
		moved    = "Mf Show (2009)/Season 01/Mf Show (2009) - S01E02 - Misfiled.mkv"
		second   = "Mf Other (2009)/Season 01/Mf Show (2009) - S01E02 - Misfiled.720p.mkv"
	)
	t.Run("one file moves into its show", func(t *testing.T) {
		runSteps(t, newFilmsAndShelfOn(t, "disk"),
			put("films", first, content("mf-one", 4096)),
			startWorker(),
			rememberShow("show", "films", first),
			put("films", misfiled, content("mf-two", 4096)),
			scanNow(),
			remember("episode", "films", misfiled),
			expectTitles(episode("Mf Show", 2009, 1, 1, 1, "", "One"), episode("Mf Other", 2009, 1, 2, 2, "", "Misfiled")),
			rename("films", misfiled, moved),
			scanNow(),
			expectSameTitle("episode", "films", moved),
			expectShowOf("show", "films", moved),
			expectTitles(episode("Mf Show", 2009, 1, 1, 1, "", "One"), episode("Mf Show", 2009, 1, 2, 2, "", "Misfiled")),
		)
	})
	t.Run("a version moved into its show splits off while another version stays", func(t *testing.T) {
		runSteps(t, newFilmsAndShelfOn(t, "disk"),
			put("films", first, content("mf-one", 4096)),
			put("films", misfiled, content("mf-two", 4096)),
			put("films", second, content("mf-three", 4096)),
			startWorker(),
			rememberShow("show", "films", first),
			remember("episode", "films", misfiled),
			expectVersionsOf("episode", 2),
			rename("films", misfiled, moved),
			scanNow(),
			remember("split", "films", moved),
			expectSameTitle("episode", "films", second),
			expectNotSameTitle("episode", "films", moved),
			expectShowOf("show", "films", moved),
			expectLines("Split "+moved+" in location films from title {episode}: it now reads as title {split}."),
			expectTitles(
				episode("Mf Show", 2009, 1, 1, 1, "", "One"),
				episode("Mf Show", 2009, 1, 2, 2, "", "Misfiled"),
				episode("Mf Other", 2009, 1, 2, 2, "", "Misfiled"),
			),
		)
	})
}
