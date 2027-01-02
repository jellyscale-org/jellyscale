package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// A reading made before start times were stored lacks them, and every restart
// of a conversion of its film probes for them. The fill reads them once, a film
// at a time across all workers, as background work.
const (
	// StartTimesLock is held by the worker that fills, for as long as films wait.
	StartTimesLock     = "start-times-fill"
	startTimesInterval = 15 * time.Second
	// startTimesIdle is how often it looks again once no film waits: looking
	// reads every reading.
	startTimesIdle    = 10 * time.Minute
	startTimesTimeout = 2 * time.Minute
	// startTimesAttempts is how often a film that fails for no fault of the
	// store's is tried. After that it is marked as having no start times, which
	// costs only what it costs today.
	startTimesAttempts = 3
)

type startTimesFill struct {
	lock *db.Lock
	// The film that last failed, and how often.
	failing  string
	failures int
	filled   int
	// No film waited at the last look.
	done bool
}

func (fill *startTimesFill) release() {
	if fill.lock != nil {
		fill.lock.Release()
		fill.lock = nil
	}
}

// StartTimesFilling says whether a worker still has start times to fill.
// Speculative whole-film reads of shared or limited storage wait for it (new
// films' passes only while it is not kept from reading, StartTimesKept): behind
// a library's worth of them it would wait for days. It asks who holds the lock,
// which costs next to nothing, where asking the readings reads them all.
func StartTimesFilling(ctx context.Context, tx pgx.Tx) (held bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objsubid = 1
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND (classid::bigint << 32 | objid::bigint) = hashtextextended($1, 0))`, StartTimesLock).Scan(&held)
	return held, err
}

// startTimesKeptSQL is true while a viewer, or work that goes before the fill,
// keeps it from reading. That is the Dolby Vision fill's question, less the
// passes for new films and the titles' pictures, which the fill goes before.
// $1 is the location names, $2 subtitlePriorityProactive and $3 scanAttempts.
const startTimesKeptSQL = dvBackfillBusySQL + ` OR ` + PlayingSQL

// StartTimesKept says whether the fill is kept from reading now. Passes for new
// films wait for it only while it is not: else they would wait for as long as
// files wait to be read or checked, behind a fill that waits for those itself.
func StartTimesKept(ctx context.Context, tx pgx.Tx, locations []string) (kept bool, err error) {
	err = tx.QueryRow(ctx, startTimesKeptSQL, locations, subtitlePriorityProactive, scanAttempts).Scan(&kept)
	return kept, err
}

// startTimesFromSQL is every read film that still lacks its start times and has
// a copy to read them from in the locations ($1). The key is absent until the
// film has been asked; one that gave none holds null.
const startTimesFromSQL = ` FROM readings r CROSS JOIN LATERAL (
		SELECT m.id, m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes
		FROM media_sources m WHERE m.reading_id = r.id AND ` + copyWantedSQL + `
		ORDER BY m.added_at, m.id
		LIMIT 1) AS holder
	WHERE r.kind = 'video' AND r.state = 'read' AND r.worker IS NULL AND NOT r.tracks ? 'startTicks'`

const startTimesPickSQL = `SELECT holder.id::text, r.id::text, holder.location, holder.store_key, holder.object_etag,
		holder.content_identity, holder.size, holder.changes` + startTimesFromSQL + `
	ORDER BY r.queued_at DESC, r.id
	LIMIT 1`

func (reader *Reader) fillStartTimes(ctx context.Context) {
	var fill startTimesFill
	defer fill.release()
	ticker := time.NewTicker(startTimesInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for ctx.Err() == nil {
			worked, err := reader.fillStartTimeOnce(ctx, &fill)
			if err != nil && ctx.Err() == nil {
				slog.Warn("filling in a film's start times failed", "error", err)
			}
			if err != nil || !worked {
				break
			}
		}
		if fill.done {
			ticker.Reset(startTimesIdle)
		} else {
			ticker.Reset(startTimesInterval)
		}
	}
}

// fillStartTimeOnce fills at most one film, and says whether the next may
// follow at once.
func (reader *Reader) fillStartTimeOnce(ctx context.Context, fill *startTimesFill) (worked bool, err error) {
	if fill.lock == nil {
		bounded, cancel := context.WithTimeout(ctx, recordBound)
		lock, locked, err := db.TryLock(bounded, reader.Pool, StartTimesLock)
		cancel()
		if err != nil || !locked {
			return false, err
		}
		fill.lock = lock
	}
	defer func() {
		// A connection that failed may have taken the lock with it.
		if err != nil {
			fill.release()
		}
	}()
	conn := fill.lock.Conn()
	var disagree, waiting, busy bool
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) (err error) {
		if reader.Disagree != nil {
			if disagree, err = reader.Disagree(ctx, tx); err != nil || disagree {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+startTimesFromSQL+`)`, reader.locationNames()).Scan(&waiting); err != nil || !waiting {
			return err
		}
		busy, err = StartTimesKept(ctx, tx, reader.locationNames())
		return err
	})
	fill.done = err == nil && !disagree && !waiting
	switch {
	case err != nil:
		return false, err
	case disagree || !waiting:
		// Nothing to hold speculative reads back for.
		fill.release()
		if !disagree && fill.filled > 0 {
			slog.Info("filled in the start times of films read before they were stored", "films", fill.filled)
			fill.filled = 0
		}
		return false, nil
	case busy:
		return false, nil
	}
	var away, inUse bool
	for _, location := range reader.Locations {
		job, probe, probeErr, taken, err := reader.probeStartTimes(ctx, conn, location)
		switch {
		case err != nil || ctx.Err() != nil:
			return false, err
		case job == nil:
			inUse = inUse || taken
			continue
		case storeReason(probeErr) != "":
			slog.Warn("a film's start times could not be read from its store",
				"location", job.location, "reading", job.readingID, "error", probeErr)
			if err := reader.recordFillStoreFault(ctx, conn, job.copyJob, job.readingID, storeReason(probeErr), errors.Is(probeErr, store.ErrChanged)); err != nil {
				return false, err
			}
			// A file that changed was answered for by its store; anything else was not.
			away = away || storeReason(probeErr) != "changed"
			continue
		case probeErr != nil:
			if fill.failing != job.readingID {
				fill.failing, fill.failures = job.readingID, 0
			}
			fill.failures++
			slog.Warn("a film gave no start times",
				"location", job.location, "reading", job.readingID, "attempt", fill.failures, "error", probeErr)
			if fill.failures < startTimesAttempts {
				return false, nil
			}
			probe = library.Probe{}
		}
		if err := reader.commitStartTimes(ctx, conn, *job, probe); err != nil {
			return false, err
		}
		fill.filled++
		return true, nil
	}
	// Nothing could be read and a store failed: speculative reads do not wait out its absence. A film kept from
	// its location's turn could be read once that is free, so they wait for it.
	if away && !inUse {
		fill.release()
	}
	return false, nil
}

// probeStartTimes reads the start times of one waiting film of the location,
// holding the location's turn while it does if it has one. The job is nil when
// there is none to read there now, and inUse says that one waits for the turn.
func (reader *Reader) probeStartTimes(ctx context.Context, conn *pgx.Conn, location Location) (job *readingJob, probe library.Probe, probeErr error, inUse bool, err error) {
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// The transaction holds the turn and is idle while the film is read,
		// which takes longer than a session may idle in one.
		if _, err := tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`,
			strconv.FormatInt((startTimesTimeout+time.Minute).Milliseconds(), 10)); err != nil {
			return err
		}
		var next readingJob
		err := tx.QueryRow(ctx, startTimesPickSQL, []string{location.Name}).Scan(&next.sourceID, &next.readingID,
			&next.location, &next.key, &next.etag, &next.identity, &next.size, &next.changes)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if location.readsInTurn() {
			// No read starts while a scan lists the library. The film waits, as one kept from the turn does.
			var scanning bool
			if err := tx.QueryRow(ctx, `SELECT `+ScanningSQL).Scan(&scanning); err != nil || scanning {
				inUse = err == nil
				return err
			}
			if free, err := TakeReadTurn(ctx, tx, location.Name, location.ReadLimit > 0); err != nil || !free {
				inUse = err == nil
				return err
			}
		}
		job = &next
		probe, probeErr = reader.readStartTimes(ctx, location, next)
		return nil
	})
	return job, probe, probeErr, inUse, err
}

func (reader *Reader) readStartTimes(ctx context.Context, location Location, job readingJob) (probe library.Probe, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("reading a film's start times crashed", "location", job.location, "reading", job.readingID,
				"crash", crashed, "stack", string(debug.Stack()))
			err = errCrashed
		}
	}()
	films := reader.films(location.Name)
	if location.ReadLimit > 0 {
		films = store.Paced(films, store.NewPace(location.ReadLimit))
	}
	bounded, cancel := context.WithTimeout(ctx, startTimesTimeout)
	defer cancel()
	return library.ReadStartTimes(bounded, films, store.Object{Key: job.key, Size: job.size, ETag: job.etag})
}

// commitStartTimes adds what the probe found to the reading, and nothing else,
// unless the reading or the copy it was made from has changed meanwhile. Locks
// are taken in reading_commit.go's order: media_sources, then readings.
func (reader *Reader) commitStartTimes(ctx context.Context, conn *pgx.Conn, job readingJob, probe library.Probe) error {
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	return pgx.BeginFunc(bounded, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bounded, `SELECT id FROM media_sources WHERE reading_id = $1::uuid ORDER BY id FOR UPDATE`, job.readingID); err != nil {
			return err
		}
		var stored []byte
		err := tx.QueryRow(bounded, `SELECT tracks FROM readings
			WHERE id = $1::uuid AND state = 'read' AND worker IS NULL AND NOT tracks ? 'startTicks'
				AND EXISTS (SELECT 1 FROM media_sources
					WHERE id = $2::uuid AND reading_id = $1::uuid AND object_etag = $3 AND content_identity = $4
						AND changes = $5 AND state = 'present' AND NOT unchecked)
			FOR UPDATE`, job.readingID, job.sourceID, job.etag, job.identity, job.changes).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var reading media.Reading
		if err := json.Unmarshal(stored, &reading); err != nil {
			return err
		}
		addStartTimes(&reading, probe)
		filled, err := json.Marshal(reading)
		if err != nil {
			return err
		}
		_, err = tx.Exec(bounded, `UPDATE readings SET tracks = jsonb_build_object('startTicks', NULL::bigint) || $2::jsonb
			WHERE id = $1::uuid`, job.readingID, string(filled))
		return err
	})
}

func addStartTimes(reading *media.Reading, probe library.Probe) {
	reading.StartTicks = probe.StartTicks
	if picture := reading.Picture; picture != nil && probe.Picture != nil && picture.Index == probe.Picture.Index {
		picture.StartTicks, picture.RFrameRate = probe.Picture.StartTicks, probe.Picture.RFrameRate
	}
	for i, track := range reading.Tracks {
		// A track from a file beside the film has no stream of the film's.
		if track.Kind != "audio" || track.Fingerprint != "" {
			continue
		}
		for _, found := range probe.Tracks {
			if found.Kind == track.Kind && found.Index == track.Index {
				reading.Tracks[i].StartTicks = found.StartTicks
			}
		}
	}
}
