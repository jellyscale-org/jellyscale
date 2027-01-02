package collection

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

const (
	// dvBackfillInterval paces background Dolby Vision Profile 7 classification
	// so idle workers fill legacy readings without churning Postgres or storage.
	dvBackfillInterval = 15 * time.Second
	// dvBackfillBatchSize caps how many readings one tick processes before
	// waiting for the next interval.
	dvBackfillBatchSize = 4
	// dvBackfillProbeTimeout bounds one first-frame ffprobe run.
	dvBackfillProbeTimeout = 30 * time.Second
	// dvBackfillMaxAttempts bounds repeated completed file-level ffprobe
	// failures before settling a reading permanently as "unknown".
	dvBackfillMaxAttempts = 3
	dvBackfillBaseBackoff = time.Minute
	dvBackfillMaxBackoff  = 24 * time.Hour
	// dvBackfillLockKey serializes Profile 7 backfill across worker replicas
	// without holding a Postgres transaction open while ffprobe runs.
	dvBackfillLockKey = "dv-p7-backfill"
)

type dvBackfillRetry struct {
	attempts int
	until    time.Time
}

// dvBackfillState tracks in-process backoff only for non-store probe failures
// (store faults are recorded durably on media_sources via faultCopy so all
// replicas share backoff and copy failover works across locations).
type dvBackfillState struct {
	retries map[string]dvBackfillRetry
}

func (s *dvBackfillState) skipIDs(now time.Time) []string {
	var skip []string
	for id, entry := range s.retries {
		switch {
		case now.Before(entry.until):
			skip = append(skip, id)
		case now.Sub(entry.until) > 2*dvBackfillMaxBackoff:
			delete(s.retries, id)
		}
	}
	return skip
}

func (s *dvBackfillState) clear(id string) {
	delete(s.retries, id)
}

func (s *dvBackfillState) recordFailure(id string, now time.Time) int {
	if s.retries == nil {
		s.retries = map[string]dvBackfillRetry{}
	}
	entry := s.retries[id]
	entry.attempts++
	entry.until = now.Add(dvBackfillDelay(entry.attempts))
	s.retries[id] = entry
	return entry.attempts
}

func dvBackfillDelay(attempts int) time.Duration {
	delay := dvBackfillBaseBackoff
	for range min(max(attempts-1, 0), 11) {
		delay = min(delay*2, dvBackfillMaxBackoff)
	}
	return delay
}

type dvBackfillJob struct {
	copyJob
	readingID    string
	pictureIndex int
}

// dvBackfillBusySQL reports whether eligible higher-priority work or active
// playback is running right now. Deferred (future retry_at), exhausted, or
// permanently blocked rows are ignored so they cannot starve backfill. Every
// EXISTS is index-backed.
// $1 is the declared location names, $2 the priority below which a subtitle job
// counts (subtitlePriorityBackfill for this fill), and $3 is scanAttempts.
const dvBackfillBusySQL = `SELECT
	EXISTS (SELECT 1 FROM playbacks
		WHERE ended_at IS NULL AND NOT paused AND reported_at > now() - interval '2 minutes')
	OR EXISTS (SELECT 1 FROM transcode_jobs
		WHERE NOT prepare
		  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
	OR EXISTS (SELECT 1 FROM subtitle_jobs
		WHERE priority < $2 AND kind <> 'chapters'
		  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
	OR EXISTS (SELECT 1 FROM readings
		WHERE worker IS NOT NULL AND lease_expires_at > now())
	OR EXISTS (SELECT 1 FROM readings r
		WHERE r.kind = 'video' AND r.state = 'waiting' AND r.worker IS NULL
		  AND (r.content_identity = '' OR r.fingerprint <> '')
		  AND (r.retry_at IS NULL OR r.retry_at <= now())
		  AND EXISTS (SELECT 1 FROM media_sources m WHERE m.reading_id = r.id AND ` + copyWantedSQL + `))
	OR EXISTS (SELECT 1 FROM media_sources
		WHERE unchecked AND state = 'present' AND location = ANY($1::text[])
		  AND ((worker IS NULL AND (retry_at IS NULL OR retry_at <= now()))
		       OR (worker IS NOT NULL AND lease_expires_at > now())))
	OR EXISTS (SELECT 1 FROM peak_scans s
		JOIN readings r ON r.id = s.id
		WHERE s.reason IS NULL AND s.worker IS NULL AND s.attempts < $3
		  AND (s.retry_at IS NULL OR s.retry_at <= now())
		  AND r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false
		  AND EXISTS (SELECT 1 FROM media_sources m WHERE m.reading_id = r.id AND ` + copyWantedSQL + `))`

// dvBackfillPickSQL selects one read Dolby Vision Profile 7 reading whose
// enhancementLayer is absent or empty (backed by readings_dv_p7_backfill_idx),
// preferring a local disk copy ($2) over object storage ($1) when both exist
// and skipping IDs in non-store backoff ($3).
const dvBackfillPickSQL = `SELECT holder.id::text, r.id::text, holder.location, holder.store_key, holder.object_etag,
		holder.content_identity, holder.size, holder.changes,
		pic.idx
	FROM readings r
	CROSS JOIN LATERAL (
		SELECT CASE
			WHEN jsonb_typeof(r.tracks -> 'picture' -> 'index') = 'number'
			 AND (r.tracks -> 'picture' ->> 'index') ~ '^[0-9]+$'
			THEN (r.tracks -> 'picture' ->> 'index')::int
		END AS idx
	) AS pic
	CROSS JOIN LATERAL (
		SELECT m.id, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes
		FROM media_sources m
		WHERE m.reading_id = r.id AND ` + copyWantedSQL + `
		ORDER BY COALESCE(m.location = ANY($2::text[]), false) DESC, m.added_at, m.id
		LIMIT 1
	) AS holder
	WHERE r.kind = 'video'
	  AND r.state = 'read'
	  AND r.worker IS NULL
	  AND jsonb_typeof(r.tracks -> 'picture' -> 'dolbyVision') = 'object'
	  AND r.tracks -> 'picture' -> 'dolbyVision' -> 'profile' = '7'::jsonb
	  AND COALESCE(r.tracks -> 'picture' -> 'dolbyVision' ->> 'enhancementLayer', '') = ''
	  AND pic.idx IS NOT NULL
	  AND NOT (r.id = ANY(COALESCE($3::uuid[], '{}'::uuid[])))
	ORDER BY r.queued_at DESC, r.id
	LIMIT 1`

// backfillDolbyVisionP7 fills enhancementLayer on pre-upgrade Dolby Vision
// Profile 7 readings in the background without triggering a library-wide rescan.
func (reader *Reader) backfillDolbyVisionP7(ctx context.Context) {
	if len(reader.Locations) == 0 {
		return
	}
	ticker := time.NewTicker(dvBackfillInterval)
	defer ticker.Stop()
	var state dvBackfillState
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for range dvBackfillBatchSize {
			if ctx.Err() != nil {
				return
			}
			worked, err := reader.backfillDolbyVisionP7Once(ctx, &state)
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("backfilling Dolby Vision Profile 7 enhancement layer failed", "error", err)
				}
				break
			}
			if !worked {
				break
			}
		}
	}
}

type dvBackfillErrorAction int

const (
	dvActionSettleNow    dvBackfillErrorAction = iota // deterministic file/data failure -> settle "unknown" immediately
	dvActionStoreFault                                // store fault -> faultCopy (+ uncheckChanged on ErrChanged)
	dvActionRetryForever                              // timeout, stall, memory, signal kill, disk full -> exponential backoff, never poison
	dvActionRetryBounded                              // completed ffprobe FileFailure -> retry up to dvBackfillMaxAttempts, then settle "unknown"
)

// classifyDVP7Error separates environmental/transient failures (which must
// never permanently poison valid MEL/FEL readings as "unknown") from store
// faults (which back off on media_sources for failover and cross-replica
// durability) and deterministic file/data failures.
func classifyDVP7Error(err error, timedOut bool) dvBackfillErrorAction {
	if storeReason(err) != "" {
		return dvActionStoreFault
	}
	if timedOut || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return dvActionRetryForever
	}
	if errors.Is(err, library.ErrInvalidData) {
		return dvActionSettleNow
	}
	var limit namedLimit
	if errors.As(err, &limit) {
		if retriedOnItsOwn("over-limit", limit.Limit()) {
			return dvActionRetryForever
		}
		return dvActionSettleNow
	}
	if mediatool.FileFailure(err) {
		return dvActionRetryBounded
	}
	return dvActionRetryForever
}

// backfillDolbyVisionP7Once attempts to classify at most one pre-upgrade Dolby
// Vision Profile 7 reading. It returns worked=true when it inspected a reading
// (whether classified or backed off on a failing candidate), so a caller drains
// past failing items without busy-looping when idle or busy.
func (reader *Reader) backfillDolbyVisionP7Once(ctx context.Context, state *dvBackfillState) (bool, error) {
	if len(reader.Locations) == 0 {
		return false, nil
	}
	if state == nil {
		state = &dvBackfillState{}
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, recordBound)
	lock, locked, err := db.TryLock(lockCtx, reader.Pool, dvBackfillLockKey)
	cancelLock()
	if err != nil || !locked {
		return false, err
	}
	defer lock.Release()

	conn := lock.Conn()
	job, err := reader.pickDVP7Backfill(ctx, conn, state.skipIDs(time.Now()))
	if err != nil || job == nil {
		return false, err
	}
	films := reader.films(job.location)
	if films == nil {
		state.recordFailure(job.readingID, time.Now())
		return true, nil
	}

	probeCtx, cancelProbe := context.WithTimeout(ctx, dvBackfillProbeTimeout)
	layer, probeErr := reader.probeDVP7Layer(probeCtx, films, *job)
	timedOut := errors.Is(probeCtx.Err(), context.DeadlineExceeded)
	cancelProbe()
	if ctx.Err() != nil {
		return false, nil
	}
	if probeErr != nil {
		return reader.handleDVP7BackfillError(ctx, conn, state, *job, probeErr, timedOut)
	}
	if _, err := reader.commitDVP7LayerOn(ctx, conn, *job, layer); err != nil {
		return false, err
	}
	state.clear(job.readingID)
	return true, nil
}

func (reader *Reader) pickDVP7Backfill(ctx context.Context, conn *pgx.Conn, skip []string) (*dvBackfillJob, error) {
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	locations := reader.locationNames()
	disk := reader.diskLocationNames()
	var job *dvBackfillJob
	err := pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		if reader.Disagree != nil {
			disagree, err := reader.Disagree(bounded, tx)
			if err != nil || disagree {
				return err
			}
		}
		var busy bool
		if err := tx.QueryRow(bounded, dvBackfillBusySQL, locations, subtitlePriorityBackfill, scanAttempts).Scan(&busy); err != nil || busy {
			return err
		}
		var next dvBackfillJob
		err := tx.QueryRow(bounded, dvBackfillPickSQL, locations, disk, skip).Scan(
			&next.sourceID, &next.readingID, &next.location, &next.key, &next.etag,
			&next.identity, &next.size, &next.changes, &next.pictureIndex,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		job = &next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

func (reader *Reader) probeDVP7Layer(ctx context.Context, films store.Store, job dvBackfillJob) (layer string, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("classifying Dolby Vision Profile 7 layer crashed",
				"location", job.location, "reading", job.readingID,
				"crash", crashed, "stack", string(debug.Stack()))
			err = errCrashed
		}
	}()
	object := store.Object{Key: job.key, Size: job.size, ETag: job.etag}
	return library.ReadDolbyVisionP7Layer(ctx, films, object, job.pictureIndex)
}

func (reader *Reader) handleDVP7BackfillError(ctx context.Context, conn *pgx.Conn, state *dvBackfillState, job dvBackfillJob, probeErr error, timedOut bool) (bool, error) {
	switch classifyDVP7Error(probeErr, timedOut) {
	case dvActionStoreFault:
		reason := storeReason(probeErr)
		if err := reader.recordFillStoreFault(ctx, conn, job.copyJob, job.readingID, reason, errors.Is(probeErr, store.ErrChanged)); err != nil {
			return false, err
		}
		slog.Warn("skipping Dolby Vision Profile 7 backfill: store error",
			"location", job.location, "reading", job.readingID, "copy", job.sourceID, "reason", reason, "error", probeErr)
		return true, nil

	case dvActionRetryForever:
		attempts := state.recordFailure(job.readingID, time.Now())
		slog.Warn("backing off Dolby Vision Profile 7 backfill after transient error",
			"location", job.location, "reading", job.readingID, "attempts", attempts, "timedOut", timedOut, "error", probeErr)
		return true, nil

	case dvActionRetryBounded:
		attempts := state.recordFailure(job.readingID, time.Now())
		if attempts < dvBackfillMaxAttempts {
			slog.Warn("retrying Dolby Vision Profile 7 backfill later",
				"location", job.location, "reading", job.readingID, "attempts", attempts, "error", probeErr)
			return true, nil
		}
	}

	// Deterministic file failure or exhausted completed file failures: settle
	// permanently to "unknown" so the file cannot loop forever.
	if _, err := reader.commitDVP7LayerOn(ctx, conn, job, media.DolbyVisionUnknown); err != nil {
		return false, err
	}
	state.clear(job.readingID)
	slog.Warn("settled Dolby Vision Profile 7 enhancement layer as unknown",
		"location", job.location, "reading", job.readingID, "error", probeErr)
	return true, nil
}

// recordFillStoreFault records a per-copy store fault on media_sources using
// faultCopy (and unchecks the copy when the store reported ErrChanged) so
// copyWantedSQL fails over to any healthy secondary copy and backoff persists
// across replicas and restarts.
func (reader *Reader) recordFillStoreFault(ctx context.Context, conn *pgx.Conn, job copyJob, readingID, reason string, changed bool) error {
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	rjob := readingJob{copyJob: job, readingID: readingID}
	return pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		var held heldReading
		err := tx.QueryRow(bounded, `SELECT COALESCE(reason, ''), attempts FROM media_sources
			WHERE id = $1::uuid AND reading_id = $2::uuid AND object_etag = $3 AND content_identity = $4 AND changes = $5
			FOR UPDATE`, job.sourceID, readingID, job.etag, job.identity, job.changes).
			Scan(&held.copyReason, &held.copyAttempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := faultCopy(bounded, tx, rjob, held, reason); err != nil {
			return err
		}
		if changed {
			_, err = tx.Exec(bounded, `UPDATE media_sources SET checked_token = NULL, changes = changes + 1
				WHERE id = $1::uuid AND (checked_token IS NULL OR checked_token = $2)`, job.sourceID, job.etag)
			return err
		}
		return nil
	})
}

// commitDVP7Layer writes enhancementLayer in place while preserving readings.id,
// items.id, media_sources.id, track_list_id, and all track/history state.
// Locks are taken in reading_commit.go order: media_sources then readings.
func (reader *Reader) commitDVP7Layer(ctx context.Context, job dvBackfillJob, layer string) (bool, error) {
	conn, err := reader.Pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	return reader.commitDVP7LayerOn(ctx, conn.Conn(), job, layer)
}

func (reader *Reader) commitDVP7LayerOn(ctx context.Context, conn *pgx.Conn, job dvBackfillJob, layer string) (bool, error) {
	if layer != media.DolbyVisionMEL && layer != media.DolbyVisionFEL && layer != media.DolbyVisionUnknown {
		layer = media.DolbyVisionUnknown
	}
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	updated := false
	err := pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bounded, `SELECT id FROM media_sources WHERE reading_id = $1::uuid ORDER BY id FOR UPDATE`, job.readingID); err != nil {
			return err
		}
		var state string
		var unleased bool
		if err := tx.QueryRow(bounded, `SELECT state, worker IS NULL FROM readings WHERE id = $1::uuid FOR UPDATE`, job.readingID).Scan(&state, &unleased); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if state != "read" || !unleased {
			return nil
		}
		var unchanged bool
		if err := tx.QueryRow(bounded, `SELECT EXISTS (
			SELECT 1 FROM media_sources
			WHERE id = $1::uuid AND reading_id = $2::uuid
			  AND object_etag = $3 AND content_identity = $4 AND changes = $5
			  AND state = 'present' AND NOT unchecked
		)`, job.sourceID, job.readingID, job.etag, job.identity, job.changes).Scan(&unchanged); err != nil || !unchanged {
			return err
		}
		tag, err := tx.Exec(bounded, `UPDATE readings
			SET tracks = jsonb_set(tracks, '{picture,dolbyVision,enhancementLayer}', to_jsonb($2::text), true)
			WHERE id = $1::uuid
			  AND state = 'read'
			  AND worker IS NULL
			  AND jsonb_typeof(tracks -> 'picture' -> 'dolbyVision') = 'object'
			  AND tracks -> 'picture' -> 'dolbyVision' -> 'profile' = '7'::jsonb
			  AND COALESCE(tracks -> 'picture' -> 'dolbyVision' ->> 'enhancementLayer', '') = ''`,
			job.readingID, layer)
		if err != nil {
			return err
		}
		updated = tag.RowsAffected() > 0
		return nil
	})
	return updated, err
}
