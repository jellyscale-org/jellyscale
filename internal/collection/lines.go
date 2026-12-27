package collection

import (
	"cmp"
	"fmt"
	"time"
)

// The sentences an operator reads in more than one place, or beside each other.

func waitingLine(scan int64, since time.Time) string {
	return fmt.Sprintf("Scan %d is waiting to run since %s.", scan, since.UTC().Format(time.RFC3339))
}

func disagreementLine(scan int64) string {
	return fmt.Sprintf("Scan %d is waiting: running workers declare different films locations. Give every worker the same locations.", scan)
}

func startedLine(next claimed) string {
	if next.takenOver {
		return fmt.Sprintf("Scan %d taken over after its worker stopped.", next.id)
	}
	trigger := cmp.Or(checkScanWords[next.trigger], map[string]string{atStart: "at start", onRequest: "on request", onSchedule: "scheduled"}[next.trigger])
	return fmt.Sprintf("Scan %d started: %s.", next.id, trigger)
}

func finishedLine(scan int64, totals counts) string {
	return fmt.Sprintf("Scan %d finished: %d films, %d episodes, %d hidden, %d held, %d moved, %d extras left out, %d not sure, %d not read.",
		scan, totals.Films, totals.Episodes, totals.Hidden, totals.Held, totals.Moved, totals.Extras, totals.Unsure, totals.Unread)
}

func stoppedLine(scan int64, cause string) string {
	return fmt.Sprintf("Scan %d stopped: %s.", scan, cause)
}

func unansweredLine(location, reason string) string {
	return fmt.Sprintf("Location %s did not answer, so nothing in it changed: %s.", location, reason)
}

func splitLine(moved *row, from, to string) string {
	return fmt.Sprintf("Split %s in location %s from title %s: it now reads as title %s.", moved.Key, moved.Location, from, to)
}

func (known *catalogue) noteBlank(blank *row) {
	known.note(blank.Title, fmt.Sprintf("No content identity for %s in location %s: it is mostly blank. Copies of it in different places are not matched by content; give them the same identifier, or keep copies in the same location in the film's own folder (named with the film's name and year).", blank.Key, blank.Location))
}
