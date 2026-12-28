package collection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// At most one scan waits and one runs, across every worker: the database holds
// to that.

const (
	atStart    = "start"
	onRequest  = "request"
	onSchedule = "scheduled"
)

// Queued is the scan that waits to run.
type Queued struct {
	ID    int64
	Since time.Time
}

func (queued Queued) String() string { return waitingLine(queued.ID, queued.Since) }

// Request queues a scan, or joins the one that waits. gone names the locations
// whose missing files the operator says are really gone.
func Request(ctx context.Context, pool *pgxpool.Pool, gone []string) (Queued, error) {
	return enqueue(ctx, pool, onRequest, gone)
}

// RequestAtStart queues the scan a worker's start asks for.
func RequestAtStart(ctx context.Context, pool *pgxpool.Pool) (Queued, error) {
	return enqueue(ctx, pool, atStart, nil)
}

func enqueue(ctx context.Context, pool *pgxpool.Pool, trigger string, gone []string) (Queued, error) {
	var queued Queued
	err := pool.QueryRow(ctx, `INSERT INTO scans (trigger, gone) VALUES ($1, COALESCE($2, '{}'::text[]))
		ON CONFLICT (state) WHERE state = 'waiting'
		DO UPDATE SET trigger = CASE WHEN excluded.trigger = 'request' THEN 'request' ELSE scans.trigger END,
			gone = ARRAY(SELECT DISTINCT name FROM unnest(scans.gone || excluded.gone) AS names(name) ORDER BY name)
		RETURNING id, requested_at`, trigger, gone).Scan(&queued.ID, &queued.Since)
	if err == nil {
		Notify(ctx, pool, ScanNotify)
	}
	return queued, err
}

// claimed is a scan a worker has taken.
type claimed struct {
	id        int64
	trigger   string
	gone      []string
	takenOver bool
}

// errBlocked is a scan that can't be claimed while workers disagree.
type errBlocked struct{ scan int64 }

func (blocked errBlocked) Error() string { return disagreementLine(blocked.scan) }

// claim takes over a running scan whose lease lapsed, else the one that waits,
// while the running workers agree on the locations. It returns nil when there
// is nothing to take.
func (scanner *Scanner) claim(ctx context.Context) (*claimed, error) {
	var taken *claimed
	err := pgx.BeginFunc(ctx, scanner.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", scanSerializeLock); err != nil {
			return err
		}
		next, err := claimable(ctx, tx)
		if err != nil || next == nil {
			return err
		}
		disagree, err := scanner.Disagree(ctx, tx)
		if err != nil {
			return err
		}
		if disagree {
			return errBlocked{next.id}
		}
		_, err = tx.Exec(ctx, `UPDATE scans SET state = 'running', worker = $2, started_at = COALESCE(started_at, clock_timestamp()),
			lease_expires_at = clock_timestamp() + make_interval(secs => $3) WHERE id = $1`, next.id, scanner.Worker, leaseTime.Seconds())
		taken = next
		return err
	})
	if err != nil {
		return nil, err
	}
	return taken, nil
}

// claimable locks the scan that may be claimed now. Locking a running one waits
// for a batch in flight.
func claimable(ctx context.Context, tx pgx.Tx) (*claimed, error) {
	var running, lapsed bool
	err := tx.QueryRow(ctx, `SELECT count(*) > 0, COALESCE(bool_or(lease_expires_at < clock_timestamp()), false)
		FROM scans WHERE state = 'running'`).Scan(&running, &lapsed)
	if err != nil || running && !lapsed {
		return nil, err
	}
	query := "SELECT id, trigger, gone FROM scans WHERE state = 'waiting' FOR UPDATE"
	if running {
		query = "SELECT id, trigger, gone FROM scans WHERE state = 'running' AND lease_expires_at < clock_timestamp() FOR UPDATE"
	}
	next := claimed{takenOver: running}
	err = tx.QueryRow(ctx, query).Scan(&next.id, &next.trigger, &next.gone)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &next, nil
}
