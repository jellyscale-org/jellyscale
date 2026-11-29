package collection

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
)

// A file that is missing is held (listed, and refused at Play) or hidden. A
// location that lost more than half of the files the last finished scan left in
// it is not believed until the operator says so.

// losses is what a scan decides about the missing files, for the report.
type losses struct {
	hidden     int
	confirmed  map[string]int // By location the operator confirmed.
	undeclared map[string]int // By location no longer declared.
	notes      []string
}

// finishedIn is the location the last finished scan left a row in, "" for a row
// that scan did not leave listed.
func finishedIn(candidate *row) string {
	if candidate.finishedState == statePresent || candidate.finishedState == stateHeld {
		return candidate.finishedLocation
	}
	return ""
}

// judgedBy is the location whose rules decide about a row.
func judgedBy(candidate *row) string { return cmp.Or(finishedIn(candidate), candidate.Location) }

func (known *catalogue) isMissing(candidate *row) bool {
	return candidate.file == nil && known.inScope(candidate) && candidate.State != stateHidden
}

// listedElsewhere are the identities of the files this scan listed.
func (known *catalogue) listedElsewhere() map[string]bool {
	listed := map[string]bool{}
	for _, candidate := range known.rows {
		if candidate.file != nil && candidate.Identity != "" {
			listed[candidate.Identity] = true
		}
	}
	return listed
}

// decideMissing holds or hides every missing file. confirmed names the
// locations whose missing files the operator said are really gone.
func (known *catalogue) decideMissing(confirmed []string) losses {
	covered := known.listedElsewhere()
	size, lost := map[string]int{}, map[string]int{}
	var missing []*row
	for _, candidate := range known.rows {
		set := finishedIn(candidate)
		if set != "" {
			size[set]++
		}
		if !known.isMissing(candidate) {
			continue
		}
		missing = append(missing, candidate)
		if set != "" && !covered[candidate.Identity] {
			lost[set]++
		}
	}
	decided := losses{confirmed: map[string]int{}, undeclared: map[string]int{}}
	for _, location := range confirmed {
		if known.found.answered[location] {
			decided.confirmed[location] = 0
		}
	}
	for _, gone := range missing {
		at := judgedBy(gone)
		_, isConfirmed := decided.confirmed[at]
		switch {
		case covered[gone.Identity]:
			decided.hide(gone, fmt.Sprintf("Covered %s in location %s: its bytes are in another location; hidden.", gone.Key, gone.Location))
		case !known.found.declared[gone.Location]:
			decided.undeclared[gone.Location]++
			decided.hide(gone, hiddenLine(gone))
		case isConfirmed:
			decided.confirmed[at]++
			decided.hide(gone, hiddenLine(gone))
		case gone.State == stateHeld:
		// A blank file can't be seen to have moved, and a file a stopped scan
		// added was never in a finished one: both wait for the operator.
		case gone.Identity == "" || finishedIn(gone) == "" || 2*lost[at] > size[at]:
			gone.State = stateHeld
			decided.notes = append(decided.notes, fmt.Sprintf("Held %s in location %s, of title %s: not found in any location.", gone.Key, gone.Location, gone.Title))
		default:
			decided.hide(gone, hiddenLine(gone))
		}
	}
	decided.summarize(known, size)
	return decided
}

func hiddenLine(gone *row) string {
	return fmt.Sprintf("Hidden %s in location %s, of title %s.", gone.Key, gone.Location, gone.Title)
}

func (decided *losses) hide(gone *row, line string) {
	gone.State = stateHidden
	decided.hidden++
	decided.notes = append(decided.notes, line)
}

// heldCount is how many rows are held once the scan has decided.
func (known *catalogue) heldCount() map[string]int {
	held := map[string]int{}
	for _, candidate := range known.rows {
		if candidate.State == stateHeld {
			held[judgedBy(candidate)]++
		}
	}
	return held
}

// summarize says, for each location, how many files it holds back and what the
// operator confirmed.
func (decided *losses) summarize(known *catalogue, size map[string]int) {
	held := known.heldCount()
	for _, location := range slices.Sorted(maps.Keys(held)) {
		if !known.found.answered[location] {
			continue
		}
		decided.notes = append(decided.notes, fmt.Sprintf("%d of %d files of location %s are not found in any location. Nothing was hidden for being missing: they stay listed and are refused at Play. To say they are gone: jellyscale scan request --config <file> --gone %s.",
			held[location], max(size[location], held[location]), location, location))
	}
	for _, location := range slices.Sorted(maps.Keys(decided.confirmed)) {
		decided.notes = append(decided.notes, fmt.Sprintf("Confirmed gone: %d files of location %s are hidden.", decided.confirmed[location], location))
	}
	for _, location := range slices.Sorted(maps.Keys(decided.undeclared)) {
		decided.notes = append(decided.notes, fmt.Sprintf("Location %s is no longer declared: %d files are hidden unless a declared location has them.", location, decided.undeclared[location]))
	}
}
