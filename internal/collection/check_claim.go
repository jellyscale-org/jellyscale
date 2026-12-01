package collection

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// copyJob is the copy an attempt reads, as it was when the attempt was claimed.
type copyJob struct {
	sourceID, location, key, etag, identity string
	size, changes                           int64
}

type checkJob struct {
	copyJob
	attempts int // The copy's, this one included.
	// firstReading is set for content that has no fingerprinted reading, which
	// is read in full: the reading that holds the attempt's lease, as a read's
	// does, and takes what it reads. It says nothing of the film until then.
	// Any other check holds its copy's lease.
	firstReading string
	// recheck is a check of a checked copy that a raised limit may now let us
	// fingerprint. The copy stays in use meanwhile.
	recheck bool
}

// claimLock makes claims of checks take turns, so that two never start the
// first read of one content at once.
const claimLock = 0x6A735F636865636B

// copyDueSQL says that a copy's check is due: its retry time has come, or an
// older reader than this one was the last to try it.
const copyDueSQL = `(m.retry_at IS NULL OR m.retry_at <= clock_timestamp() OR m.claimed_reader BETWEEN 1 AND $2 - 1)`

// seenSQL says whether a reading with a fingerprint is of this copy's content.
// It is a scalar subquery so that the planner looks the content up for the one
// copy asked about, and doesn't gather every fingerprinted reading to hash.
const seenSQL = `(m.content_identity <> '' AND COALESCE((SELECT true FROM readings k
	WHERE k.content_identity = m.content_identity AND k.content_identity <> '' AND k.fingerprint <> '' LIMIT 1), false))`

// uncheckedWhereSQL says which unchecked copies a reader may check now, while
// nobody is reading its content for the first time. $1 is this worker's
// locations and $2 the reader's version. The retry time is held to the clock,
// which no index can bound, so that a claim walks its own index.
const uncheckedWhereSQL = `m.unchecked AND m.state = 'present' AND m.location = ANY($1)
		AND r.state IS DISTINCT FROM 'unsupported' AND m.worker IS NULL
		AND ` + copyDueSQL + `
		AND NOT EXISTS (SELECT 1 FROM readings first WHERE first.worker IS NOT NULL
			AND first.fingerprint = ''
			AND CASE WHEN m.content_identity <> '' THEN first.content_identity = m.content_identity
				ELSE first.content_identity = '' AND first.media_source_id = m.id END)`

// uncheckedFromSQL is every unchecked copy a reader may check now, gathered
// from the few that can be due. Only the question whether there is any asks it.
const uncheckedFromSQL = ` FROM media_sources m LEFT JOIN readings r ON r.id = m.reading_id
	WHERE m.id = ANY(` + dueCopiesSQL + `) AND ` + uncheckedWhereSQL

// uncheckedSQL picks the next of them to check, of content that has a reading
// if $3 is true and else of content never seen. It walks media_sources_claim_idx
// in the order it claims by and stops at the first it can take. The stored
// class only orders: whether the check reads in full is decided from the
// readings there are, so a stale one never leaves a copy out of both claims.
const uncheckedSQL = `SELECT m.id::text, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes,
		m.attempts, m.claimed_reader, NOT ` + seenSQL + `
	FROM media_sources m LEFT JOIN readings r ON r.id = m.reading_id
	WHERE m.seen = $3 AND ` + uncheckedWhereSQL + `
	ORDER BY m.attempts, m.added_at DESC, m.id
	FOR UPDATE OF m SKIP LOCKED LIMIT 1`

// recheckFromSQL is every checked copy that has no fingerprint because of a
// limit of ours that has been raised since, and is due to be checked again. $3
// is the raised limits and $4 the latest raise.
//
// shortcut: a claim of these gathers and sorts every copy a raised limit made
// due, so it grows with them; give them a stored claim order, as the unchecked
// copies have, before a build first raises a limit.
const recheckFromSQL = ` FROM media_sources m JOIN readings r ON r.id = m.reading_id
	WHERE r.id = ANY(ARRAY(SELECT id FROM readings
			WHERE unfingerprinted_limit IS NOT NULL AND content_identity = '' AND unfingerprinted_revision < $4))
		AND NOT m.unchecked AND m.state = 'present' AND m.location = ANY($1)
		AND r.content_identity = '' AND COALESCE(($3::jsonb ->> r.unfingerprinted_limit)::bigint, 0) > r.unfingerprinted_revision
		AND m.worker IS NULL
		AND ` + copyDueSQL

const recheckSQL = `SELECT m.id::text, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes,
		m.attempts, m.claimed_reader, false` + recheckFromSQL + `
	ORDER BY m.attempts, m.added_at DESC, m.id
	FOR UPDATE OF m SKIP LOCKED LIMIT 1`

// claimCheck takes a copy of content that has a reading and is due for a check:
// an unchecked one, or with recheck a checked one due to be checked again.
func (reader *Reader) claimCheck(ctx context.Context, recheck bool) (*checkJob, error) {
	if recheck {
		return reader.claimCopy(ctx, true, recheckSQL, reader.locationNames(), readerVersion, raisedLimits, limitsRevision())
	}
	return reader.claimCopy(ctx, false, uncheckedSQL, reader.locationNames(), readerVersion, true)
}

// claimFirstRead takes a copy of content never seen, which its check reads in
// full.
func (reader *Reader) claimFirstRead(ctx context.Context) (*checkJob, error) {
	return reader.claimCopy(ctx, false, uncheckedSQL, reader.locationNames(), readerVersion, false)
}

// claimCopy takes the copy query picks, and returns nil when there is none. The
// claim counts the attempt and sets the next retry time.
func (reader *Reader) claimCopy(ctx context.Context, recheck bool, query string, args ...any) (*checkJob, error) {
	var job *checkJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(claimLock)); err != nil {
			return err
		}
		next := checkJob{recheck: recheck}
		var claimedBy int
		var firstRead bool
		err := tx.QueryRow(ctx, query, args...).Scan(&next.sourceID, &next.location, &next.key, &next.etag,
			&next.identity, &next.size, &next.changes, &next.attempts, &claimedBy, &firstRead)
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
			next.attempts = 0
		}
		next.attempts++
		job = &next
		if firstRead {
			next.firstReading, err = reader.leaseFirstReading(ctx, tx, next.copyJob)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE media_sources SET attempts = $2, claimed_reader = $3, worker = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			retry_at = clock_timestamp() + make_interval(secs => $6)
			WHERE id = $1::uuid`, next.sourceID, next.attempts, readerVersion, reader.Worker,
			readerLease.Seconds(), retryDelay(next.attempts).Seconds())
		return err
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// firstReadingSQL names the reading a first read of a copy leases: the one of
// its content that has no fingerprint, or its own for a mostly blank file.
const firstReadingSQL = `CASE WHEN $1 <> '' THEN content_identity = $1 AND fingerprint = ''
	ELSE content_identity = '' AND kind = 'video' AND media_source_id = $2::uuid AND token = $3 END`

// leaseFirstReading claims that reading, made here if there is none. It counts
// the attempts at reading the content.
func (reader *Reader) leaseFirstReading(ctx context.Context, tx pgx.Tx, job copyJob) (id string, err error) {
	_, err = tx.Exec(ctx, `INSERT INTO readings (id, kind, content_identity, media_source_id, token, queued_at)
		VALUES ($1, 'video', $2, $3, $4, (SELECT added_at FROM media_sources WHERE id = $3::uuid)) ON CONFLICT DO NOTHING`, uuid.NewString(), job.identity, job.sourceID, job.etag)
	if err != nil {
		return "", err
	}
	var attempts int
	err = tx.QueryRow(ctx, `UPDATE readings SET claimed_reader = $4, worker = $5, media_source_id = $2::uuid,
			attempts = CASE WHEN claimed_reader < $4 THEN 1 ELSE attempts + 1 END,
			lease_expires_at = clock_timestamp() + make_interval(secs => $6)
		WHERE `+firstReadingSQL+` RETURNING id::text, attempts`,
		job.identity, job.sourceID, job.etag, readerVersion, reader.Worker, readerLease.Seconds()).Scan(&id, &attempts)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE readings SET retry_at = clock_timestamp() + make_interval(secs => $2)
		WHERE id = $1::uuid`, id, retryDelay(attempts).Seconds())
	return id, err
}

// endLapsedChecks records each check whose worker stopped renewing its lease
// without a result: reading the file failed. Its retry time stays.
func (reader *Reader) endLapsedChecks(ctx context.Context) error {
	rows, err := reader.Pool.Query(ctx, `WITH lapsed AS (
			SELECT id, reason FROM media_sources WHERE worker IS NOT NULL AND lease_expires_at < clock_timestamp()
			FOR UPDATE SKIP LOCKED)
		UPDATE media_sources m SET worker = NULL, lease_expires_at = NULL, reason = 'read-failed'
		FROM lapsed WHERE m.id = lapsed.id
		RETURNING m.id::text, m.location, lapsed.reason IS DISTINCT FROM 'read-failed'`)
	if err != nil {
		return err
	}
	var sourceID, location string
	var changed bool
	_, err = pgx.ForEachRow(rows, []any{&sourceID, &location, &changed}, func() error {
		if changed {
			slog.Warn("a file could not be checked: its check ended without a result",
				"location", location, "copy", sourceID, "reason", "read-failed")
		}
		return nil
	})
	return err
}
