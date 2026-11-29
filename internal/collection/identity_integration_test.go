//go:build integration

package collection_test

import (
	"regexp"
	"testing"
)

var (
	hiddenLine = regexp.MustCompile(`^Hidden `)
	heldLine   = regexp.MustCompile(`^Held `)
)

// newFilmsAndShelf declares a films location on disk and a shelf of object
// storage, for the rows that move a file between them.
func newFilmsAndShelf(t *testing.T) *rig {
	t.Helper()
	deploy := newRig(t)
	deploy.disk("films")
	deploy.objects("shelf", "garage")
	return deploy
}

// identityRow is one scenario of how a file's identity follows it.
type identityRow struct {
	name  string
	steps []op
}

// TestAFileChangedOnItsWayKeepsItsTitleAndRow runs each way a file can change
// without its bytes changing, and checks that it keeps its title.
func TestAFileChangedOnItsWayKeepsItsTitleAndRow(t *testing.T) {
	rows := []identityRow{
		{"renamed with the same bytes", []op{
			put("films", "Id Film (2001).mkv", content("id-film", 4096)),
			put("films", "Id Other (2001).mkv", content("id-other", 4096)),
			startWorker(),
			remember("film", "films", "Id Film (2001).mkv"),
			rename("films", "Id Film (2001).mkv", "Id Renamed (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Id Renamed (2001).mkv"),
			expectTitles(film("Id Renamed", 2001, "", "", ""), film("Id Other", 2001, "", "", "")),
			expectNoLine(hiddenLine),
		}},
		{"touched, same bytes and a new version token: one row, none added", []op{
			put("films", "Id Touch (2001).mkv", content("touch", 4096)),
			put("films", "Id Second (2001).mkv", content("second", 4096)),
			startWorker(),
			remember("film", "films", "Id Touch (2001).mkv"),
			put("films", "Id Touch (2001).mkv", content("touch", 4096)),
			scanNow(),
			expectSameTitle("film", "films", "Id Touch (2001).mkv"),
			expectFiles("present", 2),
		}},
		{"moved within its location, into a folder", []op{
			put("films", "Id Moved (2001).mkv", content("moved", 4096)),
			put("films", "Id Stays (2001).mkv", content("stays", 4096)),
			startWorker(),
			remember("film", "films", "Id Moved (2001).mkv"),
			rename("films", "Id Moved (2001).mkv", "Id Moved (2001)/Id Moved (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Id Moved (2001)/Id Moved (2001).mkv"),
			expectTitles(film("Id Moved", 2001, "", "", ""), film("Id Stays", 2001, "", "", "")),
		}},
		{"moved from disk to object storage, and back", []op{
			put("films", "Id Trip (2001).mkv", content("trip", 4096)),
			put("films", "Id Stay (2001).mkv", content("stay", 4096)),
			startWorker(),
			remember("film", "films", "Id Trip (2001).mkv"),
			copyTo("films", "Id Trip (2001).mkv", "shelf", "Id Trip (2001).mkv"),
			remove("films", "Id Trip (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "shelf", "Id Trip (2001).mkv"),
			copyTo("shelf", "Id Trip (2001).mkv", "films", "Id Trip (2001).mkv"),
			remove("shelf", "Id Trip (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "films", "Id Trip (2001).mkv"),
			expectTitles(film("Id Trip", 2001, "", "", ""), film("Id Stay", 2001, "", "", "")),
		}},
		{"replaced at its key, its name keeping the year: the same title with new content", []op{
			put("films", "Id Repl (2001).mkv", content("repl-a", 4096)),
			put("films", "Id Repl Other (2001).mkv", content("repl-other", 4096)),
			startWorker(),
			remember("film", "films", "Id Repl (2001).mkv"),
			put("films", "Id Repl (2001).mkv", content("repl-b", 4096)),
			scanNow(),
			expectSameTitle("film", "films", "Id Repl (2001).mkv"),
			expectTitles(film("Id Repl", 2001, "", "", ""), film("Id Repl Other", 2001, "", "", "")),
		}},
		{"re-encoded and renamed, its name keeping the year: the same title", []op{
			put("films", "Id Enc (2001).mkv", content("enc-a", 4096)),
			put("films", "Id Enc Other (2001).mkv", content("enc-other", 4096)),
			startWorker(),
			remember("film", "films", "Id Enc (2001).mkv"),
			remove("films", "Id Enc (2001).mkv"),
			put("films", "Id Enc.2001.720p.mkv", content("enc-b", 4096)),
			scanNow(),
			expectSameTitle("film", "films", "Id Enc.2001.720p.mkv"),
			expectTitles(film("Id Enc", 2001, "", "", ""), film("Id Enc Other", 2001, "", "", "")),
		}},
		{"hidden, then found again: the same title, listed again", []op{
			put("films", "Id Back (2001).mkv", content("back", 4096)),
			put("films", "Id One (2001).mkv", content("back-one", 4096)),
			put("films", "Id Two (2001).mkv", content("back-two", 4096)),
			startWorker(),
			remember("film", "films", "Id Back (2001).mkv"),
			remove("films", "Id Back (2001).mkv"),
			scanNow(),
			expectTitleState("film", true),
			put("films", "Id Back (2001).mkv", content("back", 4096)),
			scanNow(),
			expectTitleState("film", false),
			expectSameTitle("film", "films", "Id Back (2001).mkv"),
			expectLines("1 hidden titles are listed again."),
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runSteps(t, newFilmsAndShelf(t), row.steps...)
		})
	}
}

// TestACopyKeepsItsTitleAndItsOriginalIsHiddenAsCovered checks the copy cases:
// the copy keeps the title while both exist, and the original is hidden as
// covered once it is removed. The last row moves a location out of the
// configuration after its files are copied elsewhere.
func TestACopyKeepsItsTitleAndItsOriginalIsHiddenAsCovered(t *testing.T) {
	rows := []identityRow{
		{"copied, the original kept, then removed later", []op{
			put("films", "Cp Film (2001).mkv", content("cp", 4096)),
			put("films", "Cp Other (2001).mkv", content("cp-other", 4096)),
			startWorker(),
			remember("film", "films", "Cp Film (2001).mkv"),
			copyTo("films", "Cp Film (2001).mkv", "shelf", "Cp Film (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "shelf", "Cp Film (2001).mkv"),
			expectFiles("present", 3),
			remove("films", "Cp Film (2001).mkv"),
			scanNow(),
			expectSameTitle("film", "shelf", "Cp Film (2001).mkv"),
			expectLines("Covered Cp Film (2001).mkv in location films: its bytes are in another location; hidden."),
			expectNoLine(heldLine),
		}},
		{"a location taken out of the configuration, its files copied to a declared place", []op{
			put("films", "Ud Film (2001).mkv", content("ud", 4096)),
			put("films", "Ud Other (2001).mkv", content("ud-other", 4096)),
			startWorker(),
			remember("film", "films", "Ud Film (2001).mkv"),
			copyTo("films", "Ud Film (2001).mkv", "shelf", "Ud Film (2001).mkv"),
			scanNow(),
			undeclare("films"),
			expectSameTitle("film", "shelf", "Ud Film (2001).mkv"),
			expectLines("Covered Ud Film (2001).mkv in location films: its bytes are in another location; hidden."),
			expectTitles(film("Ud Film", 2001, "", "", "")),
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			runSteps(t, newFilmsAndShelf(t), row.steps...)
		})
	}
}

// TestAHiddenRowAndAPresentRowOfOneKeyKeepTheirOwnTitles puts a second file at the
// key of a hidden one, which is not its title, then the hidden file's bytes back
// there. The hidden row is restored by its bytes; the present row, now missing,
// is decided by the rule for missing files, and hides.
func TestAHiddenRowAndAPresentRowOfOneKeyKeepTheirOwnTitles(t *testing.T) {
	const key = "Hk Film.mkv"
	runSteps(t, newFilmsAndShelf(t),
		put("films", key, content("hk-a", 4096)),
		put("films", "Hk Other (2001).mkv", content("hk-other", 4096)),
		startWorker(),
		remember("a", "films", key),
		remove("films", key),
		scanNow(),
		expectTitleState("a", true),
		put("films", key, content("hk-b", 4096)),
		scanNow(),
		remember("b", "films", key),
		expectNotSameTitle("a", "films", key),
		put("films", key, content("hk-a", 4096)),
		scanNow(),
		expectSameTitle("a", "films", key),
		expectTitleState("a", false),
		expectTitleState("b", true),
	)
}

// TestACopyInALocationThatDoesNotAnswerCoversNothing copies a film to a disk
// location, which then stops answering, and removes the original. The copy covers
// nothing: the original is missing and uncovered, and is hidden by the count rule.
func TestACopyInALocationThatDoesNotAnswerCoversNothing(t *testing.T) {
	runSteps(t, newFilmsAndShelf(t),
		declareDisk("gone"),
		put("films", "Cg Film (2001).mkv", content("cg", 4096)),
		put("films", "Cg Other (2001).mkv", content("cg-other", 4096)),
		startWorker(),
		remember("film", "films", "Cg Film (2001).mkv"),
		copyTo("films", "Cg Film (2001).mkv", "gone", "Cg Film (2001).mkv"),
		scanNow(),
		unmount("gone"),
		remove("films", "Cg Film (2001).mkv"),
		scanNow(),
		expectLines("Location gone did not answer, so nothing in it changed: it does not exist."),
		expectNoLine(regexp.MustCompile(`^Covered Cg Film`)),
		expectTitleState("film", true),
	)
}
