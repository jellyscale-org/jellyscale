package collection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// leaseTime is how long a scan stays its worker's after the last renewal.
	leaseTime  = 30 * time.Second
	renewEvery = 10 * time.Second
)

var errLeaseLost = errors.New("its lease lapsed, so another worker may take it over")

// lease is a worker's hold on a running scan. Only its holder, with the lease
// unexpired by the database's clock, writes anything of the scan.
type lease struct {
	pool   *pgxpool.Pool
	scan   int64
	worker string
}

// transaction runs write with the scan's row locked and the lease checked, so
// that a takeover waits for it, and a holder that was taken over writes nothing.
func (held lease) transaction(ctx context.Context, write func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, held.pool, func(tx pgx.Tx) error {
		var holds bool
		// The clock is read once the row is locked, however long that took.
		err := tx.QueryRow(ctx, `SELECT state = 'running' AND worker = $2 AND lease_expires_at > clock_timestamp()
			FROM (SELECT state, worker, lease_expires_at FROM scans WHERE id = $1 FOR UPDATE) AS locked`, held.scan, held.worker).Scan(&holds)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !holds {
			return errLeaseLost
		}
		if err != nil {
			return err
		}
		return write(tx)
	})
}

// keep renews the lease, apart from the scan's work, until ctx ends. A lapsed
// lease can't be renewed: lost ends the work.
func (held lease) keep(ctx context.Context, lost context.CancelCauseFunc) {
	ticker := time.NewTicker(renewEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		renewed, err := held.pool.Exec(ctx, `UPDATE scans SET lease_expires_at = clock_timestamp() + make_interval(secs => $3)
			WHERE id = $1 AND worker = $2 AND state = 'running' AND lease_expires_at > clock_timestamp()`,
			held.scan, held.worker, leaseTime.Seconds())
		// A renewal that failed is tried again: the lease says when it is too late.
		if err == nil && renewed.RowsAffected() == 0 {
			lost(errLeaseLost)
			return
		}
	}
}
