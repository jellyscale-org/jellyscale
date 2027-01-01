package transcode

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// How a job ends comes from where its error came from, not from what the error is:
// the call sites mark an error as the answer of a call on the Postgres pool (fromPool)
// or the failure of a store (fromStore), and endState reads the mark. An error no one
// marked came from ffmpeg, the spec or a local file, and fails the job.

// poolError is the answer of a call on the Postgres pool. Its text is the error's own.
type poolError struct{ err error }

func (e *poolError) Error() string { return e.err.Error() }
func (e *poolError) Unwrap() error { return e.err }

func fromPool(err error) error {
	if err == nil {
		return nil
	}
	return &poolError{err}
}

// storeError is the failure of the store at uri, which its text names.
type storeError struct {
	uri string
	err error
}

func (e *storeError) Error() string {
	if e.uri == "" {
		return e.err.Error()
	}
	return e.uri + ": " + e.err.Error()
}
func (e *storeError) Unwrap() error { return e.err }

func fromStore(uri string, err error) error {
	if err == nil {
		return nil
	}
	return &storeError{uri, err}
}

// storeBody is the body a store opened at uri, read into a local file: the copy has two
// ends, and only the errors of its reads are the store's.
type storeBody struct {
	uri  string
	body io.Reader
}

func (b storeBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if err != nil && err != io.EOF {
		err = fromStore(b.uri, err)
	}
	return n, err
}

// uploadError marks a segment upload that failed while the job was still ours,
// so a later cancellation cannot replace the storage error with an interruption.
type uploadError struct{ err error }

func (e *uploadError) Error() string { return "upload failed: " + e.err.Error() }
func (e *uploadError) Unwrap() error { return e.err }

// endState is how a job that did not finish ends, and the text recorded for it.
// A job given up (its lease lost, or the worker stopping) is cancelled whatever error
// came back with it; a segment upload that already failed keeps its failure and error.
// Postgres being away, or aborting a write for the other transaction's sake (a deadlock
// or a serialization failure), is no fault of the job's. Anything else fails it, which
// refuses the spec for a while.
func endState(ctx context.Context, err error) (state, reason string) {
	reason = err.Error()
	var uploadErr *uploadError
	if errors.As(err, &uploadErr) {
		return "failed", reason
	}
	if ctx.Err() != nil || errors.Is(err, errInterrupted) {
		return "cancelled", reason
	}
	var pool *poolError
	if errors.As(err, &pool) {
		if db.IsAway(pool.err) || abortedForAnother(pool.err) {
			return "cancelled", reason
		}
	}
	return "failed", reason
}

// abortedForAnother says Postgres aborted a statement for the other transaction's
// sake, a deadlock (40P01) or a serialization failure (40001): asking again is right.
func abortedForAnother(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

// notTheFiles says a failed job's cause is not the file's: a store that refused or cut a read, or ffmpeg killed
// by a signal. Such a job is made again for the request that waited on it, where ffmpeg failing on the
// file's own data, or its input ending early, is not (DOMAINS invariants 40, 45).
func notTheFiles(err error) bool {
	// A copy being checked says nothing of the film.
	if errors.Is(err, library.ErrUnchecked) {
		return true
	}
	var stored *storeError
	if errors.As(err, &stored) {
		return !errors.Is(err, store.ErrNotFound)
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		status, ok := exited.Sys().(syscall.WaitStatus)
		return ok && status.Signaled()
	}
	return false
}

// readWatch keeps the first failure store.Reader gives back to ffmpeg. A cut
// the Reader resumes is never seen here, so it cannot replace the run's own
// cause, such as a wrong index or data ffmpeg rejects.
type readWatch struct {
	mu     sync.Mutex
	failed error
	// inFlight counts reads ffmpeg has asked for that the store has not
	// answered, and slowest is the longest one that did answer. A job that
	// stands still while its input is waiting is not the film's doing.
	inFlight    int
	waitingFrom time.Time
	waited      time.Duration // All the time a read has been in flight, but for the one still open.
	slowest     time.Duration
	// answered is called when a read is answered, while counting is on.
	answered func()
}

// counting counts each answered read as the job's work coming round, for the probes before ffmpeg
// starts are no turn of a loop: a store that is slow and answering is no stall, and a read that never
// returns is. Reads count for bound, so a job that never gets going is given up a lease after that.
// stop ends the counting, which must not outlast the probes: a loop that hangs while ffmpeg reads is stuck.
func (s *readWatch) counting(ctx context.Context, bound time.Duration) (stop func()) {
	until := time.Now().Add(bound)
	set := func(answered func()) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.answered = answered
	}
	set(func() {
		if time.Now().Before(until) {
			turnFrom(ctx)
		}
	})
	return func() { set(nil) }
}

func (s *readWatch) ReadStarted(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight == 0 {
		s.waitingFrom = at
	}
	s.inFlight++
}

func (s *readWatch) ReadFinished(at time.Time, took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = max(s.inFlight-1, 0)
	if s.answered != nil {
		s.answered()
	}
	if took > s.slowest {
		s.slowest = took
	}
	if s.inFlight == 0 && !s.waitingFrom.IsZero() {
		s.waited += at.Sub(s.waitingFrom)
		s.waitingFrom = time.Time{}
	}
}

// waitedBy is how long, in all, a read has been in flight by now.
func (s *readWatch) waitedBy(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight > 0 {
		return s.waited + now.Sub(s.waitingFrom)
	}
	return s.waited
}

// inputWaiting says whether a read was in flight when it was asked, and for how
// long, and the longest read that answered. A read at least as long as the
// stall limit is the store's slowness, not the film's.
func (s *readWatch) inputWaiting(stall time.Duration, now time.Time) (waiting bool, forHow, slowest time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting = s.inFlight > 0
	if waiting {
		forHow = now.Sub(s.waitingFrom)
	}
	return waiting, forHow, s.slowest
}

func (s *readWatch) fail(err error) {
	if err == nil || err == io.EOF || errors.Is(err, context.Canceled) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed == nil {
		s.failed = err
	}
}

func (s *readWatch) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// jobEndCause names why a job ended, in a bounded vocabulary for /metrics.
// result is the metric's result label, slow is transcode_jobs.slow_cause,
// and starved is a prepare job whose viewers' work took its cores. Precedence
// matches endState: a stopped or interrupted job is never blamed on its store,
// and missing sources are not the store's failure, as in notTheFiles.
func jobEndCause(ctx context.Context, err error, result, fault, slow string, starved bool) string {
	switch result {
	case "done":
		return "completed"
	case resultHelperLeft:
		return "viewers_left"
	}
	if starved {
		return "preempted"
	}
	var uploadErr *uploadError
	isUploadFail := errors.As(err, &uploadErr)
	if !isUploadFail && errors.Is(err, errInterrupted) {
		return "interrupted"
	}
	if !isUploadFail && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return "stopped"
	}
	var pool *poolError
	if errors.As(err, &pool) && (db.IsAway(pool.err) || abortedForAnother(pool.err)) {
		return "database"
	}
	if !errors.Is(err, store.ErrNotFound) {
		var stored *storeError
		if errors.As(err, &stored) || slow == "store" {
			return "store"
		}
	}
	switch fault {
	case faultWorker:
		return "worker"
	case faultFilm:
		return "film"
	}
	return "other"
}
