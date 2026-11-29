//go:build integration

package collection_test

import (
	"fmt"
	"regexp"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// filmKey is the key of the film at index in a set of films named prefix 01, 02, ...
func filmKey(prefix string, index int) string {
	return fmt.Sprintf("%s %02d (2001).mkv", prefix, index)
}

// filmSet puts count films, named prefix 01 to prefix count, into the location called name.
func filmSet(name, prefix string, count int) []op {
	var steps []op
	for index := 1; index <= count; index++ {
		key := filmKey(prefix, index)
		steps = append(steps, put(name, key, content(key, 2048)))
	}
	return steps
}

// titleSet reads the films of filmSet as the scan lists them.
func titleSet(prefix string, count int) []string {
	var films []string
	for index := 1; index <= count; index++ {
		films = append(films, film(fmt.Sprintf("%s %02d", prefix, index), 2001, "", "", ""))
	}
	return films
}

// removeFilms removes the films of filmSet from index first to last.
func removeFilms(name, prefix string, first, last int) []op {
	var steps []op
	for index := first; index <= last; index++ {
		steps = append(steps, remove(name, filmKey(prefix, index)))
	}
	return steps
}

// declareDisk declares a films location called name on disk.
func declareDisk(name string) op {
	return func(scene *scenario) { scene.deploy.disk(name) }
}

// onDiskFilms runs steps against a rig whose films location is a folder on disk.
func onDiskFilms(t *testing.T, steps ...op) {
	t.Helper()
	runSteps(t, newRig(t), append([]op{declareDisk("films")}, steps...)...)
}

// heldSummary is the report's line for files of the films location that are not found.
func heldSummary(held, total int) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`^%d of %d files of location films are not found in any location\. Nothing was hidden for being missing: they stay listed and are refused at Play\. To say they are gone: .+ --gone films\.$`, held, total))
}

// unanswered is the report's line for a location that does not answer.
const unanswered = "Location films did not answer, so nothing in it changed: it does not exist."

// TestAFilmMissingFromAPlaceThatAnswersIsHiddenAtTheScanThatFindsItGone checks
// that a film whose only file is gone from a place that answers leaves every
// list at that scan, and that the report names it.
func TestAFilmMissingFromAPlaceThatAnswersIsHiddenAtTheScanThatFindsItGone(t *testing.T) {
	onDiskFilms(t, append(filmSet("films", "Hd", 3),
		startWorker(),
		remember("one", "films", filmKey("Hd", 1)),
		remove("films", filmKey("Hd", 1)),
		scanNow(),
		expectTitleState("one", true),
		expectLines("Hidden Hd 01 (2001).mkv in location films, of title {one}."),
		expectTitles(titleSet("Hd", 3)[1:]...),
	)...)
}

// TestAPlaceThatDoesNotAnswerChangesNothing checks that a films location that
// does not answer changes no title, and that the report says so.
func TestAPlaceThatDoesNotAnswerChangesNothing(t *testing.T) {
	onDiskFilms(t, append(filmSet("films", "Na", 3),
		startWorker(),
		unmount("films"),
		scanNow(),
		expectLines(unanswered),
		expectFiles("present", 3),
		expectFiles("held", 0),
		expectFiles("hidden", 0),
		expectTitles(titleSet("Na", 3)...),
	)...)
}

// TestAPlaceThatAnswersEmptyHoldsItsFilms checks that a films location that
// answers with no files holds every film it held, and hides none.
func TestAPlaceThatAnswersEmptyHoldsItsFilms(t *testing.T) {
	onDiskFilms(t, append(filmSet("films", "Em", 3),
		startWorker(),
		unmount("films"),
		remount("films"),
		scanNow(),
		expectFiles("held", 3),
		expectFiles("hidden", 0),
		expectLinePattern(heldSummary(3, 3)),
		expectTitles(titleSet("Em", 3)...),
	)...)
}

// TestAPlaceThatLostMoreThanHalfHoldsItsFilmsUntilConfirmedGone checks that a
// place that answers and lost more than half of its films hides none of them,
// names how many, and hides them once the operator confirms they are gone.
func TestAPlaceThatLostMoreThanHalfHoldsItsFilmsUntilConfirmedGone(t *testing.T) {
	steps := append(filmSet("films", "Gn", 10), startWorker())
	steps = append(steps, removeFilms("films", "Gn", 1, 6)...)
	steps = append(steps,
		scanNow(),
		expectFiles("held", 6),
		expectFiles("hidden", 0),
		expectLinePattern(heldSummary(6, 10)),
		expectTitles(titleSet("Gn", 10)...),
		scanNow("films"),
		expectFiles("hidden", 6),
		expectFiles("held", 0),
		expectLines("Confirmed gone: 6 files of location films are hidden."),
		expectTitles(titleSet("Gn", 10)[6:]...),
	)
	steps = append(steps, removeFilms("films", "Gn", 7, 9)...)
	steps = append(steps,
		scanNow(),
		expectFiles("held", 3),
		expectFiles("hidden", 6),
	)
	onDiskFilms(t, steps...)
}

// TestAPlaceThatLostHalfOrLessHidesItsFilmsAtOnce checks that a place that
// lost half its films or fewer hides them at the scan, with no step to confirm.
func TestAPlaceThatLostHalfOrLessHidesItsFilmsAtOnce(t *testing.T) {
	steps := append(filmSet("films", "Hf", 10), startWorker())
	steps = append(steps, removeFilms("films", "Hf", 1, 5)...)
	steps = append(steps,
		scanNow(),
		expectFiles("hidden", 5),
		expectFiles("held", 0),
		expectNoLine(regexp.MustCompile(`^[0-9]+ of [0-9]+ files of location films are not found`)),
		expectTitles(titleSet("Hf", 10)[5:]...),
	)
	onDiskFilms(t, steps...)
}

// TestAConfirmedPlaceThatDoesNotAnswerChangesNothing checks that a confirmation
// for a location that does not answer hides nothing, and the report says so.
func TestAConfirmedPlaceThatDoesNotAnswerChangesNothing(t *testing.T) {
	steps := append(filmSet("films", "Cf", 10), startWorker())
	steps = append(steps, removeFilms("films", "Cf", 1, 6)...)
	steps = append(steps,
		scanNow(),
		unmount("films"),
		scanNow("films"),
		expectLines(unanswered),
		expectFiles("held", 6),
		expectFiles("hidden", 0),
	)
	onDiskFilms(t, steps...)
}

// TestHeldFilesStayHeldUntilConfirmedGone checks that held files stay held across
// scans that find nothing new, and are hidden only once the operator confirms them.
func TestHeldFilesStayHeldUntilConfirmedGone(t *testing.T) {
	steps := append(filmSet("films", "Hs", 10), startWorker())
	steps = append(steps, removeFilms("films", "Hs", 1, 6)...)
	steps = append(steps,
		scanNow(),
		expectFiles("held", 6),
		scanNow(),
		expectFiles("held", 6),
		expectFiles("hidden", 0),
		scanNow("films"),
		expectFiles("hidden", 6),
		expectFiles("held", 0),
	)
	onDiskFilms(t, steps...)
}

// TestARestoredPartOfAHeldSetIsPresentAndTheRestStayHeld checks that files found
// again are present, and the others of the held set stay held.
func TestARestoredPartOfAHeldSetIsPresentAndTheRestStayHeld(t *testing.T) {
	steps := append(filmSet("films", "Pr", 10), startWorker())
	steps = append(steps, removeFilms("films", "Pr", 1, 6)...)
	steps = append(steps, scanNow(), expectFiles("held", 6))
	steps = append(steps, filmSet("films", "Pr", 3)...)
	steps = append(steps,
		scanNow(),
		expectFiles("present", 7),
		expectFiles("held", 3),
		expectFiles("hidden", 0),
	)
	onDiskFilms(t, steps...)
}

// TestAPlaceThatWasUnansweredThenAnsweredWithNewFilesHoldsItsOldRows checks the
// case where a place that did not answer comes back with only new films: its old
// films are held, the new ones are titles of their own, and nothing is hidden.
func TestAPlaceThatWasUnansweredThenAnsweredWithNewFilesHoldsItsOldRows(t *testing.T) {
	newFilms := []string{"Bh New 01 (2001).mkv", "Bh New 02 (2001).mkv"}
	steps := append(filmSet("films", "Bh", 10),
		startWorker(),
		unmount("films"),
		scanNow(),
		expectLines(unanswered),
		expectFiles("present", 10),
		remount("films"),
		put("films", newFilms[0], content(newFilms[0], 2048)),
		put("films", newFilms[1], content(newFilms[1], 2048)),
		scanNow(),
		expectFiles("held", 10),
		expectFiles("present", 2),
		expectFiles("hidden", 0),
		expectTitles(append(titleSet("Bh", 10), film("Bh New 01", 2001, "", "", ""), film("Bh New 02", 2001, "", "", ""))...),
	)
	onDiskFilms(t, steps...)
}

// TestAHiddenTitleIsNeverDeletedAndTheNoticeComesAfter30Days moves the time a
// title was hidden back, because the 30 days can't be waited for. The scan reads
// that time to decide the notice; the rows stay whatever the time is. A title
// hidden 31 days ago is named in the notice, one hidden 29 days ago is not.
func TestAHiddenTitleIsNeverDeletedAndTheNoticeComesAfter30Days(t *testing.T) {
	for _, days := range []int{31, 29} {
		t.Run(fmt.Sprintf("hidden %d days", days), func(t *testing.T) {
			steps := append(filmSet("films", "Nd", 3),
				startWorker(),
				remember("one", "films", filmKey("Nd", 1)),
				remove("films", filmKey("Nd", 1)),
				scanNow(),
				backdateHiding("one", days),
				scanNow(),
				expectTitleState("one", true),
				expectFiles("hidden", 1),
			)
			if days > 30 {
				steps = append(steps, expectLines("1 titles have been hidden for 30 days; what the server made from them may be cleared. Their history is kept."))
			} else {
				steps = append(steps, expectNoLine(regexp.MustCompile(`titles have been hidden for 30 days`)))
			}
			onDiskFilms(t, steps...)
		})
	}
}

// backdateHiding moves back by days the time the title remembered as label was hidden.
func backdateHiding(label string, days int) op {
	return func(scene *scenario) {
		servertest.RunSQL(scene.t, scene.deploy.db.Name, "UPDATE items SET hidden_since = now() - make_interval(days => $2::int) WHERE id = $1::uuid", scene.ids[label], days)
	}
}
