//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// While a location may only be away (it does not answer, answers empty, or has
// lost more than half of its files, found elsewhere or not), no title is
// renamed or joined on account of the files missing from it. The change follows
// once the files are there again, the operator says they are gone, or the
// location is removed.

var waitingForFilms = regexp.MustCompile(`^Waiting for location films: .+ --gone films\.$`)

const (
	awayAlpha    = "Alpha (2001).mkv"
	awayBeta     = "Beta (2001).mkv"
	copiedAsBeta = "Beta (2001).720p.mkv"
)

// alphaAndTheRealBeta lists one film in films and another on the shelf.
func alphaAndTheRealBeta() []op {
	return []op{
		put("films", awayAlpha, content("aw-alpha", 4096)),
		put("shelf", awayBeta, content("aw-beta", 4096)),
		startWorker(),
		remember("alpha", "films", awayAlpha),
		remember("beta", "shelf", awayBeta),
	}
}

// expectWaiting checks that both films are as they were, the first playing
// through the copy under its old name, and that the operator is told.
func expectWaiting() []op {
	return []op{
		expectSameTitle("alpha", "shelf", copiedAsBeta),
		expectSameTitle("beta", "shelf", awayBeta),
		expectTitles(film("Alpha", 2001, "", "", ""), film("Beta", 2001, "", "", "")),
		expectNoLine(joinedOrSplitLine),
		expectLinePattern(waitingForFilms),
	}
}

// expectFollowed checks that the first film took its copy's name, stayed
// separate from the existing film of the same name and year (name and year
// alone never join two present films), and reported that they look alike.
func expectFollowed() []op {
	return []op{
		expectSameTitle("alpha", "shelf", copiedAsBeta),
		expectSameTitle("beta", "shelf", awayBeta),
		expectTitles(film("Beta", 2001, "", "", ""), film("Beta", 2001, "", "", "")),
		expectNoLine(joinedOrSplitLine),
		expectLinePattern(regexp.MustCompile(`^Two listed films look alike \(Beta, 2001\): `)),
		expectNoLine(waitingForFilms),
	}
}

// TestACopyNamedAsAnotherFilmJoinsNothingWhileItsOriginalMayOnlyBeAway empties
// a location after, or as, a copy of its film appears under another film's name.
func TestACopyNamedAsAnotherFilmJoinsNothingWhileItsOriginalMayOnlyBeAway(t *testing.T) {
	moveAway := []op{copyTo("films", awayAlpha, "shelf", copiedAsBeta), remove("films", awayAlpha), scanNow()}
	rows := []identityRow{
		{"the copy appears as the location empties, then the operator says it is gone", steps(
			alphaAndTheRealBeta(), moveAway, expectWaiting(),
			[]op{scanNow()}, expectWaiting(),
			[]op{scanNow("films"), expectLines("Confirmed gone: 1 files of location films are hidden.")}, expectFollowed(),
		)},
		{"the copy was listed first, then the location is removed", steps(
			alphaAndTheRealBeta(),
			[]op{copyTo("films", awayAlpha, "shelf", copiedAsBeta), scanNow(), remove("films", awayAlpha), scanNow()},
			expectWaiting(),
			[]op{scanNow()}, expectWaiting(),
			[]op{undeclare("films")}, expectFollowed(),
		)},
		{"the files come back", steps(
			alphaAndTheRealBeta(), moveAway,
			[]op{put("films", awayAlpha, content("aw-alpha", 4096)), scanNow()},
			[]op{
				expectSameTitle("alpha", "films", awayAlpha),
				expectSameTitle("alpha", "shelf", copiedAsBeta),
				expectSameTitle("beta", "shelf", awayBeta),
				expectNoLine(joinedOrSplitLine),
				expectNoLine(waitingForFilms),
			},
		)},
	}
	for _, kind := range []string{"disk", "garage"} {
		t.Run(kind, func(t *testing.T) {
			for _, row := range rows {
				t.Run(row.name, func(t *testing.T) {
					runSteps(t, newFilmsAndShelfOn(t, kind), row.steps...)
				})
			}
		})
	}
}

// TestALocationThatLostMostOfItsFilmsRenamesNoneUntilItIsBelieved moves two of
// a location's three films elsewhere under new names.
func TestALocationThatLostMostOfItsFilmsRenamesNoneUntilItIsBelieved(t *testing.T) {
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", "Mo One (2001).mkv", content("mo-one", 4096)),
		put("films", "Mo Two (2001).mkv", content("mo-two", 4096)),
		put("films", "Mo Three (2001).mkv", content("mo-three", 4096)),
		startWorker(),
		remember("one", "films", "Mo One (2001).mkv"),
		copyTo("films", "Mo One (2001).mkv", "shelf", "Mo First (2001).mkv"),
		copyTo("films", "Mo Two (2001).mkv", "shelf", "Mo Second (2001).mkv"),
		remove("films", "Mo One (2001).mkv"),
		remove("films", "Mo Two (2001).mkv"),
		scanNow(),
		scanNow(),
		expectSameTitle("one", "shelf", "Mo First (2001).mkv"),
		expectTitles(film("Mo One", 2001, "", "", ""), film("Mo Two", 2001, "", "", ""), film("Mo Three", 2001, "", "", "")),
		expectLinePattern(waitingForFilms),
		scanNow("films"),
		expectSameTitle("one", "shelf", "Mo First (2001).mkv"),
		expectTitles(film("Mo First", 2001, "", "", ""), film("Mo Second", 2001, "", "", ""), film("Mo Three", 2001, "", "", "")),
		expectNoLine(waitingForFilms),
	)
}

// TestAVersionThatLeftAnAwayLocationSplitsOffOnlyOnceItIsBelieved moves one of
// a film's two versions out of its location under a cut's name.
func TestAVersionThatLeftAnAwayLocationSplitsOffOnlyOnceItIsBelieved(t *testing.T) {
	const (
		original = "Vl Film (2001) {tmdb-2}.mkv"
		stays    = "Vl.Film.2001.720p {tmdb-2}.mkv"
		cut      = "Vl Film (2001) - Extended {tmdb-2}.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", original, content("vl-a", 4096)),
		put("shelf", stays, content("vl-b", 4096)),
		startWorker(),
		remember("film", "films", original),
		copyTo("films", original, "shelf", cut),
		remove("films", original),
		scanNow(),
		expectSameTitle("film", "shelf", cut),
		expectNoLine(joinedOrSplitLine),
		expectTitles(film("Vl Film", 2001, "", "2", "")),
		scanNow("films"),
		expectSameTitle("film", "shelf", stays),
		expectNotSameTitle("film", "shelf", cut),
		expectTitles(film("Vl Film", 2001, "", "2", ""), film("Vl Film", 2001, "Extended", "2", "")),
	)
}

// TestAShowWhoseFilesLeftAnAwayLocationIsNotRenamedOrJoined moves a show's only
// episode in a location under another show's name.
func TestAShowWhoseFilesLeftAnAwayLocationIsNotRenamedOrJoined(t *testing.T) {
	const (
		ours   = "Aw Show (2009)/Season 01/Aw Show (2009) - S01E01 - One.mkv"
		theirs = "Aw Other (2009)/Season 01/Aw Other (2009) - S01E05 - Five.mkv"
		moved  = "Aw Other (2009)/Season 01/Aw Other (2009) - S01E01 - One.mkv"
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"),
		put("films", ours, content("as-one", 4096)),
		startWorker(),
		rememberShow("show", "films", ours),
		// Listed later, so that the first show is the older and keeps a join.
		put("shelf", theirs, content("as-five", 4096)),
		scanNow(),
		copyTo("films", ours, "shelf", moved),
		remove("films", ours),
		scanNow(),
		scanNow(),
		expectShowOf("show", "shelf", moved),
		expectTitles(episode("Aw Show", 2009, 1, 1, 1, "", "One"), episode("Aw Other", 2009, 1, 5, 5, "", "Five")),
		expectNoLine(joinedOrSplitLine),
		scanNow("films"),
		expectShowOf("show", "shelf", moved),
		expectShowOf("show", "shelf", theirs),
		expectTitles(episode("Aw Other", 2009, 1, 1, 1, "", "One"), episode("Aw Other", 2009, 1, 5, 5, "", "Five")),
	)
}
