package collection

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

// heldReading is what a reading and the copy it is read from hold when an
// attempt ends.
type heldReading struct {
	state, reason, trackList string
	tracks                   *media.Reading
	attempts                 int
	copyReason               string
	copyAttempts             int
}

// commit records the end of an attempt in one transaction, if the attempt may
// still commit: it holds the lease, and the copy is the one it started from,
// with nothing seen of it since. An overtaken attempt only gives up its lease.
// A commit the database refuses ends the attempt as a fault of our own, which
// is recorded against nothing. It reports whether record's transaction committed.
func (reader *Reader) commit(ctx context.Context, job readingJob, record func(context.Context, pgx.Tx, heldReading) error) bool {
	giveBack := ctx
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	recorded := false
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		// The copies are locked before the reading, the order a scan writes
		// them in.
		if _, err := tx.Exec(ctx, "SELECT id FROM media_sources WHERE reading_id = $1::uuid ORDER BY id FOR UPDATE", job.readingID); err != nil {
			return err
		}
		var held heldReading
		var leased bool
		err := tx.QueryRow(ctx, `SELECT state, COALESCE(reason, ''), COALESCE(track_list_id::text, ''), tracks, attempts,
				COALESCE(worker = $2 AND lease_expires_at > clock_timestamp(), false)
			FROM readings WHERE id = $1::uuid FOR UPDATE`, job.readingID, reader.Worker).
			Scan(&held.state, &held.reason, &held.trackList, &held.tracks, &held.attempts, &leased)
		if err != nil || !leased {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT COALESCE(reason, ''), attempts FROM media_sources
			WHERE id = $1::uuid AND reading_id = $2::uuid AND object_etag = $3 AND content_identity = $4 AND changes = $5`,
			job.sourceID, job.readingID, job.etag, job.identity, job.changes)
		if err != nil {
			return err
		}
		unchanged := false
		if _, err := pgx.ForEachRow(rows, []any{&held.copyReason, &held.copyAttempts}, func() error {
			unchanged = true
			return nil
		}); err != nil {
			return err
		}
		if !unchanged {
			return dropOvertaken(ctx, tx, job)
		}
		if err := record(ctx, tx, held); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		slog.Warn("recording the end of a film reading failed", "location", job.location, "reading", job.readingID, "error", err)
		reader.abandon(giveBack, job)
		return false
	}
	return recorded
}

// dropOvertaken gives up the lease of an attempt that must not commit. A new
// version of the file makes the reading due.
func dropOvertaken(ctx context.Context, tx pgx.Tx, job readingJob) error {
	_, err := tx.Exec(ctx, `UPDATE readings SET worker = NULL, lease_expires_at = NULL,
			retry_at = CASE WHEN EXISTS (SELECT 1 FROM media_sources WHERE id = $2::uuid AND object_etag <> $3)
				THEN clock_timestamp() ELSE retry_at END
		WHERE id = $1::uuid`, job.readingID, job.sourceID, job.etag)
	return err
}

// finishRead stores everything the attempt read, at once, and enqueues
// proactive subtitle preparation atomically in the same transaction.
func (reader *Reader) finishRead(ctx context.Context, job readingJob, probe library.Probe) {
	locNames := reader.locationNames()
	policies := storagePolicies(reader.Locations)
	queued := false
	if reader.commit(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		if err := storeFacts(ctx, tx, job.readingID, held, probe); err != nil {
			return err
		}
		if err := clearCopyFault(ctx, tx, job); err != nil {
			return err
		}
		var err error
		queued, err = enqueueProactiveForReadingTx(ctx, tx, job.readingID, locNames, policies)
		return err
	}) && queued {
		notifySubtitleHint(context.WithoutCancel(ctx), reader.Pool)
	}
}

// finishFailed records why an attempt read nothing.
func (reader *Reader) finishFailed(ctx context.Context, job readingJob, reason, limit string) {
	reader.commit(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		if err := storeFailure(ctx, tx, job.location, job.readingID, held, reason, limit); err != nil {
			return err
		}
		return clearCopyFault(ctx, tx, job)
	})
}

// clearCopyFault forgets a store's earlier fault with a copy the film has now
// been read from.
func clearCopyFault(ctx context.Context, tx pgx.Tx, job readingJob) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET reason = NULL, attempts = 0, retry_at = NULL
		WHERE id = $1::uuid AND reason IS NOT NULL`, job.sourceID)
	return err
}

func storeFacts(ctx context.Context, tx pgx.Tx, readingID string, held heldReading, probe library.Probe) error {
	found := probe.Reading()
	trackList := uuid.NewString()
	if held.tracks != nil && held.trackList != "" && sameTrackList(*held.tracks, found) {
		trackList = held.trackList
	}
	limits := append([]string{}, probe.Limits...)
	var tracks, chapters []byte
	err := tx.QueryRow(ctx, `UPDATE readings SET state = 'read', reason = NULL, failed_limit = NULL, retry_at = NULL,
		reader = $2, worker = NULL, lease_expires_at = NULL, limits_hit = $3, track_list_id = $4, container = $5,
		length_ms = $6, start_ms = $7, tracks = $8, chapters = $9, keyframes = $10, video_end = $11, image_cues = $12,
		keyframe_state = $13, cue_state = $14, limits_revision = $15, keyframe_limit = NULLIF($16, ''),
		cue_limit = NULLIF($17, ''), picture_start_ms = $18 WHERE id = $1::uuid RETURNING tracks, chapters`,
		readingID, readerVersion, limits, trackList, probe.Container, probe.LengthMs, probe.StartMs, found,
		probe.Chapters, probe.Keyframes, probe.VideoEnd, probe.ImageCues,
		indexState(probe.Keyframes != nil, len(probe.Keyframes), probe.KeyframesOverLimit),
		indexState(probe.ImageCues != nil, len(probe.ImageCues), probe.ImageCuesOverLimit), limitsRevision(),
		probe.KeyframesLimit, probe.ImageCuesLimit, pictureStart(found)).Scan(&tracks, &chapters)
	if err != nil {
		return err
	}
	// What a viewer could not be given is not kept as read.
	if _, _, err := decodeFacts(tracks, chapters); err != nil {
		return storeUndecodable(ctx, tx, readingID, held, err)
	}
	return storePeak(ctx, tx, readingID, probe.Peak)
}

// storeUndecodable records facts that do not decode as a failed read, to be
// tried again. Unlike storeFailure it keeps nothing, read before or not.
func storeUndecodable(ctx context.Context, tx pgx.Tx, readingID string, held heldReading, cause error) error {
	slog.Warn("what was read of a film does not decode as stored", "reading", readingID, "error", cause)
	_, err := tx.Exec(ctx, `UPDATE readings SET state = 'failed', reason = 'read-failed', limits_hit = '{}',
		retry_at = clock_timestamp() + make_interval(secs => $2), track_list_id = NULL, container = NULL,
		length_ms = NULL, start_ms = NULL, tracks = NULL, chapters = NULL, keyframes = NULL, video_end = NULL,
		image_cues = NULL, keyframe_state = NULL, cue_state = NULL, keyframe_limit = NULL, cue_limit = NULL,
		picture_start_ms = NULL, peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL
		WHERE id = $1::uuid`, readingID, retryDelay(held.attempts).Seconds())
	if err != nil {
		return err
	}
	return dropScan(ctx, tx, readingID)
}

// pictureStart is where the reading's picture starts, nil when it has none or
// the probe did not say.
func pictureStart(found media.Reading) *int64 {
	if found.Picture == nil {
		return nil
	}
	return found.Picture.StartMs
}

// storeFailure records why a reading came to nothing. A film that was read
// before keeps what was read then.
func storeFailure(ctx context.Context, tx pgx.Tx, location, readingID string, held heldReading, reason, limit string) error {
	state := "failed"
	if held.state == "read" {
		state = "read"
	}
	// A failure that is tried again gets a retry time, and leaves the reader's
	// version as it was. Any other is concluded by this reader and these limits.
	_, err := tx.Exec(ctx, `UPDATE readings SET state = $2, reason = $3, failed_limit = NULLIF($4, ''),
		limits_hit = CASE WHEN $2 = 'read' THEN limits_hit ELSE array_remove(ARRAY[$4], '') END,
		retry_at = CASE WHEN $5 THEN clock_timestamp() + make_interval(secs => $6) END,
		reader = CASE WHEN $5 THEN reader ELSE $7 END,
		limits_revision = CASE WHEN $5 THEN limits_revision ELSE $8 END,
		worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`,
		readingID, state, reason, limit, retriedOnItsOwn(reason, limit), retryDelay(held.attempts).Seconds(),
		readerVersion, limitsRevision())
	if err == nil && (state != held.state || reason != held.reason) {
		slog.Warn("a film could not be read", "location", location, "reading", readingID, "reason", reason, "limit", limit)
	}
	return err
}

// finishStoreFault records a store's fault on the copy it would not give, never
// on the film: the reading is due for its other copies at once, the attempt is
// not counted against it, and this copy waits for its own retry time.
func (reader *Reader) finishStoreFault(ctx context.Context, job readingJob, reason string) {
	reader.commit(ctx, job, func(ctx context.Context, tx pgx.Tx, held heldReading) error {
		_, err := tx.Exec(ctx, `UPDATE readings SET attempts = attempts - 1, retry_at = clock_timestamp(),
			worker = NULL, lease_expires_at = NULL WHERE id = $1::uuid`, job.readingID)
		if err != nil {
			return err
		}
		return faultCopy(ctx, tx, job, held, reason)
	})
}

// faultCopy records a store's fault on the copy it would not give: the copy
// waits for its own retry time, longer for each fault in a row.
func faultCopy(ctx context.Context, tx pgx.Tx, job readingJob, held heldReading, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET reason = $2, attempts = attempts + 1,
		retry_at = clock_timestamp() + make_interval(secs => $3) WHERE id = $1::uuid`,
		job.sourceID, reason, retryDelay(held.copyAttempts+1).Seconds())
	if err == nil && reason != held.copyReason {
		slog.Warn("a store could not give a film", "location", job.location, "reading", job.readingID, "reason", reason)
	}
	return err
}

func indexState(read bool, entries int, overLimit bool) *string {
	if !read && !overLimit {
		return nil
	}
	state := "read"
	switch {
	case overLimit:
		state = "over-limit"
	case entries == 0:
		state = "none"
	}
	return &state
}
