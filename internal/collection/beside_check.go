package collection

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// A check of a file beside a film asks the store what it is now. It needs no
// scan: such a file is known by its keys, sizes and versions. Only when it is
// no longer there can nothing but a scan say whether it moved or went.

// The reasons of a file that is no longer there: itself, or its partner.
const (
	besideMissing        = "missing"
	besidePartnerMissing = "missing-partner"
)

// checkBound ends a check before its lease can: it only asks about two files.
const checkBound = readerLease - readerRenew

type besideJob struct {
	sourceID, location, key, partner string
	changes                          int64
	attempts                         int
}

// uncheckedBesideWhereSQL says which unchecked files beside a copy may be
// checked now. $1 is this worker's locations.
const uncheckedBesideWhereSQL = `s.checked_token IS NULL AND m.state = 'present' AND m.location = ANY($1) AND s.worker IS NULL`

// uncheckedBesideFromSQL is every unchecked file beside a copy that may be
// checked now. The retry time is one expression, which side_files_unchecked_idx
// bounds. Only the question whether there is any asks it.
const uncheckedBesideFromSQL = ` FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
	WHERE ` + uncheckedBesideWhereSQL + `
		AND COALESCE(s.retry_at, '-infinity') <= statement_timestamp()`

// uncheckedBesideSQL picks the next of them. It walks side_files_claim_idx in
// the order it claims by and stops at the first it can take; the retry time is
// held to the clock, which no index can bound.
const uncheckedBesideSQL = `SELECT s.media_source_id::text, m.location, s.key, s.partner_key, s.changes, s.attempts
	FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
	WHERE ` + uncheckedBesideWhereSQL + `
		AND (s.retry_at IS NULL OR s.retry_at <= clock_timestamp())
	ORDER BY s.attempts, s.queued_at DESC, s.media_source_id, s.key
	FOR UPDATE OF s SKIP LOCKED LIMIT 1`

// claimBesideCheck takes an unchecked file beside a copy, or nil when there is
// none to take.
func (reader *Reader) claimBesideCheck(ctx context.Context) (*besideJob, error) {
	var job *besideJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var next besideJob
		err := tx.QueryRow(ctx, uncheckedBesideSQL, reader.locationNames()).
			Scan(&next.sourceID, &next.location, &next.key, &next.partner, &next.changes, &next.attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		disagree, err := reader.Disagree(ctx, tx)
		if err != nil || disagree {
			return err
		}
		next.attempts++
		job = &next
		_, err = tx.Exec(ctx, `UPDATE side_files SET attempts = $3, worker = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			retry_at = clock_timestamp() + make_interval(secs => $6)
			WHERE media_source_id = $1::uuid AND key = $2`, next.sourceID, next.key, next.attempts, reader.Worker,
			readerLease.Seconds(), retryDelay(next.attempts).Seconds())
		return err
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// checkBeside makes one attempt at a claimed file, and records how it ended.
func (reader *Reader) checkBeside(ctx context.Context, job besideJob) {
	attempt, cancel := context.WithTimeout(ctx, checkBound)
	defer cancel()
	seen, missing, err := library.StatBeside(attempt, reader.films(job.location), job.key, job.partner)
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.releaseBesideCheck(record, job, 0)
	case errors.Is(err, store.ErrNotFound):
		reason := besideMissing
		if missing != job.key {
			reason = besidePartnerMissing
		}
		reader.commitBesideCheck(record, job, func(ctx context.Context, tx pgx.Tx, before string) error {
			return leaveBesideToScan(ctx, tx, job, reason)
		})
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		reader.finishBesideFault(record, job, "over-limit")
	case err != nil:
		reader.finishBesideFault(record, job, cmp.Or(storeReason(err), "read-failed"))
	default:
		policy := reader.prepPolicyFor(job.location)
		queued := false
		if reader.commitBesideCheck(record, job, func(ctx context.Context, tx pgx.Tx, _ string) error {
			if err := attachBeside(ctx, tx, job.sourceID, seen); err != nil {
				return err
			}
			if library.IsTextBeside(job.key) {
				var err error
				queued, err = enqueueProactiveBesideTx(ctx, tx, job.location, policy, job.sourceID, job.key)
				return err
			}
			return nil
		}) && queued {
			notifySubtitleHint(record, reader.Pool)
		}
	}
}

// commitBesideCheck records the end of a check in one transaction, if it holds
// the lease and nothing has been seen of the file since it was claimed. record
// gets the reason the file held. A commit the database refuses ends the check as
// a fault of our own, which is recorded against nothing. It reports whether
// record's transaction committed.
func (reader *Reader) commitBesideCheck(ctx context.Context, job besideJob, record func(context.Context, pgx.Tx, string) error) bool {
	giveBack := ctx
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	recorded := false
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT id FROM media_sources WHERE id = $1::uuid FOR UPDATE", job.sourceID); err != nil {
			return err
		}
		var reason string
		err := tx.QueryRow(ctx, `SELECT COALESCE(reason, '') FROM side_files
			WHERE media_source_id = $1::uuid AND key = $2 AND worker = $3 AND lease_expires_at > clock_timestamp()
				AND changes = $4 FOR UPDATE`, job.sourceID, job.key, reader.Worker, job.changes).Scan(&reason)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = tx.Exec(ctx, `UPDATE side_files SET worker = NULL, lease_expires_at = NULL
				WHERE media_source_id = $1::uuid AND key = $2 AND worker = $3`, job.sourceID, job.key, reader.Worker)
			return err
		}
		if err != nil {
			return err
		}
		if err := record(ctx, tx, reason); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		slog.Warn("recording the end of a check failed", "location", job.location, "copy", job.sourceID, "error", err)
		// A database that refuses the record is given the same minute as a refused read.
		reader.releaseBesideCheck(giveBack, job, readerRetry)
		return false
	}
	return recorded
}

func leaveBesideToScan(ctx context.Context, tx pgx.Tx, job besideJob, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE side_files SET reason = $3, worker = NULL, lease_expires_at = NULL
		WHERE media_source_id = $1::uuid AND key = $2`, job.sourceID, job.key, reason)
	if err != nil {
		return err
	}
	queued, err := queueForMissing(ctx, tx, job.sourceID, job.key)
	if queued {
		slog.Info("a file beside a film is no longer there: a scan is queued", "location", job.location, "copy", job.sourceID)
	}
	return err
}

// finishBesideFault records why a check came to nothing, which is retried and
// queues no scan.
func (reader *Reader) finishBesideFault(ctx context.Context, job besideJob, reason string) {
	reader.commitBesideCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, before string) error {
		_, err := tx.Exec(ctx, `UPDATE side_files SET reason = $3, worker = NULL, lease_expires_at = NULL
			WHERE media_source_id = $1::uuid AND key = $2`, job.sourceID, job.key, reason)
		if err == nil && reason != before {
			slog.Warn("a file beside a film could not be checked", "location", job.location, "copy", job.sourceID, "reason", reason,
				"limit", faultLimit(reason))
		}
		return err
	})
}

// releaseBesideCheck gives back a check that a stopping worker cut short, or whose
// record the database refused, to be tried again after wait.
func (reader *Reader) releaseBesideCheck(ctx context.Context, job besideJob, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	_, err := reader.Pool.Exec(ctx, `UPDATE side_files SET attempts = attempts - 1, retry_at = clock_timestamp() + make_interval(secs => $4),
		worker = NULL, lease_expires_at = NULL WHERE media_source_id = $1::uuid AND key = $2 AND worker = $3`,
		job.sourceID, job.key, reader.Worker, wait.Seconds())
	if err != nil {
		slog.Warn("giving back a check failed", "location", job.location, "copy", job.sourceID, "error", err)
	}
}

// endLapsedBesideChecks records each check of a file beside a film whose worker
// ended without a result. Its retry time stays.
func (reader *Reader) endLapsedBesideChecks(ctx context.Context) error {
	tag, err := reader.Pool.Exec(ctx, `UPDATE side_files SET worker = NULL, lease_expires_at = NULL, reason = 'read-failed'
		WHERE (media_source_id, key) IN (SELECT media_source_id, key FROM side_files
			WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp() FOR UPDATE SKIP LOCKED)`)
	if err == nil && tag.RowsAffected() > 0 {
		slog.Warn("a file beside a film could not be checked: its check ended without a result", "reason", "read-failed")
	}
	return err
}
