package collection

import (
	"context"
	"errors"
	"log/slog"
	"time"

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

// readingWantedSQL says which film readings may be attempted now. $2 is the
// reader's version and $3 the raised limits. A reading is wanted while it
// waits, while an older reader concluded it, after a limit it hit was raised,
// or while its failure is one that is tried again; it is due at once for a
// reader that has not tried it, else at its retry time.
const readingWantedSQL = `r.kind = 'video' AND r.worker IS NULL
		AND (r.state = 'waiting' OR r.state = 'read' AND r.reader < $2
			OR r.state = 'failed' AND (r.reader < $2 OR r.retry_at IS NOT NULL)
			OR r.state IN ('read', 'failed') AND ` + raisedLimitSQL + `)
		AND (r.claimed_reader < $2 OR r.retry_at IS NULL OR r.retry_at <= clock_timestamp())`

// copyWantedSQL says which copy a film reading is read from: one checked at the
// version that is read, in a location this worker declares ($1). Another copy
// stands in for one the store would not give.
const copyWantedSQL = `m.state = 'present' AND m.location = ANY($1)
		AND NOT m.unchecked
		AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
			ELSE r.media_source_id = m.id AND r.token = m.object_etag END
		AND (m.retry_at IS NULL OR m.retry_at <= clock_timestamp())`

// claimableFromSQL is every film reading that may be attempted now, gathered
// from the few that can be due, with $4 the latest raise. Only the question
// whether there is any asks it.
const claimableFromSQL = ` FROM readings r JOIN media_sources m ON m.reading_id = r.id
	WHERE r.id = ANY(` + dueReadingsSQL + `) AND ` + readingWantedSQL + ` AND ` + copyWantedSQL

const claimedReadingSQL = `SELECT holder.id::text, r.id::text, holder.location, holder.store_key, holder.object_etag,
		holder.content_identity, holder.size, holder.changes, r.attempts, r.claimed_reader
	FROM readings r CROSS JOIN LATERAL (
		SELECT m.id, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes
		FROM media_sources m WHERE m.reading_id = r.id AND ` + copyWantedSQL + `
		LIMIT 1) AS holder
	WHERE `

const claimOrderSQL = `
	ORDER BY r.attempts, r.queued_at DESC, r.id
	FOR UPDATE OF r SKIP LOCKED LIMIT 1`

// queuedSQL picks the next film waiting to be read, or failed and tried again.
// It walks readings_queue_idx in the order it claims by and stops at the first
// it can take: its copy is looked for for that reading alone, so that no plan
// starts from the copies.
const queuedSQL = claimedReadingSQL + `r.kind = 'video' AND (r.state = 'waiting' OR r.state = 'failed' AND r.retry_at IS NOT NULL)
		AND (r.content_identity = '' OR r.fingerprint <> '') AND ` + readingWantedSQL + claimOrderSQL

// rereadSQL picks the next film an older reader concluded. It walks
// readings_reread_queue_idx in the order it claims by and stops at the first it
// can take. Films not read yet come first (claim).
const rereadSQL = claimedReadingSQL + `r.kind = 'video' AND ` + olderReaderSQL + ` AND ` + readingWantedSQL + rereadOrderSQL

// readAgainSQL picks the next film this reader read that a store's fault
// interrupted, or that hit a limit raised since. Those an older reader
// concluded come first.
//
// shortcut: this gathers and sorts every reading a raised limit made due, so it
// grows with them; give them a stored claim order, as rereads have, before a
// build first raises a limit.
const readAgainSQL = claimedReadingSQL + `r.id = ANY(` + dueAgainSQL + `) AND ` + readingWantedSQL + claimOrderSQL

// claimQuery is one of the statements a claim tries in turn, with its arguments.
type claimQuery struct {
	sql       string
	arguments []any
}

// claimedReading is the reading a claim picked, with the attempts it has had.
type claimedReading struct {
	readingJob
	attempts, claimedBy int
}

// pick takes the next reading to attempt: a film not read yet, else one to be
// read again. It returns nil when there is none.
func (reader *Reader) pick(ctx context.Context, tx pgx.Tx) (*claimedReading, error) {
	arguments := reader.queueArguments()
	queries := []claimQuery{{queuedSQL, arguments[:3]}, {rereadSQL, arguments[:3]}, {readAgainSQL, arguments}}
	for _, query := range queries {
		var next claimedReading
		err := tx.QueryRow(ctx, query.sql, query.arguments...).Scan(&next.sourceID, &next.readingID,
			&next.location, &next.key, &next.etag, &next.identity, &next.size, &next.changes, &next.attempts, &next.claimedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &next, nil
	}
	return nil, nil
}

// claim takes a reading from the queue, or nil when there is none to take. The
// claim counts the attempt and sets the next retry time, so that a file which
// takes its worker down is left to wait rather than taken again at once.
func (reader *Reader) claim(ctx context.Context) (*readingJob, error) {
	var job *readingJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		next, err := reader.pick(ctx, tx)
		if err != nil || next == nil {
			return err
		}
		disagree, err := reader.Disagree(ctx, tx)
		if err != nil || disagree {
			return err
		}
		attempts := next.attempts
		if next.claimedBy < readerVersion {
			attempts = 0
		}
		attempts++
		_, err = tx.Exec(ctx, `UPDATE readings SET attempts = $2, claimed_reader = $3, worker = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			retry_at = clock_timestamp() + make_interval(secs => $6)
			WHERE id = $1::uuid`, next.readingID, attempts, readerVersion, reader.Worker,
			readerLease.Seconds(), retryDelay(attempts).Seconds())
		job = &next.readingJob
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
			SELECT id, kind, reason, media_source_id, retry_at, content_identity, fingerprint FROM readings
			WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp()
			FOR UPDATE SKIP LOCKED),
		copies AS (
			UPDATE media_sources m SET reason = 'read-failed', attempts = m.attempts + 1, claimed_reader = $1,
				retry_at = lapsed.retry_at
			FROM lapsed WHERE m.id = lapsed.media_source_id AND lapsed.kind = 'video'
				AND lapsed.content_identity <> '' AND lapsed.fingerprint = ''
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
	reader.giveBack(ctx, job, 0)
}

// abandon gives up an attempt that a fault of our own ended. Nothing is recorded
// and the attempt is not counted; the reading waits the shortest retry time, so
// that a fault that lasts doesn't have its film read over and over.
func (reader *Reader) abandon(ctx context.Context, job readingJob) {
	reader.giveBack(ctx, job, readerRetry)
}

// giveBack gives up an attempt's lease without counting it. The reading is due
// after wait.
func (reader *Reader) giveBack(ctx context.Context, job readingJob, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	_, err := reader.Pool.Exec(ctx, `UPDATE readings SET attempts = attempts - 1,
		retry_at = clock_timestamp() + make_interval(secs => $3), worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid AND worker = $2`, job.readingID, reader.Worker, wait.Seconds())
	if err != nil {
		slog.Warn("giving back a film reading failed", "location", job.location, "reading", job.readingID, "error", err)
	}
}
