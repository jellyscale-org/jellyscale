package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// What counts as Postgres being away: a connection that ended or could not be
// made, and Postgres's own shutdown (57P01 is what a switchover sends); a query
// the database answered, or a caller who gave up, is not.
func TestWhichErrorsMeanPostgresIsAway(t *testing.T) {
	for _, c := range []struct {
		err  error
		away bool
	}{
		{io.EOF, true},
		{fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true},
		{&pgconn.PgError{Severity: "FATAL", Code: "57P01"}, true},
		{&pgconn.PgError{Code: "57P03"}, true},
		{&pgconn.PgError{Code: "08006"}, true},
		{errors.New("conn closed"), true},
		{&pgconn.PgError{Code: "57014"}, false}, // A cancelled query.
		{&pgconn.PgError{Code: "23505"}, false}, // A unique violation.
		{&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{fmt.Errorf("uploading: %w", missingFile()), false}, // A file's error, though syscall.Errno is a net.Error.
		{&fs.PathError{Op: "write", Path: "g0.m4s", Err: syscall.ENOSPC}, false},
		{context.Canceled, false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := IsAway(c.err); got != c.away {
			t.Errorf("IsAway(%v) = %v, want %v", c.err, got, c.away)
		}
	}
}

// A call that keeps failing for another reason is returned, not waited for, and
// one that fails once because Postgres is away is run again.
func TestRetryRunsAgainOnlyForAnOutage(t *testing.T) {
	calls := 0
	err := Retry(context.Background(), nil, func() error {
		if calls++; calls == 1 {
			return io.EOF
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Errorf("after an outage: %d calls, %v", calls, err)
	}
	other := errors.New("syntax error")
	calls = 0
	if err := Retry(context.Background(), nil, func() error { calls++; return other }); err != other || calls != 1 {
		t.Errorf("another error: %d calls, %v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Retry(ctx, nil, func() error { return io.EOF }); !errors.Is(err, io.EOF) {
		t.Errorf("a request that was given up on: %v", err)
	}
}

// A call is not run again once ctx ends in the wait for Postgres to come back,
// whether its deadline passed or its caller gave up. A call that keeps its caller's
// own deadline instead of ctx's (the playback reads do) would otherwise be a read
// nobody waits for. What comes back is what ended ctx, so a caller that left is
// still told from Postgres being away. The bubble's clock puts the end of ctx in
// the wait, past the pause before it, whatever the host's speed.
func TestRetryIsNotRunAgainAfterItsContextEndsWhilePostgresIsAway(t *testing.T) {
	for _, test := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		ends error
	}{
		{"its deadline passes", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Second)
		}, context.DeadlineExceeded},
		{"its caller gives up", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool := new(pgxpool.Pool) // Only the key the tracker is looked up by.
				outages.Store(pool, &Outage{away: true, back: make(chan struct{})})
				defer outages.Delete(pool)
				ctx, cancel := test.ctx()
				defer cancel()
				calls := 0
				err := Retry(ctx, pool, func() error { calls++; return io.EOF })
				if !errors.Is(err, test.ends) || calls != 1 {
					t.Errorf("after ctx ended in the wait for Postgres: %d calls, %v; want one call, and %v", calls, err, test.ends)
				}
			})
		})
	}
}

func missingFile() error {
	_, err := os.Open("/nonexistent/g0.m4s")
	return err
}
