package collection

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// commitCheck records the end of a check in one transaction, if it may still
// commit: it holds the lease, and the copy is the one it started from, with
// nothing seen of it since. An overtaken check only gives up its lease.
// record gets the reason the copy held. A commit the database refuses ends the
// check as a fault of our own, which is recorded against nothing. It reports
// whether record's transaction committed.
func (reader *Reader) commitCheck(ctx context.Context, job checkJob, record func(context.Context, pgx.Tx, string) error) bool {
	giveBack := ctx
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	recorded := false
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var reason string
		// A first read's lease is its reading's, looked at below.
		err := tx.QueryRow(ctx, `SELECT COALESCE(reason, '') FROM media_sources
			WHERE id = $1::uuid AND ($6 <> '' OR worker = $2 AND lease_expires_at > clock_timestamp())
				AND changes = $3 AND object_etag = $4 AND content_identity = $5
				AND state = 'present' AND location = $7 AND store_key = $8
			FOR UPDATE`, job.sourceID, reader.Worker, job.changes, job.etag, job.identity, job.firstReading,
			job.location, job.key).Scan(&reason)
		if errors.Is(err, pgx.ErrNoRows) {
			return reader.dropOvertakenCheck(ctx, tx, job)
		}
		if err != nil {
			return err
		}
		if job.firstReading != "" {
			var holds bool
			err := tx.QueryRow(ctx, `SELECT COALESCE(worker = $2 AND lease_expires_at > clock_timestamp(), false)
				FROM readings WHERE id = $1::uuid FOR UPDATE`, job.firstReading, reader.Worker).Scan(&holds)
			if err != nil || !holds {
				return err
			}
		}
		if err := record(ctx, tx, reason); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		slog.Warn("recording the end of a check failed", "location", job.location, "copy", job.sourceID, "error", err)
		reader.abandonCheck(giveBack, job)
		return false
	}
	return recorded
}

// dropOvertakenCheck gives up the leases of a check that must not commit.
func (reader *Reader) dropOvertakenCheck(ctx context.Context, tx pgx.Tx, job checkJob) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid AND worker = $2`, job.sourceID, reader.Worker)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE readings SET worker = NULL, lease_expires_at = NULL,
			retry_at = CASE WHEN EXISTS (SELECT 1 FROM media_sources WHERE id = $3::uuid AND object_etag <> $4)
				THEN clock_timestamp() ELSE retry_at END
		WHERE id = NULLIF($1, '')::uuid AND worker = $2`, job.firstReading, reader.Worker, job.sourceID, job.etag)
	return err
}

// returnFirstReading gives back the reading of a first read that read nothing.
// The attempt is not counted against the content, and the reading is due.
func (reader *Reader) returnFirstReading(ctx context.Context, tx pgx.Tx, job checkJob) error {
	_, err := tx.Exec(ctx, `UPDATE readings SET attempts = attempts - 1, retry_at = clock_timestamp(),
		worker = NULL, lease_expires_at = NULL WHERE id = NULLIF($1, '')::uuid AND worker = $2`, job.firstReading, reader.Worker)
	return err
}

// finishCheck attaches the copy to the reading its content and description name,
// made here if there is none, and commits it as checked at the version the
// check saw, with whatever the check read. Proactive subtitle preparation is
// enqueued inside the same transaction so a published copy is never silently
// dropped on worker termination.
func (reader *Reader) finishCheck(ctx context.Context, job checkJob, found examined) {
	policy := reader.prepPolicyFor(job.location)
	queued := false
	if reader.commitCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, _ string) error {
		if job.recheck && found.readError != nil {
			// The copy keeps what was read before.
			return giveUpRecheck(ctx, tx, job, found)
		}
		target, err := targetReading(ctx, tx, job, found)
		if err != nil {
			return err
		}
		first := target.id == job.firstReading
		switch {
		case found.read && (first || target.state == "waiting" && !target.leased):
			err = reader.storeAttempt(ctx, tx, job, target, found)
		case first:
			// It waits to be read, now that a copy of it is checked.
			err = reader.returnFirstReading(ctx, tx, job)
		default:
			// A new version, or a new copy, makes a reading due, and has one that
			// failed for what may have been the file's doing read again.
			_, err = makeDue(ctx, tx, target.id, target.state)
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid, object_etag = $3, size = $4,
			checked_token = $3, seen_token = $3, scan_token = NULL, missing = false, reason = NULL, attempts = 0, retry_at = NULL,
			worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, job.sourceID, target.id, found.token, found.size); err != nil {
			return err
		}
		queued, err = enqueueProactiveSubtitlesTx(ctx, tx, job.location, policy, job.sourceID)
		return err
	}) && queued {
		notifySubtitleHint(context.WithoutCancel(ctx), reader.Pool)
	}
}

type targetedReading struct {
	heldReading
	id     string
	leased bool
}

// targetReading is the reading that stands for the copy, created as waiting if
// there is none. A first read's own takes the name of what it found, unless
// another has it: of two workers that create one, the loser takes the winner's.
func targetReading(ctx context.Context, tx pgx.Tx, job checkJob, found examined) (targetedReading, error) {
	identity := job.identity
	if found.fingerprint == "" {
		identity = ""
	}
	key := []any{identity, found.fingerprint, job.sourceID, found.token}
	const named = `CASE WHEN $1 <> '' THEN content_identity = $1 AND fingerprint = $2
		ELSE content_identity = '' AND kind = 'video' AND media_source_id = $3::uuid AND token = $4 END`
	_, err := tx.Exec(ctx, `UPDATE readings SET content_identity = $1, fingerprint = $2, media_source_id = $3::uuid, token = $4
		WHERE id = NULLIF($5, '')::uuid AND state = 'waiting' AND fingerprint = ''
			AND NOT EXISTS (SELECT 1 FROM readings WHERE `+named+`)`,
		append(key, job.firstReading)...)
	if err != nil {
		return targetedReading{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, queued_at)
		VALUES ($5, 'video', $1, $2, $3, $4, (SELECT added_at FROM media_sources WHERE id = $3::uuid)) ON CONFLICT DO NOTHING`, append(key, uuid.NewString())...)
	if err != nil {
		return targetedReading{}, err
	}
	var target targetedReading
	err = tx.QueryRow(ctx, `SELECT id::text, state, COALESCE(reason, ''), COALESCE(track_list_id::text, ''), tracks,
			worker IS NOT NULL, attempts
		FROM readings WHERE `+named+` FOR UPDATE`, key...).
		Scan(&target.id, &target.state, &target.reason, &target.trackList, &target.tracks, &target.leased, &target.attempts)
	if err != nil {
		return target, err
	}
	if target.id != job.firstReading {
		// What was leased to read it has nothing to say.
		_, err = tx.Exec(ctx, `DELETE FROM readings r WHERE id = NULLIF($1, '')::uuid
			AND NOT EXISTS (SELECT 1 FROM media_sources WHERE reading_id = r.id)`, job.firstReading)
		if err != nil {
			return target, err
		}
	}
	if identity == "" {
		_, err = tx.Exec(ctx, `UPDATE readings SET unfingerprinted_limit = NULLIF($2, ''), unfingerprinted_revision = $3
			WHERE id = $1::uuid`, target.id, found.ourLimit, limitsRevision())
		return target, err
	}
	return target, noteSeen(ctx, tx, identity)
}

// noteSeen has the copies of content that now has a reading with a fingerprint
// sort as checks. It leaves a copy another transaction holds, a scan that is
// writing it, so that two never wait for each other: a copy left so is still
// claimed, and what it needs is decided from the readings there are.
func noteSeen(ctx context.Context, tx pgx.Tx, identity string) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET seen = true WHERE id IN (
			SELECT id FROM media_sources WHERE content_identity = $1 AND NOT seen AND content_identity <> ''
			FOR UPDATE SKIP LOCKED)`, identity)
	return err
}

// storeAttempt stores what the check's full read of the film came to.
func (reader *Reader) storeAttempt(ctx context.Context, tx pgx.Tx, job checkJob, target targetedReading, found examined) error {
	// A first read's reading has counted its attempts. Any other goes on from
	// those the copy has had, so that what fails is retried no sooner.
	if target.id != job.firstReading {
		target.attempts = job.attempts
		if _, err := tx.Exec(ctx, "UPDATE readings SET attempts = $2, claimed_reader = $3 WHERE id = $1::uuid",
			target.id, job.attempts, readerVersion); err != nil {
			return err
		}
	}
	switch {
	case found.readError != nil:
		reason, limit := readingFailure(found.readError)
		return storeFailure(ctx, tx, job.location, target.id, target.heldReading, reason, limit)
	case found.probe.Picture == nil:
		return storeFailure(ctx, tx, job.location, target.id, target.heldReading, "no-picture", "")
	}
	return storeFacts(ctx, tx, target.id, target.heldReading, found.probe)
}

func giveUpRecheck(ctx context.Context, tx pgx.Tx, job checkJob, found examined) error {
	slog.Warn("a film could not be read again after a limit was raised", "location", job.location, "copy", job.sourceID,
		"error", found.readError)
	_, err := tx.Exec(ctx, `UPDATE readings r SET unfingerprinted_revision = $2 FROM media_sources m
		WHERE m.id = $1::uuid AND r.id = m.reading_id`, job.sourceID, limitsRevision())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE media_sources SET attempts = 0, retry_at = NULL, worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid`, job.sourceID)
	return err
}

// finishCheckFault records on the copy why a check came to nothing. Nothing is
// recorded against the film, and the check is retried.
func (reader *Reader) finishCheckFault(ctx context.Context, job checkJob, reason string) {
	reader.commitCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, before string) error {
		if err := reader.returnFirstReading(ctx, tx, job); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE media_sources SET reason = $2, attempts = $4, claimed_reader = $5,
			retry_at = clock_timestamp() + make_interval(secs => $3), worker = NULL, lease_expires_at = NULL
			WHERE id = $1::uuid`, job.sourceID, reason, retryDelay(job.attempts).Seconds(), job.attempts, readerVersion)
		if err == nil && reason != before {
			slog.Warn("a file could not be checked", "location", job.location, "copy", job.sourceID, "reason", reason,
				"limit", faultLimit(reason))
		}
		return err
	})
}

// leaveToScan leaves a copy whose file now holds other content, seen with
// token, unchecked: only a scan can match it, and one is queued.
func (reader *Reader) leaveToScan(ctx context.Context, job checkJob, token string) {
	reader.commitCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, _ string) error {
		if err := reader.leaveUnchecked(ctx, tx, job); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE media_sources SET missing = false WHERE id = $1::uuid AND missing", job.sourceID); err != nil {
			return err
		}
		queued, err := queueForReplaced(ctx, tx, job.sourceID, token)
		if queued {
			slog.Info("a file was replaced: a scan is queued to check it", "location", job.location, "copy", job.sourceID)
		}
		return err
	})
}

// leaveMissingToScan leaves a copy whose file is no longer there unchecked: only
// a scan can say whether it moved or went, and one is queued.
func (reader *Reader) leaveMissingToScan(ctx context.Context, job checkJob) {
	reader.commitCheck(ctx, job, func(ctx context.Context, tx pgx.Tx, _ string) error {
		if err := reader.leaveUnchecked(ctx, tx, job); err != nil {
			return err
		}
		queued, err := queueForMissingFilm(ctx, tx, job.sourceID)
		if queued {
			slog.Info("a file is no longer there: a scan is queued", "location", job.location, "copy", job.sourceID)
		}
		return err
	})
}

// leaveUnchecked ends a check that only a scan can settle. The copy is looked
// at again after the usual wait.
func (reader *Reader) leaveUnchecked(ctx context.Context, tx pgx.Tx, job checkJob) error {
	if err := reader.returnFirstReading(ctx, tx, job); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE media_sources SET checked_token = NULL, reason = NULL, attempts = $3, claimed_reader = $4,
		retry_at = clock_timestamp() + make_interval(secs => $2), worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid`, job.sourceID, retryDelay(job.attempts).Seconds(), job.attempts, readerVersion)
	return err
}
