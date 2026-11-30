package collection

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

const (
	readerWorkers = 2
	readerPoll    = 2 * time.Second
	readerAttempt = 10 * time.Minute
	readerLease   = 30 * time.Second
	readerRenew   = 10 * time.Second
	recordBound   = 5 * time.Second

	// readerVersion is raised when what a reading finds changes: every film an
	// older reader concluded is then read again.
	readerVersion = 1
)

var errCrashed = errors.New("reading the film crashed")

// Reader reads waiting video readings in the background.
type Reader struct {
	Pool      *pgxpool.Pool
	Locations []Location
	Worker    string
	// Disagree says whether the running workers declare different films
	// locations. Nothing is taken from the queue while they do.
	Disagree func(context.Context, pgx.Tx) (bool, error)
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

// read makes one attempt at a claimed reading, and records how it ended.
func (reader *Reader) read(ctx context.Context, job readingJob) {
	attempt, cancel := context.WithTimeout(ctx, readerAttempt)
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	go reader.keep(working, lost, job.readingID)

	probe, err := reader.readFilm(working, job)
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.release(record, job)
	case errors.Is(context.Cause(working), errLeaseLost):
		// The reading may be another worker's now.
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		// The attempt's own ten minutes end it: our limit, not the file's.
		reader.finishFailed(record, job, "over-limit", "time")
	case storeReason(err) != "":
		reader.finishStoreFault(record, job, storeReason(err))
	case err != nil:
		reason, limit := readingFailure(err)
		reader.finishFailed(record, job, reason, limit)
	case probe.Picture.Type == "":
		reader.finishFailed(record, job, "no-picture", "")
	default:
		reader.finishRead(record, job, probe)
	}
}

// readFilm reads the claimed copy. A crash in our own parsing of a file fails
// the attempt, not the worker.
func (reader *Reader) readFilm(ctx context.Context, job readingJob) (probe library.Probe, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("reading a film crashed", "location", job.location, "reading", job.readingID,
				"crash", crashed, "stack", string(debug.Stack()))
			err = errCrashed
		}
	}()
	object := store.Object{Key: job.key, Size: job.size, ETag: job.etag}
	return library.ReadFilm(ctx, reader.films(job.location), object, slog.New(slog.DiscardHandler))
}

func (reader *Reader) films(location string) store.Store {
	for _, declared := range reader.Locations {
		if declared.Name == location {
			return declared.Files
		}
	}
	return nil
}

// keep renews the lease while the attempt runs. It ends the attempt when the
// lease is no longer this worker's, or has gone unrenewed so long that another
// worker may soon take it: two must never read for one lease.
func (reader *Reader) keep(ctx context.Context, lost context.CancelCauseFunc, readingID string) {
	ticker := time.NewTicker(readerRenew)
	defer ticker.Stop()
	renewed := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		asked := time.Now()
		bounded, cancel := context.WithTimeout(ctx, readerRenew/2)
		tag, err := reader.Pool.Exec(bounded, `UPDATE readings
			SET lease_expires_at = clock_timestamp() + make_interval(secs => $3)
			WHERE id = $1::uuid AND worker = $2 AND lease_expires_at > clock_timestamp()`,
			readingID, reader.Worker, readerLease.Seconds())
		cancel()
		switch {
		case err == nil && tag.RowsAffected() > 0:
			renewed = asked
		case err == nil || time.Since(renewed) >= readerLease-readerRenew:
			lost(errLeaseLost)
			return
		}
	}
}
