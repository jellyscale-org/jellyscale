package collection

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

const (
	// generalReaders take any work; one more takes only checks of content
	// already read, so that slow first reads never hold a changed film back.
	generalReaders = 2
	readerPoll     = 2 * time.Second
	readerAttempt  = 60 * time.Minute
	readerLease    = 30 * time.Second
	readerRenew    = 10 * time.Second
	recordBound    = 5 * time.Second

	// readerVersion is raised when what a reading finds changes: every film an
	// older reader concluded is then read again. A change that reaches only some
	// readings ships a migration that records the others as read by the new
	// version.
	readerVersion = 8
)

var errCrashed = errors.New("reading the film crashed")

// Reader checks unchecked copies and reads waiting video readings in the
// background.
type Reader struct {
	Pool      *pgxpool.Pool
	Locations []Location
	Worker    string
	// Disagree says whether the running workers declare different films
	// locations. Nothing is taken from the queue while they do.
	Disagree func(context.Context, pgx.Tx) (bool, error)
	// Hub delivers jellyscale_collection LISTEN/NOTIFY wakeups. Nil falls back
	// to polling on readerPoll.
	Hub *Hub

	// claiming keeps this process to one claim of a check at a time, so that
	// frozen inside one it holds every other worker's claims up for one
	// idle-in-transaction limit, not one for each of its readers.
	claiming sync.Mutex
}

// takeWork takes one piece of work of one kind and does it, if there is any.
type takeWork func(context.Context) (bool, error)

// Run keeps the readers busy until ctx ends.
func (reader *Reader) Run(ctx context.Context) {
	general, checks := reader.takes()
	var workers sync.WaitGroup
	for range generalReaders {
		workers.Go(func() { reader.work(ctx, general) })
	}
	workers.Go(func() { reader.work(ctx, checks) })
	// A scan reads a whole film, so one reader of its own takes them, one at a
	// time: no check or first read ever waits behind one.
	workers.Go(func() { reader.scans(ctx) })
	workers.Go(func() { reader.backfillSubtitles(ctx) })
	workers.Go(func() { reader.backfillDolbyVisionP7(ctx) })
	workers.Go(func() { reader.fillStartTimes(ctx) })
	workers.Wait()
}

// takes are the kinds of work a general reader takes, and those the reader
// that only checks takes.
func (reader *Reader) takes() (general, checks []takeWork) {
	checks = []takeWork{reader.nextCheck(false), reader.nextBesideCheck}
	// In order: checks, then first reads, then what is read again.
	general = append(slices.Clone(checks),
		reader.nextFirstRead, reader.nextBeside(false), reader.nextReading,
		reader.nextBeside(true), reader.nextCheck(true))
	return general, checks
}

func (reader *Reader) work(ctx context.Context, takes []takeWork) {
	ticker := time.NewTicker(readerPoll)
	defer ticker.Stop()
	readCh, stopReads := reader.Hub.Subscribe(ReadNotify)
	defer stopReads()
	for ctx.Err() == nil {
		worked, err := reader.next(ctx, takes)
		if err != nil && ctx.Err() == nil {
			slog.Warn("taking work on a film from the queue failed", "error", err)
		}
		if worked {
			continue
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-readCh:
		}
	}
}

// next takes one piece of work, if there is any of the kinds this reader takes,
// and does it. With nothing due at all it asks that one question and no more.
func (reader *Reader) next(ctx context.Context, takes []takeWork) (worked bool, err error) {
	if due, err := reader.anyDue(ctx); err != nil || !due {
		return false, err
	}
	for _, end := range []func(context.Context) error{reader.endLapsed, reader.endLapsedChecks, reader.endLapsedBesideChecks} {
		if err := end(ctx); err != nil {
			return false, err
		}
	}
	for _, take := range takes {
		if worked, err = take(ctx); worked || err != nil {
			return worked, err
		}
	}
	return false, nil
}

func (reader *Reader) nextCheck(recheck bool) takeWork {
	return func(ctx context.Context) (bool, error) {
		job, err := reader.claimCheck(ctx, recheck)
		return reader.checkClaimed(ctx, job, err)
	}
}

func (reader *Reader) nextFirstRead(ctx context.Context) (bool, error) {
	job, err := reader.claimFirstRead(ctx)
	return reader.checkClaimed(ctx, job, err)
}

func (reader *Reader) checkClaimed(ctx context.Context, job *checkJob, err error) (bool, error) {
	if err != nil || job == nil {
		return false, err
	}
	reader.check(ctx, *job)
	return true, nil
}

func (reader *Reader) nextBesideCheck(ctx context.Context) (bool, error) {
	job, err := reader.claimBesideCheck(ctx)
	if err != nil || job == nil {
		return false, err
	}
	reader.checkBeside(ctx, *job)
	return true, nil
}

func (reader *Reader) nextReading(ctx context.Context) (bool, error) {
	job, err := reader.claim(ctx)
	if err != nil || job == nil {
		return false, err
	}
	reader.read(ctx, *job)
	return true, nil
}

func (reader *Reader) nextBeside(reread bool) takeWork {
	return func(ctx context.Context) (bool, error) {
		job, err := reader.claimBeside(ctx, reread)
		if err != nil || job == nil {
			return false, err
		}
		reader.readBeside(ctx, *job)
		return true, nil
	}
}

func (reader *Reader) locationNames() []string {
	var names []string
	for _, declared := range reader.Locations {
		names = append(names, declared.Name)
	}
	return names
}

// read makes one attempt at a claimed reading, and records how it ended.
func (reader *Reader) read(ctx context.Context, job readingJob) {
	attempt, cancel := context.WithTimeout(ctx, readerAttempt)
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	go reader.keep(working, lost, "readings", job.readingID)

	probe, err := reader.readFilm(working, job)
	record := context.WithoutCancel(ctx)
	switch {
	case ctx.Err() != nil:
		reader.release(record, job)
	case errors.Is(context.Cause(working), errLeaseLost):
		// The reading may be another worker's now.
	case errors.Is(attempt.Err(), context.DeadlineExceeded):
		// The attempt's own time ends it: our limit, not the file's.
		reader.finishFailed(record, job, "over-limit", "time")
	case storeReason(err) != "":
		reader.finishStoreFault(record, job, storeReason(err))
		reader.uncheckChanged(record, job.copyJob, job.etag, err)
	case err != nil:
		reason, limit := readingFailure(err)
		reader.finishFailed(record, job, reason, limit)
	case probe.Picture == nil:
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

// keep renews the lease on a row of table while the attempt runs. It ends the attempt when the
// lease is no longer this worker's, or has gone unrenewed so long that another
// worker may soon take it: two must never read for one lease.
func (reader *Reader) keep(ctx context.Context, lost context.CancelCauseFunc, table, id string) {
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
		tag, err := reader.Pool.Exec(bounded, "UPDATE "+table+`
			SET lease_expires_at = clock_timestamp() + make_interval(secs => $3)
			WHERE id = $1::uuid AND worker = $2 AND lease_expires_at > clock_timestamp()`,
			id, reader.Worker, readerLease.Seconds())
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
