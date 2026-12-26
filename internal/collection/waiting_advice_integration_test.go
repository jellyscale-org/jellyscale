//go:build integration

package collection_test

import (
	"fmt"
	"regexp"
	"testing"
)

// The report suggests confirming files gone only where that would end their
// wait. For other waiting files it says what would.

const (
	endsWhenAnswers  = "This ends when the location answers again, or when it is taken out of the configuration."
	endsWhenReadable = "They could not be read. This ends when they can be: fix access to what is named above. Taking the location out of the configuration also ends it."
	endsWhenUnlinked = "They are behind a link, which is not followed. This ends when the files are there without the link, or when the location is taken out of the configuration."
	endsWhenGone     = "This ends when they are there again, when the location is taken out of the configuration, or: jellyscale scan request --config <file> --gone films."
	endsFixFirst     = "Fix what could not be read in location films first: a missing file may be there. Only then, to say they are gone: jellyscale scan request --config <file> --gone films."
	endsOtherFirst   = "A file that could not be read in location shelf may be one of them: fix that first. Only then, to say they are gone: jellyscale scan request --config <file> --gone films."
)

// waiting is the whole line for the files of the films location whose wait ends one way.
func waiting(files int, ending string) string {
	return fmt.Sprintf("Waiting for location films: %d files may still be there, so no title is renamed or joined on account of them, and a title with a copy elsewhere plays through it under its old name. %s", files, ending)
}

var (
	suggestsGone  = regexp.MustCompile(`--gone films`)
	anyWaiting    = regexp.MustCompile(`^Waiting for location films: `)
	confirmedSome = regexp.MustCompile(`^Confirmed gone: [1-9]`)
)

func TestALocationThatDoesNotAnswerIsNotSuggestedAsGone(t *testing.T) {
	onDiskFilms(t, steps(
		filmSet("films", "Wa", 3),
		[]op{
			startWorker(), unmount("films"), scanNow(),
			expectLines(waiting(3, endsWhenAnswers)),
			expectLineCount("Waiting for location films: ", 1),
			expectNoLine(suggestsGone),
			scanNow("films"),
			expectLines(waiting(3, endsWhenAnswers)),
			expectNoLine(confirmedSome),
		},
	)...)
}

func TestFilesInAnUnreadableFolderAreNotSuggestedAsGone(t *testing.T) {
	onDiskFilms(t, steps(
		[]op{
			put("films", "sub/Wb 01 (2001).mkv", content("wb-1", 2048)),
			put("films", "sub/Wb 02 (2001).mkv", content("wb-2", 2048)),
			put("films", "Wb 03 (2001).mkv", content("wb-3", 2048)),
			startWorker(), unreadableFolder("films", "sub"), scanNow(),
			expectLines(waiting(2, endsWhenReadable)),
			expectLineCount("Waiting for location films: ", 1),
			expectNoLine(suggestsGone),
			scanNow("films"),
			expectLines(waiting(2, endsWhenReadable)),
			expectNoLine(confirmedSome),
		},
	)...)
}

func TestAChangedFileThatCannotBeReadIsNotSuggestedAsGone(t *testing.T) {
	onDiskFilms(t, steps(
		filmSet("films", "Wc", 3),
		[]op{
			startWorker(),
			put("films", filmKey("Wc", 1), content("wc-changed", 4096)),
			unreadable("films", filmKey("Wc", 1)),
			scanWithoutReaders(),
			expectLines(waiting(1, endsWhenReadable)),
			expectNoLine(suggestsGone),
			scanWithoutReaders("films"),
			expectLines(waiting(1, endsWhenReadable)),
			expectNoLine(confirmedSome),
		},
	)...)
}

func TestAFileBehindASkippedLinkIsNotSuggestedAsGone(t *testing.T) {
	onDiskFilms(t, steps(
		filmSet("films", "Wd", 3),
		[]op{
			startWorker(),
			remove("films", filmKey("Wd", 1)),
			link("films", filmKey("Wd", 1), filmKey("Wd", 2)),
			scanNow(),
			expectLines(waiting(1, endsWhenUnlinked)),
			expectNoLine(suggestsGone),
			scanNow("films"),
			expectLines(waiting(1, endsWhenUnlinked)),
			expectNoLine(confirmedSome),
		},
	)...)
}

func TestMissingFilesThatConfirmingEndsAreSuggestedAsGoneAndEndWhenConfirmed(t *testing.T) {
	onDiskFilms(t, steps(
		filmSet("films", "We", 3),
		[]op{startWorker()},
		removeFilms("films", "We", 1, 2),
		[]op{
			scanNow(),
			expectLines(waiting(2, endsWhenGone)),
			expectLineCount("Waiting for location films: ", 1),
			expectLinePattern(regexp.MustCompile(`^2 of 3 files of location films are not found .* To say they are gone: jellyscale scan request --config <file> --gone films\.$`)),
			scanNow("films"),
			expectLines("Confirmed gone: 2 files of location films are hidden."),
			expectNoLine(anyWaiting),
		},
	)...)
}

func TestWithSomethingUnreadableTheReportSaysToFixItBeforeConfirming(t *testing.T) {
	onDiskFilms(t, steps(
		// Three of the five go, more than half, so they are held.
		filmSet("films", "Wf", 3),
		[]op{
			put("films", "sub/Wg 01 (2001).mkv", content("wg-1", 2048)),
			put("films", "sub/Wg 02 (2001).mkv", content("wg-2", 2048)),
			startWorker(),
		},
		removeFilms("films", "Wf", 1, 3),
		[]op{
			unreadableFolder("films", "sub"),
			scanNow(),
			expectLines(waiting(3, endsFixFirst), waiting(2, endsWhenReadable)),
			expectLineCount("Waiting for location films: ", 2),
			// The summary counts only what confirming would hide.
			expectLinePattern(regexp.MustCompile(`^3 of \d+ files of location films are not found .*Fix what could not be read in location films first.*Only then, to say they are gone: .* --gone films\.$`)),
			scanNow("films"),
			expectLines("Confirmed gone: 3 files of location films are hidden.", waiting(2, endsWhenReadable)),
			expectLineCount("Waiting for location films: ", 1),
			expectNoLine(suggestsGone),
		},
	)...)
}

func TestAnUnreadVideoOfTheSameSizeElsewhereIsToBeFixedBeforeConfirming(t *testing.T) {
	runSteps(t, newRig(t), steps(
		[]op{declareDisk("films"), declareDisk("shelf")},
		filmSet("films", "Wh", 3),
		[]op{
			put("shelf", "Wi (2001).mkv", content("wi-other-size", 4096)),
			startWorker(),
			remove("films", filmKey("Wh", 1)),
			put("shelf", "Wj (2001).mkv", content("wj-unread", 2048)),
			unreadable("shelf", "Wj (2001).mkv"),
			scanNow(),
			expectLines(waiting(1, endsOtherFirst)),
			expectLineCount("Waiting for location films: ", 1),
		},
	)...)
}

func TestWithSomethingUnreadHereAndElsewhereBothAreNamed(t *testing.T) {
	runSteps(t, newRig(t), steps(
		[]op{declareDisk("films"), declareDisk("shelf")},
		filmSet("films", "Wk", 3),
		[]op{
			put("shelf", "Wl (2001).mkv", content("wl-other-size", 4096)),
			startWorker(),
			remove("films", filmKey("Wk", 1)),
			put("films", "Wm (2001).mkv", content("wm-unread", 8192)),
			unreadable("films", "Wm (2001).mkv"),
			put("shelf", "Wn (2001).mkv", content("wn-unread", 2048)),
			unreadable("shelf", "Wn (2001).mkv"),
			scanNow(),
			expectLinePattern(regexp.MustCompile(`^Waiting for location films: 1 files may still be there.*location films.*Only then, to say they are gone: .* --gone films\.$`)),
			expectLinePattern(regexp.MustCompile(`^Waiting for location films: 1 files may still be there.*location shelf.*Only then, to say they are gone: .* --gone films\.$`)),
		},
	)...)
}
