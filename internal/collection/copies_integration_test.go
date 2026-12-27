//go:build integration

package collection_test

import (
	"fmt"
	"regexp"
	"testing"
)

// copyKeys copies the films of filmSet from index first to last to the shelf.
func copyKeys(prefix string, first, last int) []op {
	var steps []op
	for index := first; index <= last; index++ {
		key := filmKey(prefix, index)
		steps = append(steps, copyTo("films", key, "shelf", key))
	}
	return steps
}

// TestEveryFilmCopiedThenItsOriginalRemovedIsHiddenAsCovered copies every one of
// a hundred films to the shelf, removes the originals, and checks that each
// original is hidden as covered, nothing is held, and every title plays through its copy.
func TestEveryFilmCopiedThenItsOriginalRemovedIsHiddenAsCovered(t *testing.T) {
	steps := append(filmSet("films", "Cp", 100), copyKeys("Cp", 1, 100)...)
	steps = append(steps, startWorker(), expectTitles(titleSet("Cp", 100)...))
	steps = append(steps, removeFilms("films", "Cp", 1, 100)...)
	steps = append(steps,
		scanNow(),
		expectFiles("hidden", 100),
		expectFiles("held", 0),
		expectFiles("present", 100),
		expectLineCount("Covered ", 100),
		expectTitles(titleSet("Cp", 100)...),
	)
	onFilmsAndShelf(t, steps...)
}

// TestCopiesOfAFilmSetDecideHeldOrHidden copies some films of a hundred to the
// shelf, then removes all hundred originals. The uncopied films are hidden when
// at most half the set is missing, and held when more is.
func TestCopiesOfAFilmSetDecideHeldOrHidden(t *testing.T) {
	rows := []struct {
		copied, held, hidden int
	}{
		{copied: 60, held: 0, hidden: 100},
		{copied: 40, held: 60, hidden: 40},
	}
	for _, row := range rows {
		t.Run(fmt.Sprintf("%d of 100 copied", row.copied), func(t *testing.T) {
			steps := append(filmSet("films", "Cb", 100), copyKeys("Cb", 1, row.copied)...)
			steps = append(steps, startWorker())
			steps = append(steps, removeFilms("films", "Cb", 1, 100)...)
			steps = append(steps,
				scanNow(),
				expectFiles("held", row.held),
				expectFiles("hidden", row.hidden),
				expectListedFilms(row.copied+row.held),
			)
			onFilmsAndShelf(t, steps...)
		})
	}
}

// TestABlankOriginalCopiedAndDeletedIsHeldAndNoted checks that a blank file has no
// content identity, so its copy does not cover it: its original is held, and the
// report says it can be moved only by its name.
func TestABlankOriginalCopiedAndDeletedIsHeldAndNoted(t *testing.T) {
	onFilmsAndShelf(t,
		put("films", "Bl A (2001).mkv", blank(200<<10)),
		put("films", "Bl B (2001).mkv", content("bl-b", 4096)),
		put("films", "Bl C (2001).mkv", content("bl-c", 4096)),
		copyTo("films", "Bl A (2001).mkv", "shelf", "Bl A (2001).mkv"),
		startWorker(),
		expectLines("No content identity for Bl A (2001).mkv in location films: it is mostly blank. Copies of it in different places are not matched by content; give them the same identifier, or keep copies in the same location in the film's own folder (named with the film's name and year)."),
		remove("films", "Bl A (2001).mkv"),
		scanNow(),
		expectFiles("held", 1),
		expectNoLine(regexp.MustCompile(`^Covered Bl A`)),
		expectTitles(film("Bl A", 2001, "", "", ""), film("Bl A", 2001, "", "", ""), film("Bl B", 2001, "", "", ""), film("Bl C", 2001, "", "", "")),
	)
}

// onFilmsAndShelf runs steps against a rig with a films folder and a shelf of object storage.
func onFilmsAndShelf(t *testing.T, steps ...op) {
	t.Helper()
	runSteps(t, newFilmsAndShelfOn(t, "disk"), steps...)
}
