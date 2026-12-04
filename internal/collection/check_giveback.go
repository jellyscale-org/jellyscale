package collection

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/safelog"
)

// The ways a check ends with nothing to say about the file.

// uncheckMovedOn unchecks a copy whose recheck saw token, another version than
// it was checked at. The check of that version is due at once.
func (reader *Reader) uncheckMovedOn(ctx context.Context, job checkJob, token string) {
	reader.commitCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, _ string) error {
		if err := reader.returnFirstReading(ctx, tx, job); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE media_sources SET checked_token = NULL, changes = changes + 1, seen_token = $2,
			reason = NULL, attempts = 0, retry_at = NULL, worker = NULL, lease_expires_at = NULL
			WHERE id = $1::uuid`, job.sourceID, token)
		return err
	})
}

// abandonCheck gives up a check that a fault of our own ended. Nothing is
// recorded and the attempt is not counted; the copy waits the shortest retry
// time, so that a fault that lasts doesn't spin the readers.
func (reader *Reader) abandonCheck(ctx context.Context, job checkJob) {
	reader.giveBackCheck(ctx, job, readerRetry)
}

// releaseCheck gives back a check that a stopping worker cut short. It is not
// counted, and the copy is due.
func (reader *Reader) releaseCheck(ctx context.Context, job checkJob) {
	reader.giveBackCheck(ctx, job, 0)
}

// giveBackCheck gives up a check's leases without counting the attempt. The
// copy is due after wait.
func (reader *Reader) giveBackCheck(ctx context.Context, job checkJob, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		// A first read holds no lease on its copy: only a wait is set on it.
		_, err := tx.Exec(ctx, `UPDATE media_sources SET attempts = attempts - (worker IS NOT NULL)::int,
			retry_at = clock_timestamp() + make_interval(secs => $3), worker = NULL, lease_expires_at = NULL
			WHERE id = $1::uuid AND (worker = $2 OR $4 AND worker IS NULL)`,
			job.sourceID, reader.Worker, wait.Seconds(), wait > 0 && job.firstReading != "")
		if err != nil {
			return err
		}
		return reader.returnFirstReading(ctx, tx, job)
	})
	if err != nil {
		slog.Warn("giving back a check failed", "location", job.location, "copy", job.sourceID, "error", causeOf(err), "detail", safelog.Detail(err))
	}
}
