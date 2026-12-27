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
	return queued, nextCheck, err
}

func (known *catalogue) loadPending(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, "SELECT item_id::text, first_seen_at FROM scan_pending_changes")
	if err != nil {
		return err
	}
	var id string
	var firstSeen time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &firstSeen}, func() error {
		known.pendingFirstSeen[id] = firstSeen
		return nil
	})
	return err
}

func (known *catalogue) savePending(ctx context.Context, tx pgx.Tx) error {
	if known.requested {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	if !known.scheduled {
		return nil
	}
	if len(known.pendingKept) == 0 {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	ids := make([]string, 0, len(known.pendingKept))
	times := make([]time.Time, 0, len(known.pendingKept))
	for id, firstSeen := range known.pendingKept {
		// Only keep titles that still exist in the catalogue and did not settle
		// this scan so future edits get a fresh grace window.
		if known.titles[id] == nil || known.pendingSettled[id] {
			continue
		}
		ids = append(ids, id)
		times = append(times, firstSeen)
	}
	if len(ids) == 0 {
		_, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes")
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM scan_pending_changes WHERE NOT (item_id = ANY($1::uuid[]))", ids); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO scan_pending_changes (item_id, first_seen_at)
		SELECT id, seen FROM unnest($1::uuid[], $2::timestamptz[]) AS next(id, seen)
		ON CONFLICT (item_id) DO UPDATE SET first_seen_at = LEAST(scan_pending_changes.first_seen_at, excluded.first_seen_at)`,
		ids, times)
	return err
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
			known.deferred = true
			known.note(owner.ID, fmt.Sprintf("Deferred rename, split, or join for title %s (%s) until %s: a scheduled scan waits %s in case a move, rename, or swap is still in progress. Finish the change before then, or set scan.interval = off for longer moves.",
				owner.ID, filmLabel(owner), until, known.grace))
		}
		return true
	}
	return false
}

// hasHolder reports whether file's content identity matches any existing title
// of its kind.
func (known *catalogue) hasHolder(file *foundFile) bool {
	return file.Identity != "" && len(known.holders(file.Identity, file.read.Kind)) > 0
}

// markSettled clears a title's pending grace record once its deferred change runs.
func (known *catalogue) markSettled(owner *title) {
	if known.scheduled && owner != nil {
		known.pendingSettled[owner.ID] = true
	}
}

// scanChanged reports whether this scan should replace the last meaningful scan
// shown by `jellyscale scan report`. Non-scheduled scans always count as changed.
// A scheduled scan is quiet (changed = false) when it changed nothing in the
// database, reported no new loss/move/doubt/unread/unanswered location, and
// emitted no note line absent from the previous changed scan.
func scanChanged(ctx context.Context, tx pgx.Tx, known *catalogue, totals counts, allNotes []string, wrote bool) (bool, error) {
	if !known.scheduled {
		return true, nil
	}
	if wrote || known.deferred || totals.Hidden > 0 || totals.Moved > 0 || totals.Unsure > 0 || totals.Unread > 0 || len(known.found.unanswered) > 0 {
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
