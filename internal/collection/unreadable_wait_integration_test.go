//go:build integration

package collection_test

import "testing"

// A file that could not be read may be the missing file of the same size, moved.
// It is waited for at every later scan, not only the scan that saw it unread.
// Once it can be read again, its bytes give the row and its title back.

// expectFilmsApart checks that the first film still owns its version named as
// the other film, that the real film of that name stays a separate title, and
// that neither has been renamed or joined.
func expectFilmsApart(filmNames ...string) []op {
	return []op{
		expectSameTitle("alpha", "shelf", betaAsAlpha),
		expectSameTitle("beta", "shelf", realBeta),
		expectNotSameTitle("alpha", "shelf", realBeta),
		expectFilmNames(filmNames...),
		expectNoLine(joinedOrSplitLine),
	}
}

func TestAMissingFileOfAnUnreadableSizeIsWaitedForUntilItIsRead(t *testing.T) {
	filmNames := []string{"Alpha|2001|", "Beta|2001|", "First|2001|", "Second|2001|", "Third|2001|", "Fourth|2001|", "Fifth|2001|"}
	all := steps(
		[]op{
			put("films", alphaFile, content(alphaContent, 4096)),
			put("films", "First (2001).mkv", content("kn-first", 4096)),
			put("films", "Second (2001).mkv", content("kn-second", 4096)),
			put("films", "Third (2001).mkv", content("kn-third", 4096)),
			put("films", "Fourth (2001).mkv", content("kn-fourth", 4096)),
			put("films", "Fifth (2001).mkv", content("kn-fifth", 4096)),
			put("shelf", realBeta, content("kn-beta", 4096)),
			put("shelf", alphaVersion, content("kn-version", 4096)),
			startWorker(),
			remember("alpha", "films", alphaFile),
			remember("beta", "shelf", realBeta),
			rename("shelf", alphaVersion, betaAsAlpha),
			rename("films", alphaFile, movedAlpha),
			unreadable("films", movedAlpha),
			scanNow(),
		},
		expectFilmsApart(filmNames...),
		[]op{expectLinePattern(waitingForFilms), scanNow()},
		expectFilmsApart(filmNames...),
		[]op{expectLinePattern(waitingForFilms), readable("films", movedAlpha), scanNow(), expectSameTitle("alpha", "films", movedAlpha)},
		expectFilmsApart(filmNames...),
		[]op{expectNoLine(waitingForFilms)},
	)
	runSteps(t, newFilmsAndShelfOn(t, "disk"), all...)
}
