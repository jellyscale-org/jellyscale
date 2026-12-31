package collection

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"jellyscale/internal/store"
)

// A file that is missing is held (listed, and refused at Play) or hidden. A
// location that lost more than half of the files the last finished scan left in
// it is not believed until the operator says so.

// judgement is what a scan makes of one file it did not list. It is made before
// any title is renamed or joined, and written when the scan finishes.
type judgement struct {
	gone    *row
	state   string
	awaited bool // Hidden, and still waited for where it was.
	covered bool
}

// losses is what a scan decides about the missing files.
type losses struct {
	judged     []judgement
	size       map[string]int // The files the last finished scan left (plus unrequested losses since last request), by location.
	priorLost  map[string]int // Files already hidden since the last requested scan, by location.
	hidden     int
	confirmed  map[string]int // By location the operator confirmed.
	undeclared map[string]int // By location no longer declared.
}

// stateTargeted marks media_sources rows added by targeted folder inspection
// before a full scan finishes over them. They are excluded from the >50%
// mass-loss hold baseline until a full scan confirms them, while routine
// deletions hide them instead of falsely holding them.
const stateTargeted = "targeted"

// inSystemFolder says whether the database has a row's file in a folder no scan
// looks in. That file was put aside, not lost: it is hidden, never held or
// waited for, and counts for nothing in what its location lost.
func (candidate *row) inSystemFolder() bool { return store.InSystemFolder(candidate.foundAt.key) }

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
	return candidate.file == nil && known.inScope(candidate) && (candidate.State != stateHidden || candidate.Awaited)
}

// listedElsewhere are the identities of the files this scan listed, excluding
// files deferred by the scheduled-scan grace window so they never hide old rows.
func (known *catalogue) listedElsewhere() map[string]bool {
	listed := map[string]bool{}
	for _, file := range known.found.files {
		if file.Identity != "" && !known.deferredFiles[file] {
			listed[file.Identity] = true
		}
	}
	return listed
}

// unreadSizes are the sizes of the videos that could not be read: a missing file
// of such a size may be one of them, moved.
func (known *catalogue) unreadSizes() map[int64]bool {
	sizes := map[int64]bool{}
	for _, file := range known.found.unreadFiles {
		sizes[file.Size] = true
	}
	return sizes
}

// confirmationBlockers names what must be fixed before missing files may be
// confirmed gone without confusing one of them with a file that could not be read.
func (known *catalogue) confirmationBlockers(location string, missing ...*row) []string {
	var blockers []string
	if known.found.hasUnreadable(location) {
		blockers = append(blockers, fmt.Sprintf("Fix what could not be read in location %s first: a missing file may be there.", location))
	}
	elsewhere := map[string]bool{}
	for _, gone := range missing {
		for _, file := range known.found.unreadFiles {
			if file.Location != location && file.Size == gone.Size {
				elsewhere[file.Location] = true
			}
		}
	}
	for _, other := range slices.Sorted(maps.Keys(elsewhere)) {
		blockers = append(blockers, fmt.Sprintf("A file that could not be read in location %s may be one of them: fix that first.", other))
	}
	return blockers
}

// judgeMissing decides what becomes of every missing file, and marks each file
// that may still be there. confirmed names the locations whose missing files the
// operator said are really gone.
func (known *catalogue) judgeMissing(confirmed []string, away map[string]bool) losses {
	covered, unread := known.listedElsewhere(), known.unreadSizes()
	known.listedPaths = map[place]bool{}
	for _, file := range known.found.files {
		if !known.deferredFiles[file] {
			known.listedPaths[place{file.Location, file.Key}] = true
		}
	}
	decided := losses{size: map[string]int{}, priorLost: map[string]int{}, confirmed: map[string]int{}, undeclared: map[string]int{}}
	for _, location := range confirmed {
		if known.found.answered[location] {
			decided.confirmed[location] = 0
		}
	}
	lost := map[string]int{}
	var missing []*row
	for _, candidate := range known.rows {
		set := finishedIn(candidate)
		switch {
		case candidate.inSystemFolder():
			set = ""
		case set != "":
			decided.size[set]++
		case candidate.file == nil && candidate.lostSinceRequest && candidate.lostLocation != "" && known.found.declared[candidate.lostLocation]:
			decided.size[candidate.lostLocation]++
			decided.priorLost[candidate.lostLocation]++
			if !covered[candidate.Identity] {
				lost[candidate.lostLocation]++
			}
		}
		switch {
		case candidate.file != nil:
		case !known.inScope(candidate):
			candidate.mayStillBeThere = candidate.State != stateHidden || candidate.Awaited
		case known.isMissing(candidate):
			missing = append(missing, candidate)
			isDeferred := known.deferredIdentity[candidate.Identity] || known.deferredPaths[place{candidate.Location, candidate.Key}]
			if set != "" && !isDeferred && !covered[candidate.Identity] && !known.listedPaths[place{candidate.Location, candidate.Key}] {
				lost[set]++
			}
		}
	}
	for _, gone := range missing {
		at := judgedBy(gone)
		_, isConfirmed := decided.confirmed[at]
		verdict := judgement{gone: gone, state: stateHidden, covered: covered[gone.Identity]}
		switch {
		case !known.found.declared[gone.Location]:
			if !verdict.covered {
				decided.undeclared[gone.Location]++
			}
		case gone.inSystemFolder():
			// Hidden at once, whatever else the location lost.
		case known.deferredIdentity[gone.Identity] || known.deferredPaths[place{gone.Location, gone.Key}]:
			// A scheduled scan deferred the file that replaces or covers this
			// row: leave the existing row untouched in its current state until
			// the grace window expires, without emitting a --gone prompt.
			verdict.state, verdict.awaited = gone.State, gone.Awaited
			gone.deferredByGrace = true
			decided.judged = append(decided.judged, verdict)
			continue
		case isConfirmed:
			decided.confirmed[at]++
		case known.listedPaths[place{gone.Location, gone.Key}]:
			// Another file is now listed at this exact path (such as a copy
			// that finished after an earlier scan saw it mid-copy): hide the
			// old row rather than holding it or leaving a listed namesake.
		case gone.State == stateHidden:
			verdict.awaited = true
		case verdict.covered:
			verdict.awaited = away[at]
		// A blank file can't be seen to have moved, and a file a stopped scan
		// added was never in a finished one: both wait for the operator. A file
		// added by targeted inspection (stateTargeted) stays outside the mass-loss
		// baseline until a full scan finishes, but hides normally on routine delete.
		case gone.State == stateHeld || gone.Identity == "" || (finishedIn(gone) == "" && gone.finishedState != stateTargeted) || 2*lost[at] > decided.size[at]:
			verdict.state = stateHeld
		case unread[gone.Size]:
			// An unread file may be this one, moved, at later scans too.
			verdict.awaited = true
		default:
			verdict.awaited = away[at]
		}
		gone.mayStillBeThere = verdict.state == stateHeld || verdict.awaited
		wasWaitedFor := gone.Awaited || gone.State == stateHeld
		if wasWaitedFor && !gone.mayStillBeThere {
			known.letRenameFollow(gone)
		}
		decided.judged = append(decided.judged, verdict)
	}
	return decided
}

// letRenameFollow has the copies of a file that is no longer waited for count as
// renamed from it, as they would have if it had moved to them.
func (known *catalogue) letRenameFollow(gone *row) {
	for _, copied := range known.rowsOf[gone.Title] {
		if copied.file != nil && gone.Identity != "" && copied.Identity == gone.Identity && copied.ReadKey != gone.ReadKey {
			copied.renamed = true
		}
	}
}

// line is what the report says of a judgement, "" when nothing changed.
func (verdict judgement) line() string {
	gone := verdict.gone
	switch {
	case verdict.state == gone.State:
		return ""
	case verdict.state == stateHeld:
		return fmt.Sprintf("Held %s in location %s, of title %s: not found in any location.", gone.Key, gone.Location, gone.Title)
	case verdict.covered:
		return fmt.Sprintf("Covered %s in location %s: its bytes are in another location; hidden.", gone.Key, gone.Location)
	case gone.inSystemFolder():
		return fmt.Sprintf("Hidden %s in location %s, of title %s: it is in a recycle bin or system folder.", gone.Key, gone.Location, gone.Title)
	}
	return fmt.Sprintf("Hidden %s in location %s, of title %s.", gone.Key, gone.Location, gone.Title)
}

// decideMissing holds and hides what was judged, and returns the report's lines.
func (known *catalogue) decideMissing(decided *losses) []string {
	var lines []string
	for _, verdict := range decided.judged {
		if line := verdict.line(); line != "" {
			lines = append(lines, line)
		}
		if verdict.state == stateHidden && verdict.gone.State != stateHidden {
			decided.hidden++
			if !known.requested && !verdict.covered && known.found.declared[verdict.gone.Location] && !known.listedPaths[place{verdict.gone.Location, verdict.gone.Key}] {
				verdict.gone.lostSinceRequest = true
				verdict.gone.lostLocation = judgedBy(verdict.gone)
			}
		}
		verdict.gone.State, verdict.gone.Awaited = verdict.state, verdict.awaited
	}
	return append(lines, decided.summary(known)...)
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

// summary says, for each location, how many files it holds back and what the
// operator confirmed.
func (decided *losses) summary(known *catalogue) []string {
	var lines []string
	held := map[string][]*row{}
	for _, verdict := range decided.judged {
		if verdict.state != stateHeld {
			continue
		}
		location := judgedBy(verdict.gone)
		held[location] = append(held[location], verdict.gone)
	}
	for _, location := range slices.Sorted(maps.Keys(held)) {
		ending := fmt.Sprintf("To say they are gone: jellyscale scan request --config <file> --gone %s.", location)
		blockers := known.confirmationBlockers(location, held[location]...)
		if len(blockers) > 0 {
			blockers = append(blockers, fmt.Sprintf("Only then, to say they are gone: jellyscale scan request --config <file> --gone %s.", location))
			ending = strings.Join(blockers, " ")
		}
		total := max(decided.size[location], len(held[location]))
		if prior := decided.priorLost[location]; prior > 0 {
			lines = append(lines, fmt.Sprintf("%d of %d files of location %s are not found in any location (%d more were already hidden since the last requested scan, %d of %d lost in all). Nothing was hidden for being missing: they stay listed and are refused at Play. %s",
				len(held[location]), total, location, prior, len(held[location])+prior, total, ending))
		} else {
			lines = append(lines, fmt.Sprintf("%d of %d files of location %s are not found in any location. Nothing was hidden for being missing: they stay listed and are refused at Play. %s",
				len(held[location]), total, location, ending))
		}
	}
	for _, location := range slices.Sorted(maps.Keys(decided.confirmed)) {
		lines = append(lines, fmt.Sprintf("Confirmed gone: %d files of location %s are hidden.", decided.confirmed[location], location))
	}
	for _, location := range slices.Sorted(maps.Keys(decided.undeclared)) {
		lines = append(lines, fmt.Sprintf("Location %s is no longer declared: %d files are hidden unless a declared location has them.", location, decided.undeclared[location]))
	}
	return lines
}
