package collection

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// A location may only be away: it did not answer, answers with nothing, or lost
// more than half of its files, found elsewhere or not. A disk that is not
// mounted does that, with nothing deleted. So no title is renamed or joined on
// account of a file that may still be there.

// countedIn is the location a row counts for: where the last finished scan left
// it listed, or where it is waited for.
func countedIn(candidate *row) string {
	if in := finishedIn(candidate); in != "" {
		return in
	}
	if candidate.stored != nil && candidate.stored.Awaited {
		return candidate.stored.Location
	}
	return ""
}

// awayLocations are the declared locations that may only be away. One the
// operator confirmed is believed.
func (known *catalogue) awayLocations(confirmed []string) map[string]bool {
	size, lost := map[string]int{}, map[string]int{}
	for _, candidate := range known.rows {
		if candidate.inSystemFolder() {
			continue
		}
		if in := countedIn(candidate); in != "" {
			size[in]++
			if candidate.file == nil || candidate.Location != in {
				lost[in]++
			}
		} else if candidate.file == nil && candidate.lostSinceRequest && candidate.lostLocation != "" && known.found.declared[candidate.lostLocation] {
			size[candidate.lostLocation]++
			lost[candidate.lostLocation]++
		}
	}
	away := map[string]bool{}
	for location := range size {
		if known.found.declared[location] && !slices.Contains(confirmed, location) && 2*lost[location] > size[location] {
			away[location] = true
		}
	}
	return away
}

// keepInPlace takes back each move out of a location that may only be away: what
// was found elsewhere is a copy, and the row stays to be waited for where it
// was.
func (known *catalogue) keepInPlace(away map[string]bool) {
	for _, moved := range slices.Clone(known.rows) {
		if moved.file == nil || moved.stored == nil || moved.stored.State == stateHidden && !moved.stored.Awaited {
			continue
		}
		from := cmp.Or(finishedIn(moved), moved.stored.Location)
		if !away[from] || moved.Location == from || moved.Location == moved.stored.Location {
			continue
		}
		copied := moved.file
		moved.rowData, moved.file, moved.renamed = *moved.stored, nil, false
		known.newRow(copied, moved.Title)
	}
}

// waits says whether a film or episode, or a show through its episodes, has a
// file that may still be there. It is then neither renamed nor joined.
func (known *catalogue) waits(owner *title) bool {
	rows := known.rowsOf[owner.ID]
	if owner.Kind == kindShow {
		rows = nil
		for _, episode := range known.episodesOf(owner) {
			rows = append(rows, known.rowsOf[episode.ID]...)
		}
	}
	return slices.ContainsFunc(rows, func(candidate *row) bool { return candidate.mayStillBeThere || candidate.deferredByGrace })
}

// waitingLines tell the operator what is waited for, location by location.
func (known *catalogue) waitingLines() []string {
	waited := map[string]map[string]int{}
	for _, candidate := range known.rows {
		if !candidate.mayStillBeThere {
			continue
		}
		location := judgedBy(candidate)
		if waited[location] == nil {
			waited[location] = map[string]int{}
		}
		waited[location][known.waitingEnding(candidate, location)]++
	}
	var lines []string
	for _, location := range slices.Sorted(maps.Keys(waited)) {
		for _, ending := range slices.Sorted(maps.Keys(waited[location])) {
			lines = append(lines, fmt.Sprintf("Waiting for location %s: %d files may still be there, so no title is renamed or joined on account of them, and a title with a copy elsewhere plays through it under its old name. %s",
				location, waited[location][ending], ending))
		}
	}
	return lines
}

func (known *catalogue) waitingEnding(candidate *row, location string) string {
	switch {
	case !known.found.answered[location]:
		return "This ends when the location answers again, or when it is taken out of the configuration."
	case known.found.isUnreadable(location, candidate.Key):
		return "They could not be read. This ends when they can be: fix access to what is named above. Taking the location out of the configuration also ends it."
	case known.found.isUntouched(location, candidate.Key):
		return "They are behind a link, which is not followed. This ends when the files are there without the link, or when the location is taken out of the configuration."
	}
	blockers := known.confirmationBlockers(location, candidate)
	if len(blockers) == 0 {
		return fmt.Sprintf("This ends when they are there again, when the location is taken out of the configuration, or: jellyscale scan request --config <file> --gone %s.", location)
	}
	blockers = append(blockers, fmt.Sprintf("Only then, to say they are gone: jellyscale scan request --config <file> --gone %s.", location))
	return strings.Join(blockers, " ")
}
