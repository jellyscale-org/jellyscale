package collection

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

const (
	readerWorkers  = 2
	readerPoll     = 2 * time.Second
	readerAttempt  = 10 * time.Minute
	readerRetry    = time.Minute
	readerMaxRetry = 24 * time.Hour
	readerLease    = 30 * time.Second
	readerRenew    = 10 * time.Second
)

// Reader reads waiting video readings in the background. The queue holds only
// the lease and retry facts this piece needs; later work can add classes and
// limits without changing how a scan lists a film.
type Reader struct {
	Pool      *pgxpool.Pool
	Locations []Location
	Worker    string
}

type readingJob struct {
	sourceID, readingID, location, key, etag string
	size                                     int64
}

// Run keeps two readers busy until ctx ends.
func (reader *Reader) Run(ctx context.Context) {
	var workers sync.WaitGroup
	for range readerWorkers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			reader.work(ctx)
		}()
	}
	workers.Wait()
}

func (reader *Reader) work(ctx context.Context) {
	ticker := time.NewTicker(readerPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		job, err := reader.claim(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			slog.Warn("taking a film reading from the queue failed", "error", err)
		case err == nil && job != nil:
			reader.read(ctx, *job)
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (reader *Reader) claim(ctx context.Context) (*readingJob, error) {
	var job *readingJob
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var candidate readingJob
		err := tx.QueryRow(ctx, `SELECT m.id::text, r.id::text, m.location, m.store_key, m.object_etag, m.size
			FROM readings r JOIN media_sources m ON m.reading_id = r.id
			WHERE r.kind = 'video' AND r.state IN ('waiting', 'failed') AND m.state = 'present'
				AND (r.retry_at IS NULL OR r.retry_at <= clock_timestamp())
				AND (r.lease_expires_at IS NULL OR r.lease_expires_at < clock_timestamp())
			ORDER BY r.retry_at NULLS FIRST, m.added_at, r.id
			FOR UPDATE OF r SKIP LOCKED LIMIT 1`).Scan(
			&candidate.sourceID, &candidate.readingID, &candidate.location, &candidate.key, &candidate.etag, &candidate.size)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE readings SET attempts = attempts + 1, state = 'waiting', worker = $2,
			lease_expires_at = clock_timestamp() + make_interval(secs => $3), retry_at = NULL
			WHERE id = $1::uuid`, candidate.readingID, reader.Worker, readerLease.Seconds())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		job = &candidate
		return nil
	})
	return job, err
}

func (reader *Reader) read(ctx context.Context, job readingJob) {
	attempt, cancel := context.WithTimeout(ctx, readerAttempt)
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	go reader.keep(working, lost, job.readingID)

	var films store.Store
	for _, location := range reader.Locations {
		if location.Name == job.location {
			films = location.Files
			break
		}
	}
	if films == nil {
		reader.finish(context.WithoutCancel(ctx), job, false, "read-failed", nil, library.Probe{})
		return
	}
	probe, err := library.ReadFilm(working, films, store.Object{Key: job.key, Size: job.size, ETag: job.etag}, slog.New(slog.DiscardHandler))
	if working.Err() != nil {
		// The attempt's own ten minutes end it: that is our limit, not the file's.
		if attempt.Err() == context.DeadlineExceeded {
			reader.finish(context.WithoutCancel(ctx), job, false, "over-limit", []string{"time"}, library.Probe{})
			slog.Warn("a film's reading passed the attempt's time limit", "location", job.location, "reading", job.readingID)
		}
		return
	}
	if err != nil {
		reason, limits := readingFailure(err)
		reader.finish(context.WithoutCancel(ctx), job, false, reason, limits, library.Probe{})
		slog.Warn("a film could not be read", "location", job.location, "reading", job.readingID, "reason", reason)
		return
	}
	if probe.Picture.Type == "" {
		reader.finish(context.WithoutCancel(ctx), job, false, "no-picture", nil, probe)
		return
	}
	reader.finish(context.WithoutCancel(ctx), job, true, "", nil, probe)
}

func (reader *Reader) keep(ctx context.Context, lost context.CancelCauseFunc, readingID string) {
	ticker := time.NewTicker(readerRenew)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		tag, err := reader.Pool.Exec(ctx, `UPDATE readings
			SET lease_expires_at = clock_timestamp() + make_interval(secs => $3)
			WHERE id = $1::uuid AND worker = $2 AND state = 'waiting' AND lease_expires_at > clock_timestamp()`,
			readingID, reader.Worker, readerLease.Seconds())
		if err == nil && tag.RowsAffected() == 0 {
			lost(errLeaseLost)
			return
		}
	}
}

func (reader *Reader) finish(ctx context.Context, job readingJob, read bool, reason string, limits []string, probe library.Probe) {
	if read {
		limits = probe.Limits
	}
	if limits == nil {
		limits = []string{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, reader.Pool, func(tx pgx.Tx) error {
		var worker, etag, sourceID string
		var leaseLive bool
		var attempts int
		err := tx.QueryRow(ctx, `SELECT r.worker, r.lease_expires_at > clock_timestamp(), m.object_etag, m.id::text, r.attempts
			FROM readings r JOIN media_sources m ON m.reading_id = r.id
			WHERE r.id = $1::uuid FOR UPDATE OF r`, job.readingID).Scan(&worker, &leaseLive, &etag, &sourceID, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if worker != reader.Worker || !leaseLive || etag != job.etag || sourceID != job.sourceID {
			return nil
		}
		if !read {
			retry := retryDelay(attempts)
			_, err = tx.Exec(ctx, `UPDATE readings SET state = 'failed', reason = $2,
				retry_at = clock_timestamp() + make_interval(secs => $3), worker = NULL, lease_expires_at = NULL,
				container = NULL, length_ms = NULL, start_ms = NULL, tracks = NULL, chapters = NULL,
				keyframes = NULL, video_end = NULL, image_cues = NULL, keyframe_state = NULL, cue_state = NULL,
				limits_hit = $4
				WHERE id = $1::uuid`, job.readingID, reason, retry.Seconds(), limits)
			if err != nil {
				return err
			}
		} else {
			reading := probe.Reading()
			_, err = tx.Exec(ctx, `UPDATE readings SET state = 'read', reason = NULL, retry_at = NULL, limits_hit = $13,
				worker = NULL, lease_expires_at = NULL, track_list_id = $2, container = $3, length_ms = $4,
				start_ms = $5, tracks = $6, chapters = $7, keyframes = $8, video_end = $9, image_cues = $10,
				keyframe_state = $11, cue_state = $12 WHERE id = $1::uuid`, job.readingID, uuid.NewString(),
				probe.Container, probe.LengthMs, probe.StartMs, reading, probe.Chapters, probe.Keyframes, probe.VideoEnd,
				probe.ImageCues, indexState(probe.Keyframes), imageCueState(probe.ImageCues), limits)
			if err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE media_sources SET checked_token = object_etag, seen_token = object_etag,
			reason = NULLIF($2, ''), retry_at = CASE WHEN $3 THEN clock_timestamp() + make_interval(secs => $4) END,
			worker = NULL, lease_expires_at = NULL WHERE reading_id = $1::uuid AND state = 'present'`,
			job.readingID, reason, !read, retryDelay(attempts).Seconds())
		return err
	})
	if err != nil && ctx.Err() == nil {
		slog.Warn("storing a film reading failed", "location", job.location, "reading", job.readingID, "error", err)
	}
}

// retryDelay is how long a failed reading waits: a minute, doubling to a day, so
// a file that takes its worker down is still tried without being hammered.
func retryDelay(attempts int) time.Duration {
	delay := readerRetry
	for range min(max(attempts-1, 0), 11) {
		delay = min(delay*2, readerMaxRetry)
	}
	return delay
}

type namedLimit interface{ Limit() string }

func readingFailure(err error) (string, []string) {
	var limit namedLimit
	if errors.As(err, &limit) {
		return "over-limit", []string{limit.Limit()}
	}
	if errors.Is(err, library.ErrInvalidData) {
		return "not-a-video", nil
	}
	return "read-failed", nil
}

func indexState[T any](values []T) *string {
	if values == nil {
		return nil
	}
	state := "read"
	if len(values) == 0 {
		state = "none"
	}
	return &state
}

func imageCueState(cues library.ImageCues) *string {
	if cues == nil {
		return nil
	}
	state := "read"
	if len(cues) == 0 {
		state = "none"
	}
	return &state
}
