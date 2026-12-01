package collection

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

type readingJob struct {
	copyJob
	readingID string
}

// raisedLimitSQL says that a limit this reading hit has been raised since it
// was concluded: one it cut something for, or one that stopped a reread of it.
// $3 is the raised limits.
const raisedLimitSQL = `EXISTS (SELECT 1 FROM unnest(array_append(r.limits_hit, r.failed_limit)) AS hit
	WHERE COALESCE(($3::jsonb ->> hit)::bigint, 0) > r.limits_revision)`

// claimableFromSQL is every film reading that may be attempted now, each with a
// copy to read it from: one checked at the version that is read, in a location
// this worker declares. $1 is those locations, $2 the reader's version, $3 the
// raised limits and $4 the latest raise. A reading is wanted while it waits,
// while an older reader concluded it, after a limit it hit was raised, or while
// its failure is one that is tried again; it is due at once for a reader that
// has not tried it, else at its retry time. Another copy stands in for one the
// store would not give.
const claimableFromSQL = ` FROM readings r JOIN media_sources m ON m.reading_id = r.id
	WHERE r.id = ANY(` + dueReadingsSQL + `)
		AND r.kind = 'video' AND m.state = 'present' AND m.location = ANY($1)
		AND NOT m.unchecked
		AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
			ELSE r.media_source_id = m.id AND r.token = m.object_etag END
		AND (m.retry_at IS NULL OR m.retry_at <= clock_timestamp())
		AND r.worker IS NULL
		AND (r.state = 'waiting' OR r.state = 'read' AND r.reader < $2
			OR r.state = 'failed' AND (r.reader < $2 OR r.retry_at IS NOT NULL)
			OR r.state IN ('read', 'failed') AND ` + raisedLimitSQL + `)
		AND (r.claimed_reader < $2 OR r.retry_at IS NULL OR r.retry_at <= clock_timestamp())`

// claimableSQL picks the next of them. Rereads come after films not read yet.
const claimableSQL = `SELECT m.id::text, r.id::text, m.location, m.store_key, m.object_etag, m.content_identity,
		m.size, m.changes, r.attempts, r.claimed_reader` + claimableFromSQL + `
	ORDER BY r.state = 'read', r.attempts, m.added_at DESC, m.id
	FOR UPDATE OF r SKIP LOCKED LIMIT 1`

// claim takes a reading from the queue, or nil when there is none to take. The
// claim counts the attempt and sets the next retry time, so that a file which
// takes its worker down is left to wait rather than taken again at once.
func (reader *Reader) claim(ctx context.Context) (*readingJob, error) {
	var job *readingJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var next readingJob
		var attempts, claimedBy int
		err := tx.QueryRow(ctx, claimableSQL, reader.queueArguments()...).Scan(&next.sourceID, &next.readingID,
			&next.location, &next.key, &next.etag, &next.identity, &next.size, &next.changes, &attempts, &claimedBy)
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
		if claimedBy < readerVersion {
			attempts = 0
		}
		attempts++
		_, err = tx.Exec(ctx, `UPDATE readings SET attempts = $2, claimed_reader = $3, worker = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			retry_at = clock_timestamp() + make_interval(secs => $6)
			WHERE id = $1::uuid`, next.readingID, attempts, readerVersion, reader.Worker,
			readerLease.Seconds(), retryDelay(attempts).Seconds())
		job = &next
		return err
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// endLapsed records each attempt whose worker stopped renewing its lease
// without a result: reading it failed. Its retry time, set when it was claimed,
// stays. A film that was read keeps what was read.
func (reader *Reader) endLapsed(ctx context.Context) error {
	// A first read's copy is not checked yet, so it is told too, and waits as
	// long as the reading does.
	rows, err := reader.Pool.Query(ctx, `WITH lapsed AS (
			SELECT id, kind, reason, media_source_id, retry_at FROM readings
			WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp()
			FOR UPDATE SKIP LOCKED),
		copies AS (
			UPDATE media_sources m SET reason = 'read-failed', attempts = m.attempts + 1, claimed_reader = $1,
				retry_at = lapsed.retry_at
			FROM lapsed WHERE m.id = lapsed.media_source_id AND lapsed.kind = 'video'
				AND m.checked_token IS DISTINCT FROM m.object_etag)
		UPDATE readings r SET worker = NULL, lease_expires_at = NULL, reason = 'read-failed', failed_limit = NULL,
			state = CASE WHEN r.state = 'read' THEN r.state ELSE 'failed' END
		FROM lapsed WHERE r.id = lapsed.id
		RETURNING r.id::text, lapsed.reason IS DISTINCT FROM 'read-failed'`, readerVersion)
	if err != nil {
		return err
	}
	var readingID string
	var changed bool
	_, err = pgx.ForEachRow(rows, []any{&readingID, &changed}, func() error {
		if changed {
			slog.Warn("a film could not be read: its reading ended without a result", "reading", readingID, "reason", "read-failed")
		}
		return nil
	})
	return err
}

// release gives back an attempt that a stopping worker cut short. It is not
// counted, and the reading is due.
func (reader *Reader) release(ctx context.Context, job readingJob) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	_, err := reader.Pool.Exec(ctx, `UPDATE readings SET attempts = attempts - 1, retry_at = clock_timestamp(),
		worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid AND worker = $2`, job.readingID, reader.Worker)
	if err != nil {
		slog.Warn("giving back a film reading failed", "location", job.location, "reading", job.readingID, "error", err)
	}
}
