package db

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Outage is a process's knowledge of whether Postgres is away: a switchover or
// a restart ends every connection, and for some seconds new ones fail. The first
// query or connection that fails in that way marks it away, one goroutine
// probes with a connection of its own until Postgres answers as a primary, and
// everything that waits on it wakes at once. One per pool, made by Open.
//
// What waits is a request: the player of a film treats any answer of 400 or
// more as the end of playback, so a stream replica waits for the database
// (Retry) instead of answering 500.
type Outage struct {
	probe *pgx.ConnConfig // Without the tracer, so probing is not itself a failure.
	pool  *pgxpool.Pool
	// opened is false while Open runs: a failure then stops the start, and the
	// refusal reports it.
	opened atomic.Bool

	mu         sync.Mutex
	log        *slog.Logger
	away       bool
	since      time.Time     // When it went away, while it is.
	total      time.Duration // Time spent away before since.
	last       time.Duration // How long the last completed outage was.
	outages    uint64        // Times it went away.
	recoveries uint64        // Times it came back.
	backAt     time.Time
	back       chan struct{} // Closed when Postgres is back; replaced when it goes away.
}

// Of is the outage tracker of a pool made by Open, or nil for any other pool.
// A nil tracker never says Postgres is away.
func Of(pool *pgxpool.Pool) *Outage {
	value, _ := outages.Load(pool)
	tracker, _ := value.(*Outage)
	return tracker
}

// outages holds the tracker of each pool Open made; a pool lives as long as the process.
var outages sync.Map

// SetLog says where the lines about Postgres going away and coming back go.
func (tracker *Outage) SetLog(log *slog.Logger) {
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	tracker.log = log
	tracker.mu.Unlock()
}

// Recent says whether Postgres is away, or was within the last duration. A process
// that was cut off from it cannot tell, for that long, who else was.
func (tracker *Outage) Recent(duration time.Duration) bool {
	if tracker == nil {
		return false
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	return tracker.away || time.Since(tracker.backAt) < duration
}

// Away says whether Postgres is away now.
func (tracker *Outage) Away() bool {
	if tracker == nil {
		return false
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	return tracker.away
}

// AwayFor is how long Postgres has been away without a break, 0 when it is not.
func (tracker *Outage) AwayFor() time.Duration {
	if tracker == nil {
		return 0
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if !tracker.away {
		return 0
	}
	return time.Since(tracker.since)
}

// Total is how long Postgres has been away in all, the present outage included.
func (tracker *Outage) Total() time.Duration {
	if tracker == nil {
		return 0
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.away {
		return tracker.total + time.Since(tracker.since)
	}
	return tracker.total
}

// State reports the outage as metrics read it: whether Postgres is away now,
// how many outages and recoveries this process saw, total time spent away
// including the present outage, and how long the last completed outage was.
func (tracker *Outage) State() (away bool, outages, recoveries uint64, total, last time.Duration) {
	if tracker == nil {
		return false, 0, 0, 0, 0
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	total, last = tracker.total, tracker.last
	if tracker.away {
		total += time.Since(tracker.since)
	}
	return tracker.away, tracker.outages, tracker.recoveries, total, last
}

// Wait returns once Postgres is not away, or ctx ends.
func (tracker *Outage) Wait(ctx context.Context) error {
	if tracker != nil {
		tracker.mu.Lock()
		back := tracker.back
		away := tracker.away
		tracker.mu.Unlock()
		if away {
			select {
			case <-back:
			case <-ctx.Done():
			}
		}
	}
	return ctx.Err()
}

// Retry runs f again, once Postgres is back, for as long as it fails because
// Postgres is away. It returns the first other result, or what ends ctx. Once ctx
// ends in the wait for Postgres, f is not run again, whether or not it reads ctx.
func Retry(ctx context.Context, pool *pgxpool.Pool, f func() error) error {
	tracker := Of(pool)
	for {
		err := f()
		if err == nil || !IsAway(err) {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		// An error that has not been seen to mark Postgres away (it is back already,
		// or the error was a stale connection's) is tried again after a moment.
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return err
		}
		if ended := tracker.Wait(ctx); ended != nil {
			return ended
		}
	}
}

// IsAway says whether err is the database being away rather than a question it
// answered: a connection that ended or could not be made, or Postgres itself
// shutting down or not accepting connections yet (SQLSTATE class 57 and 08).
func IsAway(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08") || (strings.HasPrefix(pgErr.Code, "57") && pgErr.Code != "57014") // 57014: a query cancelled.
	}
	// A file's error is never the database's, though syscall.Errno satisfies
	// net.Error: a missing segment or a full disk must fail the job, not cancel
	// it as if Postgres were away (found in the merge queue).
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	var connectErr *pgconn.ConnectError
	var opErr *net.OpError
	return errors.As(err, &connectErr) || errors.As(err, &opErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		strings.Contains(err.Error(), "conn closed")
}

// goneAway is called with every error a query or connection met.
func (tracker *Outage) goneAway(err error) {
	if !tracker.opened.Load() || !IsAway(err) {
		return
	}
	tracker.mu.Lock()
	if tracker.away {
		tracker.mu.Unlock()
		return
	}
	tracker.away, tracker.since, tracker.back = true, time.Now(), make(chan struct{})
	tracker.outages++
	log := tracker.log
	tracker.mu.Unlock()
	if log == nil {
		log = slog.Default()
	}
	log.Warn("Postgres is away; requests that need it wait, and workers go on", "cause", awayCause(err))
	go tracker.watch()
}

// awayCause says in fixed words why Postgres is away: library text is never
// logged.
func awayCause(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "57") {
		return causeRestarting
	}
	return causeConnectionFailed
}

// watch connects until Postgres answers as a primary, then says so.
func (tracker *Outage) watch() {
	if tracker.pool != nil {
		// The connections the pool has are the old server's.
		tracker.pool.Reset()
	}
	for {
		if tracker.reachable() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	tracker.mu.Lock()
	tracker.away = false
	tracker.backAt = time.Now()
	tracker.last = time.Since(tracker.since)
	tracker.total += tracker.last
	tracker.recoveries++
	close(tracker.back)
	log, away := tracker.log, tracker.last
	tracker.mu.Unlock()
	if log == nil {
		log = slog.Default()
	}
	log.Info("Postgres is back", "was away", away.Round(time.Millisecond))
}

func (tracker *Outage) reachable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, tracker.probe)
	if err != nil {
		return false
	}
	defer conn.Close(context.Background()) //nolint:errcheck
	// A demoted primary answers too, and cannot be written to.
	var readOnly string
	return conn.QueryRow(ctx, "SHOW transaction_read_only").Scan(&readOnly) == nil && readOnly == "off"
}

// The tracer is how the failures of every query and connection reach the tracker
// without each call site reporting its own.

func (tracker *Outage) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (tracker *Outage) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	tracker.goneAway(data.Err)
}

func (tracker *Outage) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	return ctx
}

func (tracker *Outage) TraceConnectEnd(_ context.Context, data pgx.TraceConnectEndData) {
	tracker.goneAway(data.Err)
}
