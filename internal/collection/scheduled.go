package collection

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultScheduledGrace is how long a scheduled scan waits before applying
	// a rename, split, join, or identifier adoption on a title. Operators should
	// finish moves/renames/swaps within this window or turn scheduled scans off
	// (scan.interval = off) for longer operations.
	DefaultScheduledGrace = 60 * time.Minute

	// scheduledScanLock serializes interval-based scan enqueueing across worker
	// replicas so one interval produces one scheduled scan.
	scheduledScanLock int64 = 730301
)

// queueScheduled enqueues one scheduled scan when no scan is waiting or running
// and at least interval has elapsed since the most recent scan ended (or started
// / was requested if it has no end time). It never modifies an existing waiting
// scan or its --gone confirmations.
func queueScheduled(ctx context.Context, pool *pgxpool.Pool, interval time.Duration) (queued bool, nextCheck time.Time, err error) {
	if interval <= 0 {
		return false, time.Time{}, nil
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", scheduledScanLock); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM scans WHERE state IN ('waiting', 'running'))").Scan(&active); err != nil {
			return err
		}
		if active {
			nextCheck = time.Now().Add(min(interval, time.Minute))
			return nil
		}
		var now time.Time
		var last *time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp(),
			(SELECT max(COALESCE(ended_at, started_at, requested_at)) FROM scans WHERE state IN ('finished', 'stopped'))`).
			Scan(&now, &last); err != nil {
			return err
		}
		if last != nil {
			elapsed := now.Sub(*last)
			if elapsed < interval {
				remaining := interval - elapsed
				nextCheck = time.Now().Add(min(remaining, time.Minute))
				return nil
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO scans (trigger) VALUES ($1)
			ON CONFLICT (state) WHERE state = 'waiting' DO NOTHING`, onSchedule)
		if err != nil {
			return err
		}
		queued = tag.RowsAffected() > 0
		nextCheck = time.Now().Add(min(interval, time.Minute))
		return nil
	})
	if err == nil && queued {
		Notify(ctx, pool, ScanNotify)
	}
	return queued, nextCheck, err
}

func (known *catalogue) loadPending(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, "SELECT item_id::text, first_seen_at, loss_started_at FROM scan_pending_changes")
	if err != nil {
		return err
	}
	var id string
	var firstSeen time.Time
	var lossStarted *time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &firstSeen, &lossStarted}, func() error {
		known.pendingFirstSeen[id] = firstSeen
		if lossStarted != nil {
			known.pendingLossSince[id] = *lossStarted
		}
		return nil
	})
	return err
}

func (known *catalogue) savePending(ctx context.Context, tx pgx.Tx) error {
	if !known.scheduled {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	if len(known.pendingKept) == 0 {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	ids := make([]string, 0, len(known.pendingKept))
	times := make([]time.Time, 0, len(known.pendingKept))
	lossTimes := make([]*time.Time, 0, len(known.pendingKept))
	for id, firstSeen := range known.pendingKept {
		// Only keep titles that still exist in the catalogue and did not settle
		// this scan so future edits get a fresh grace window.
		if known.titles[id] == nil || known.pendingSettled[id] {
			continue
		}
		ids = append(ids, id)
		times = append(times, firstSeen)
		lossAt, ok := known.pendingLossKept[id]
		if !ok {
			// A wait recorded by another rule keeps the date already stamped.
			lossAt, ok = known.pendingLossSince[id]
		}
		if ok && len(known.presentRows(known.rowsOf[id])) == 0 {
			t := lossAt
			lossTimes = append(lossTimes, &t)
		} else {
			lossTimes = append(lossTimes, nil)
		}
	}
	if len(ids) == 0 {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes WHERE NOT (item_id = ANY($1::uuid[]))", ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO scan_pending_changes (item_id, first_seen_at, loss_started_at)
		SELECT id, seen, loss_seen FROM unnest($1::uuid[], $2::timestamptz[], $3::timestamptz[]) AS next(id, seen, loss_seen)
		ON CONFLICT (item_id) DO UPDATE SET
			first_seen_at = LEAST(scan_pending_changes.first_seen_at, excluded.first_seen_at),
			loss_started_at = excluded.loss_started_at`,
		ids, times, lossTimes)
	return err
}

// deferredTitleLabel names a deferred title together with its file path(s),
// avoiding empty parentheses for episodes and matching the report's per-file
// wording.
func (known *catalogue) deferredTitleLabel(owner *title) string {
	var rows []*row
	if owner.Kind == kindShow {
		for _, episode := range known.episodesOf(owner) {
			rows = append(rows, known.rowsOf[episode.ID]...)
		}
	} else {
		rows = known.rowsOf[owner.ID]
	}
	var paths []string
	for _, r := range rows {
		if r.Key != "" && r.Location != "" {
			paths = append(paths, fmt.Sprintf("%s in location %s", r.Key, r.Location))
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) == 0 {
		return filmLabel(owner)
	}
	const maxListed = 3
	if len(paths) > maxListed {
		return fmt.Sprintf("%s, and %d more", joinPaths(paths[:maxListed]), len(paths)-maxListed)
	}
	return joinPaths(paths)
}

func joinPaths(paths []string) string {
	out := paths[0]
	for _, p := range paths[1:] {
		out += ", " + p
	}
	return out
}

// heldByGrace records owner as having a pending structural change (rename,
// split, join, or identifier adoption) during a scheduled scan, and reports
// whether it is still within the grace window.
func (known *catalogue) heldByGrace(owner *title) bool {
	if !known.scheduled || known.grace <= 0 || owner == nil {
		return false
	}
	firstSeen, seen := known.pendingFirstSeen[owner.ID]
	if !seen {
		firstSeen = known.started
	}
	known.pendingKept[owner.ID] = firstSeen
	if known.started.Sub(firstSeen) < known.grace {
		until := firstSeen.Add(known.grace).UTC().Format(time.RFC3339)
		if !known.pendingNoted[owner.ID] {
			known.pendingNoted[owner.ID] = true
			known.note(owner.ID, fmt.Sprintf("Deferred rename, split, or join for title %s (%s) until %s: a scheduled scan waits %s in case a move, rename, or swap is still in progress. Finish the change before then, or set scan.interval = off for longer moves.",
				owner.ID, known.deferredTitleLabel(owner), until, known.grace))
		}
		return true
	}
	return false
}

// deferDoubtful checks unmatched files whose bytes match an existing title under
// a conflicting identifier (or multiple titles). On a scheduled scan within the
// grace window, the file is deferred and its identity/path recorded so missing
// judgement leaves the existing row untouched instead of hiding it as covered.
func (known *catalogue) deferDoubtful() {
	if !known.scheduled || known.grace <= 0 {
		return
	}
	for _, file := range known.unmatched() {
		if file.doubt == "" || file.Identity == "" {
			continue
		}
		holders := known.holders(file.Identity, file.read.Kind)
		if len(holders) == 0 {
			continue
		}
		anyHeld := false
		var earliest time.Time
		for _, holder := range holders {
			firstSeen, seen := known.pendingFirstSeen[holder.ID]
			if !seen {
				firstSeen = known.started
			}
			known.pendingKept[holder.ID] = firstSeen
			if len(known.presentRows(known.rowsOf[holder.ID])) == 0 {
				lossAt, hadLoss := known.pendingLossSince[holder.ID]
				if !hadLoss {
					lossAt = known.started
				}
				known.pendingLossKept[holder.ID] = lossAt
			} else {
				delete(known.pendingLossKept, holder.ID)
				delete(known.pendingLossSince, holder.ID)
			}
			if known.started.Sub(firstSeen) < known.grace {
				anyHeld = true
				if earliest.IsZero() || firstSeen.Before(earliest) {
					earliest = firstSeen
				}
			}
		}
		if !anyHeld {
			for _, holder := range holders {
				known.markSettled(holder)
			}
			continue
		}
		known.deferredFiles[file] = true
		known.deferredIdentity[file.Identity] = true
		known.deferredPaths[place{file.Location, file.Key}] = true
		until := earliest.Add(known.grace).UTC().Format(time.RFC3339)
		known.note("", fmt.Sprintf("Deferred %s in location %s until %s: %s. A scheduled scan waits %s in case a move, rename, or swap is still in progress.",
			file.Key, file.Location, until, file.doubt, known.grace))
	}
}

// markSettled clears a title's pending grace record once its deferred change runs.
func (known *catalogue) markSettled(owner *title) {
	if known.scheduled && owner != nil {
		known.pendingSettled[owner.ID] = true
	}
}

// hasPendingWait reports whether owner already has an active, unsettled grace
// wait in this scheduled scan without starting a new timer.
func (known *catalogue) hasPendingWait(owner *title) bool {
	if !known.scheduled || known.grace <= 0 || owner == nil {
		return false
	}
	firstSeen, seen := known.pendingKept[owner.ID]
	return seen && !known.pendingSettled[owner.ID] && known.started.Sub(firstSeen) < known.grace
}

// scanChanged reports whether this scan should replace the last meaningful scan
// shown by `jellyscale scan report`. Non-scheduled scans always count as changed.
// A scheduled scan is quiet (changed = false) when it changed nothing in the
// database, hid or moved nothing, and emitted no note line absent from the
// previous changed scan. Standing faults (unreachable locations, unreadable
// files, skipped/deferred renames) therefore do not bury earlier reports.
func scanChanged(ctx context.Context, tx pgx.Tx, known *catalogue, totals counts, allNotes []string, wrote bool) (bool, error) {
	if !known.scheduled {
		return true, nil
	}
	if wrote || totals.Hidden > 0 || totals.Moved > 0 {
		return true, nil
	}
	var prevID int64
	err := tx.QueryRow(ctx, "SELECT id FROM scans WHERE state = 'finished' AND changed ORDER BY id DESC LIMIT 1").Scan(&prevID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if len(allNotes) == 0 {
		return false, nil
	}
	rows, err := tx.Query(ctx, "SELECT line FROM scan_notes WHERE scan_id = $1", prevID)
	if err != nil {
		return false, err
	}
	prevLines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, line := range allNotes {
		if !slices.Contains(prevLines, line) {
			return true, nil
		}
	}
	return false, nil
}
