package collection

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// A picture subtitle or a sound file beside a film is read by a worker, with
// the time limits, retries and isolation of a film. What a text subtitle's name
// says is read again here too, for a newer reader.

type besideReadingJob struct {
	besideJob
	readingID, video, checked string
}

// claimableBesideFromSQL is every reading of a file beside a copy that may be
// attempted now, while the file and its copy are checked. Its parameters are
// those of claimableFromSQL.
const claimableBesideFromSQL = ` FROM readings r JOIN side_files s ON s.reading_id = r.id
		JOIN checked_sources m ON m.id = s.media_source_id
	WHERE r.id = ANY(` + dueReadingsSQL + `)
		AND r.kind <> 'video' AND s.checked_token IS NOT NULL AND m.state = 'present' AND m.location = ANY($1)
		AND (s.retry_at IS NULL OR s.retry_at <= clock_timestamp())
		AND r.worker IS NULL
		AND (r.state = 'waiting' OR r.state = 'read' AND r.reader < $2
			OR r.state = 'failed' AND (r.reader < $2 OR r.retry_at IS NOT NULL)
			OR r.state IN ('read', 'failed') AND ` + raisedLimitSQL + `)
		AND (r.claimed_reader < $2 OR r.retry_at IS NULL OR r.retry_at <= clock_timestamp())`

// claimableBesideSQL picks the next of them: with $5 one to be read again.
const claimableBesideSQL = `SELECT s.media_source_id::text, m.location, s.key, s.partner_key, s.changes,
		r.id::text, m.store_key, s.checked_token, r.attempts, r.claimed_reader` + claimableBesideFromSQL + `
		AND (r.state = 'read') = $5
	ORDER BY r.attempts, m.added_at DESC, s.media_source_id, s.key
	FOR UPDATE OF r SKIP LOCKED LIMIT 1`

// claimBeside takes a reading of a file beside a copy: one not read yet, or
// with reread one to be read again. It returns nil when there is none.
func (reader *Reader) claimBeside(ctx context.Context, reread bool) (*besideReadingJob, error) {
	var job *besideReadingJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var next besideReadingJob
		var claimedBy int
		err := tx.QueryRow(ctx, claimableBesideSQL, append(reader.queueArguments(), reread)...).Scan(
			&next.sourceID, &next.location, &next.key, &next.partner, &next.changes,
			&next.readingID, &next.video, &next.checked, &next.attempts, &claimedBy)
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
		_, err = tx.Exec(ctx, `UPDATE readings SET attempts = $2, claimed_reader = $3, worker = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			retry_at = clock_timestamp() + make_interval(secs => $6)
			WHERE id = $1::uuid`, next.readingID, next.attempts, readerVersion, reader.Worker,
			readerLease.Seconds(), retryDelay(next.attempts).Seconds())
		return err
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// besideAttempt is what an attempt at a file beside a copy came to. token is
// the version a failed read was pinned to.
type besideAttempt struct {
	tracks library.BesideTracks
	token  string
}

// readBeside makes one attempt at a claimed reading, and records how it ended.
func (reader *Reader) readBeside(ctx context.Context, job besideReadingJob) {
	attempt, cancel := context.WithTimeout(ctx, readerAttempt)
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	go reader.keep(working, lost, "readings", job.readingID)

	found, err := reader.readBesideFile(working, job)
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.release(record, readingJob{copyJob: copyJob{location: job.location}, readingID: job.readingID})
	case errors.Is(context.Cause(working), errLeaseLost):
		// The reading may be another worker's now.
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		reader.finishBesideFailed(record, job, "over-limit", "time")
	case storeReason(err) != "":
		reader.finishBesideStoreFault(record, job, storeReason(err))
		reader.uncheckBesideChanged(record, job, found.token, err)
	case err != nil:
		reason, limit := readingFailure(err)
		reader.finishBesideFailed(record, job, reason, limit)
	default:
		reader.commitBesideReading(record, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
			if err := storeBesideTracks(ctx, tx, job.readingID, held, found.tracks); err != nil {
				return err
			}
			return clearBesideFault(ctx, tx, job)
		})
	}
}

// readBesideFile reads the claimed file at the versions it was checked at.
func (reader *Reader) readBesideFile(ctx context.Context, job besideReadingJob) (found besideAttempt, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("reading a file beside a film crashed", "location", job.location, "reading", job.readingID,
				"crash", crashed, "stack", string(debug.Stack()))
			err = errCrashed
		}
	}()
	films := reader.films(job.location)
	seen, _, err := library.StatBeside(ctx, films, job.key, job.partner)
	pinned := besidePinned(job)
	found.token = pinned[0]
	if err != nil {
		return found, err
	}
	for position, version := range []string{seen.File.ETag, seen.Partner.ETag} {
		if position < len(pinned) && version != pinned[position] {
			found.token = pinned[position]
			return found, store.ErrChanged
		}
	}
	found.tracks, err = library.ReadBeside(ctx, films, job.video, seen)
	return found, err
}

func (reader *Reader) uncheckBesideChanged(ctx context.Context, job besideReadingJob, token string, err error) {
	if !errors.Is(err, store.ErrChanged) && !errors.Is(err, store.ErrNotFound) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	if err := UncheckBeside(ctx, reader.Pool, job.sourceID, job.key, token); err != nil {
		slog.Warn("unchecking a changed file failed", "location", job.location, "copy", job.sourceID, "error", err)
	}
}

// commitBesideReading records the end of an attempt in one transaction, if it
// holds the lease and nothing has been seen of the file since it was claimed.
func (reader *Reader) commitBesideReading(ctx context.Context, job besideReadingJob, record func(context.Context, pgx.Tx, heldReading) error) {
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT id FROM media_sources WHERE id = $1::uuid FOR UPDATE", job.sourceID); err != nil {
			return err
		}
		unchanged := true
		var copyReason string
		var copyAttempts int
		err := tx.QueryRow(ctx, `SELECT COALESCE(reason, ''), attempts FROM side_files
			WHERE media_source_id = $1::uuid AND key = $2 AND reading_id = $3::uuid AND checked_token = $4 AND changes = $5
			FOR UPDATE`, job.sourceID, job.key, job.readingID, job.checked, job.changes).Scan(&copyReason, &copyAttempts)
		if errors.Is(err, pgx.ErrNoRows) {
			unchanged = false
		} else if err != nil {
			return err
		}
		held := heldReading{copyReason: copyReason, copyAttempts: copyAttempts}
		var leased bool
		err = tx.QueryRow(ctx, `SELECT state, COALESCE(reason, ''), COALESCE(track_list_id::text, ''), tracks, attempts,
				COALESCE(worker = $2 AND lease_expires_at > clock_timestamp(), false)
			FROM readings WHERE id = $1::uuid FOR UPDATE`, job.readingID, reader.Worker).
			Scan(&held.state, &held.reason, &held.trackList, &held.tracks, &held.attempts, &leased)
		if err != nil || !leased {
			return err
		}
		if !unchanged {
			_, err = tx.Exec(ctx, "UPDATE readings SET worker = NULL, lease_expires_at = NULL, retry_at = clock_timestamp() WHERE id = $1::uuid",
				job.readingID)
			return err
		}
		return record(ctx, tx, held)
	})
	if err != nil {
		slog.Warn("recording the end of a reading of a file beside a film failed",
			"location", job.location, "reading", job.readingID, "error", err)
	}
}

func clearBesideFault(ctx context.Context, tx pgx.Tx, job besideReadingJob) error {
	_, err := tx.Exec(ctx, `UPDATE side_files SET reason = NULL, attempts = 0, retry_at = NULL
		WHERE media_source_id = $1::uuid AND key = $2`, job.sourceID, job.key)
	return err
}

func (reader *Reader) finishBesideFailed(ctx context.Context, job besideReadingJob, reason, limit string) {
	reader.commitBesideReading(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		if err := storeFailure(ctx, tx, job.location, job.readingID, held, reason, limit); err != nil {
			return err
		}
		return clearBesideFault(ctx, tx, job)
	})
}

// finishBesideStoreFault records a store's fault with the file, never against
// what it holds: the attempt is not counted, and the file waits its turn.
func (reader *Reader) finishBesideStoreFault(ctx context.Context, job besideReadingJob, reason string) {
	reader.commitBesideReading(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		_, err := tx.Exec(ctx, `UPDATE readings SET attempts = attempts - 1, retry_at = clock_timestamp(),
			worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, job.readingID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE side_files SET reason = $3, attempts = attempts + 1,
			retry_at = clock_timestamp() + make_interval(secs => $4) WHERE media_source_id = $1::uuid AND key = $2`,
			job.sourceID, job.key, reason, retryDelay(held.copyAttempts+1).Seconds())
		if err == nil && reason != held.copyReason {
			slog.Warn("a store could not give a file beside a film", "location", job.location, "reading", job.readingID, "reason", reason)
		}
		return err
	})
}

// besidePinned are the versions a checked file's reads are pinned to: its own,
// and its partner's.
func besidePinned(job besideReadingJob) []string { return strings.Split(job.checked, "\n") }
