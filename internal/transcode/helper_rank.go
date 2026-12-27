package transcode

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Helpers are ranked by the film their viewers have made ahead of them: the room, the first claim and
// the last stop go to the viewer closest to running out of it. How fast the job converts is only what
// asks for a helper (needsHelp); it says nothing of how long a viewer can wait for one.

// The reasons a helper is stopped for another viewer's job, as its error says. The worker of such a
// helper is not named slow (recordSlow): the helper left, the worker did not fail.
const (
	stoppedForNewViewer = "a new viewer needed its slot"
	stoppedForNeedier   = "a viewer with less film ahead needed its slot"
)

// helperMargin is how many segments less film ahead a viewer must have than the viewer a helper serves
// for the helper to give way to it: a chunk, the film a helper makes in one go. A handover starts a cold
// ffmpeg, which converts below real time while it warms up, so a narrower gap is not worth one. Film
// ahead that wavers by less than a margin moves no helper, and one that moved goes back only once the
// gap has turned by two. It is also the fairness bound: a viewer is passed over for help only until the
// viewer a helper serves has a margin more film ahead than it.
const helperMargin = defaultChunkSegments

// aheadUnknown is the film ahead of what the rows say nothing of: a prepared rendition, which no viewer
// waits on, or a viewer whose place no row covers, ends a run at or starts a job at. Film made before its
// rows were swept looks the same, so nothing says such a viewer is short of film, and its helper is the
// first to give way.
const aheadUnknown = math.MaxInt

// viewerNeed is where a live viewer of a spec is, and how far the film made from there runs.
type viewerNeed struct {
	at, end int
	covered bool // The rows show the film from at: made, or at its end, with none made there yet.
}

// viewerNeeds reads the live viewers of the spec (one asks within defaultIdle) and the made run from each.
func viewerNeeds(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, spec string) ([]viewerNeed, error) {
	return viewerNeedsExcluding(ctx, q, spec, "")
}

// viewerNeedsExcluding is viewerNeeds omitting excludeSession when non-empty
// (for a live playback being replaced by the asking Play).
func viewerNeedsExcluding(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, spec, excludeSession string) ([]viewerNeed, error) {
	rows, err := q.Query(ctx, `SELECT segment FROM transcode_viewers WHERE spec_hash = $1 AND NOT stopped AND segment >= 0
		AND ($3 = '' OR play_session_id <> $3)
		AND last_seen_at > now() - make_interval(secs => $2)`, spec, defaultIdle.Seconds(), excludeSession)
	if err != nil {
		return nil, err
	}
	asked, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, err
	}
	needs := make([]viewerNeed, 0, len(asked))
	for _, at := range asked {
		end, covered, err := madeRun(ctx, q, spec, at)
		if err == nil && !covered {
			covered, err = atFrontier(ctx, q, spec, at)
		}
		if err != nil {
			return nil, err
		}
		needs = append(needs, viewerNeed{at: at, end: end, covered: covered})
	}
	return needs, nil
}

// atFrontier says whether the segment a viewer asked for is known unmade: the made run before it ends there,
// or a job that has yet to make it starts there. This viewer waits on film, the neediest there is. Film
// made whose rows are swept or gone shows neither, and stays unknown.
func atFrontier(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, spec string, at int) (bool, error) {
	// next_segment > start_segment as madeRun has it: a row that made nothing ends no run, whatever stored_to says.
	rows, err := q.Query(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1
		AND ((j.next_segment > j.start_segment AND GREATEST(j.next_segment, j.stored_to) = $2)
			OR (j.start_segment = $2 AND NOT j.prepare AND `+live("j")+`)))`, spec, at)
	if err != nil {
		return false, err
	}
	return pgx.CollectOneRow(rows, pgx.RowTo[bool])
}

// aheadOf is the film made ahead, in segments, of the viewer who has the least of it among those whose
// film the rows show: the viewer a helper is for. aheadUnknown where there is none.
func aheadOf(needs []viewerNeed) int {
	ahead := aheadUnknown
	for _, n := range needs {
		if n.covered {
			ahead = min(ahead, n.end-n.at)
		}
	}
	return ahead
}

// askerAhead is aheadOf the spec's viewers, for a helper the spec asks for. A spec whose made location
// slows it is aheadUnknown: more cores would make no film sooner, so no other viewer's helper is given up
// for it.
func askerAhead(ctx context.Context, tx pgx.Tx, spec string) (int, error) {
	var storeSlow bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND state = 'running'
		AND lease_expires_at > now() AND slow_cause = 'store')`, spec).Scan(&storeSlow)
	if err != nil || storeSlow {
		return aheadUnknown, err
	}
	needs, err := viewerNeeds(ctx, tx, spec)
	return aheadOf(needs), err
}

// givesWay says whether the helper's room goes to a viewer with askerAhead made ahead, queued or running:
// its viewers have a margin more than the asker, and it is not Kept for a viewer near the end of its film.
// An asker of aheadUnknown is needier than none, and a helper of aheadUnknown gives way to any other.
func (j capJob) givesWay(askerAhead int) bool {
	return j.Helper && !j.Prepare && !j.Kept && j.Ahead-askerAhead >= helperMargin
}

// helperFits says whether wanted fits on a worker that may claim it, and on which workers it and the
// queued jobs then are, where only the jobs keep names hold their rooms: the running ones with a place
// on the ledger, the queued ones as placed.
func helperFits(nodes []capNode, jobs []capJob, wanted capJob, barred map[string]bool, keep func(capJob) bool) (map[string]bool, bool) {
	l := newLedger(nodes, jobs, keep)
	used := map[string]bool{}
	for _, j := range jobs {
		if j.Worker != "" || j.Prepare || !keep(j) {
			continue
		}
		var placed []string
		switch {
		case j.Reserved:
			placed = l.placeReserved(jobs, j)
		case j.Helper && j.Spec == wanted.Spec:
			if worker, ok := l.placeOff(j, barred); ok {
				placed = []string{worker}
			}
		default:
			if worker, ok := l.place(j); ok {
				placed = []string{worker}
			}
		}
		for _, worker := range placed {
			used[worker] = true
		}
	}
	l.cautious = true // The queued jobs were admitted; a helper is new work (judge).
	worker, ok := l.placeOff(wanted, barred)
	if ok {
		used[worker] = true
	}
	return used, ok
}

// displaceFor is displace for the viewers of wanted's spec. What they have made ahead is read only where
// a helper could give way to a viewer with none.
func displaceFor(ctx context.Context, tx pgx.Tx, nodes []capNode, jobs []capJob, wanted capJob, barred map[string]bool) (stop []int64, used map[string]bool, ok bool, err error) {
	if !slices.ContainsFunc(jobs, func(j capJob) bool { return j.givesWay(0) }) {
		return nil, nil, false, nil
	}
	ahead, err := askerAhead(ctx, tx, wanted.Spec)
	if err != nil {
		return nil, nil, false, err
	}
	stop, used, ok = displace(nodes, jobs, wanted, barred, ahead)
	return stop, used, ok, nil
}

// displace picks the fewest helpers to stop so that wanted fits, the ones whose viewers have the most
// film ahead first, among those that give way to a viewer with askerAhead made ahead. It returns their
// jobs and the workers wanted and the queued jobs then take, prepare jobs being no obstacle: a helper
// stops them as well.
func displace(nodes []capNode, jobs []capJob, wanted capJob, barred map[string]bool, askerAhead int) (stop []int64, used map[string]bool, ok bool) {
	var candidates []capJob
	for _, j := range jobs {
		if j.givesWay(askerAhead) {
			candidates = append(candidates, j)
		}
	}
	// Of equal depth the newest goes first: it has made the least.
	slices.SortFunc(candidates, func(a, b capJob) int { return cmp.Or(cmp.Compare(b.Ahead, a.Ahead), cmp.Compare(b.ID, a.ID)) })
	stopped := map[int64]bool{}
	fits := func() (map[string]bool, bool) {
		return helperFits(nodes, jobs, wanted, barred, func(j capJob) bool { return !j.Prepare && !stopped[j.ID] })
	}
	for _, c := range candidates {
		stopped[c.ID] = true
		if used, ok = fits(); ok {
			break
		}
	}
	if !ok {
		return nil, nil, false
	}
	// The deepest were stopped first, some for room on the wrong worker: spare, shallowest first, each
	// that the room does not need.
	for _, c := range slices.Backward(candidates) {
		if !stopped[c.ID] {
			continue
		}
		stopped[c.ID] = false
		if _, fit := fits(); !fit {
			stopped[c.ID] = true
		}
	}
	used, _ = fits()
	for _, c := range candidates {
		if stopped[c.ID] {
			stop = append(stop, c.ID)
		}
	}
	return stop, used, true
}

// claimsBefore says whether a worker looks at job a before job b: a viewer's job before any helper, a
// muxed viewer job before an independent audio job, a helper before a prepared rendition, and a helper
// whose viewers have the least film ahead before the rest. Equals stay in the order they were queued.
func claimsBefore(a, b capJob) bool {
	if a.Helper != b.Helper {
		return !a.Helper
	}
	if a.Prepare != b.Prepare {
		return !a.Prepare
	}
	if !a.Helper && a.Audio != b.Audio {
		return !a.Audio
	}
	return a.Ahead < b.Ahead
}
