//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

// A file that can't be believed gone keeps its title as it is: another file of
// the title that reads another film neither renames it nor joins it with that
// film, at this scan or a later one.

var joinedOrSplitLine = regexp.MustCompile(`^(Split|Titles) `)

const (
	alphaFile    = "Alpha (2001) {tmdb-1}.mkv"
	alphaVersion = "x/Alpha (2001) {tmdb-1}.mkv"
	realBeta     = "Beta (2001).mkv"
	betaAsAlpha  = "x/Beta (2001) {tmdb-1}.mkv"
	movedAlpha   = "moved/Alpha (2001) {tmdb-1}.mkv"
	alphaContent = "kn-alpha"
)

// expectAlphaKept checks that the first film keeps its name and its second
// version, and that the real film of the other name, if there is one, stays
// its own.
func expectAlphaKept(withBeta bool) []op {
	want := []string{film("Alpha", 2001, "", "1", "")}
	checks := []op{expectSameTitle("alpha", "shelf", betaAsAlpha), expectNoLine(joinedOrSplitLine)}
	if withBeta {
		want = append(want, film("Beta", 2001, "", "", ""))
		checks = append(checks, expectSameTitle("beta", "shelf", realBeta))
	}
	return append(checks, expectTitles(want...))
}

// alphaWithASecondVersion lists the first film from films, attaches a version
// on the shelf with the same name and identifier, then renames that version to
// read as another film while keeping its identifier.
func alphaWithASecondVersion() []op {
	return []op{
		put("films", alphaFile, content(alphaContent, 4096)),
		startWorker(),
		remember("alpha", "films", alphaFile),
		put("shelf", alphaVersion, content("kn-version", 4096)),
		scanNow(),
		rename("shelf", alphaVersion, betaAsAlpha),
		scanNow(),
		expectSameTitle("alpha", "shelf", betaAsAlpha),
	}
}

func steps(groups ...[]op) []op {
	var all []op
	for _, group := range groups {
		all = append(all, group...)
	}
	return all
}

func TestAMissingFileThatMayStillBeThereKeepsItsTitlesName(t *testing.T) {
	rows := []identityRow{
		{"held in a location that answers empty, with the real film of the other name", steps(
			[]op{put("shelf", realBeta, content("kn-beta", 4096))},
			[]op{
				put("films", alphaFile, content(alphaContent, 4096)),
				startWorker(),
				remember("alpha", "films", alphaFile),
				remember("beta", "shelf", realBeta),
				put("shelf", alphaVersion, content("kn-version", 4096)),
				scanNow(),
				rename("shelf", alphaVersion, betaAsAlpha),
				scanNow(),
				unmount("films"), remount("films"),
				scanNow(),
				expectFiles("held", 1),
			},
			expectAlphaKept(true),
			[]op{scanNow()},
			expectAlphaKept(true),
			[]op{put("films", alphaFile, content(alphaContent, 4096)), scanNow(), expectSameTitle("alpha", "films", alphaFile)},
			expectAlphaKept(true),
		)},
		{"held in a location that answers empty, with no film of the other name", steps(
			alphaWithASecondVersion(),
			[]op{unmount("films"), remount("films"), scanNow(), expectFiles("held", 1)},
			expectAlphaKept(false),
			[]op{scanNow()},
			expectAlphaKept(false),
		)},
		{"held, and its only other file is renamed as another film meanwhile: no split takes that file", steps(
			alphaWithASecondVersion(),
			[]op{
				unmount("films"), remount("films"),
				scanNow(),
				rename("shelf", betaAsAlpha, "x/Gamma (2001).mkv"),
				scanNow(),
				expectSameTitle("alpha", "shelf", "x/Gamma (2001).mkv"),
				expectTitles(film("Alpha", 2001, "", "1", "")),
				expectNoLine(joinedOrSplitLine),
			},
		)},
		{"held already, in a location that then does not answer", steps(
			[]op{
				put("films", alphaFile, content(alphaContent, 4096)),
				startWorker(),
				remember("alpha", "films", alphaFile),
				unmount("films"), remount("films"),
				scanNow(),
				expectFiles("held", 1),
				unmount("films"),
				put("shelf", alphaVersion, content("kn-version", 4096)),
				scanNow(),
				rename("shelf", alphaVersion, betaAsAlpha),
				scanNow(),
			},
			expectAlphaKept(false),
		)},
		{"held, then back but not readable", steps(
			[]op{
				put("films", alphaFile, content(alphaContent, 4096)),
				startWorker(),
				remember("alpha", "films", alphaFile),
				unmount("films"), remount("films"),
				scanNow(),
				put("films", alphaFile, content(alphaContent, 4096)),
				unreadable("films", alphaFile),
				put("shelf", alphaVersion, content("kn-version", 4096)),
				scanNow(),
				rename("shelf", alphaVersion, betaAsAlpha),
				scanNow(),
			},
			expectAlphaKept(false),
		)},
		{"moved to where it can't be read", steps(
			[]op{
				put("films", "Kn One (2001).mkv", content("kn-one", 4096)),
				put("films", "Kn Two (2001).mkv", content("kn-two", 4096)),
			},
			alphaWithASecondVersion(),
			[]op{
				rename("films", alphaFile, movedAlpha),
				unreadable("films", movedAlpha),
				scanNow(),
				expectNoLine(joinedOrSplitLine),
				expectTitles(film("Alpha", 2001, "", "1", ""), film("Kn One", 2001, "", "", ""), film("Kn Two", 2001, "", "", "")),
				readable("films", movedAlpha),
				scanNow(),
				expectSameTitle("alpha", "films", movedAlpha),
				expectSameTitle("alpha", "shelf", betaAsAlpha),
			},
		)},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runSteps(t, newFilmsAndShelfOn(t, "disk"), row.steps...)
		})
	}
}
