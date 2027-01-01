//go:build integration

package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

func openTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	testDB := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, db.Settings{
		Host:     host,
		Port:     port,
		Name:     testDB.Name,
		User:     testDB.User,
		Password: testDB.Password,
		TLS:      "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestSessionLocksSingleConnectionMultipleLocations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openTestDB(t)

	locks := db.NewSessionLocks(pool)
	defer locks.Close()

	names := []string{"watch:alpha", "watch:beta", "watch:gamma", "watch:delta", "watch:epsilon"}
	for _, name := range names {
		lost, ok, err := locks.Acquire(ctx, name)
		if err != nil {
			t.Fatalf("Acquire(%s): %v", name, err)
		}
		if !ok || lost == nil {
			t.Fatalf("Acquire(%s) = (%v, %v), want acquired", name, lost, ok)
		}
	}

	if got := locks.HeldCount(); got != len(names) {
		t.Fatalf("HeldCount() = %d, want %d", got, len(names))
	}
	pid := locks.BackendPID()
	if pid == 0 {
		t.Fatal("BackendPID() = 0, want active Postgres backend PID")
	}

	// Verify Postgres sees exactly 1 backend holding all 5 advisory locks.
	var lockCount, pidCount int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT pid)
		FROM pg_locks
		WHERE locktype = 'advisory' AND pid = $1`, pid).Scan(&lockCount, &pidCount); err != nil {
		t.Fatal(err)
	}
	if lockCount != len(names) || pidCount != 1 {
		t.Fatalf("pg_locks for pid %d: count=%d distinct_pids=%d, want %d and 1", pid, lockCount, pidCount, len(names))
	}

	// Re-acquiring an already-held lock must be idempotent without double-counting.
	if _, ok, err := locks.Acquire(ctx, "watch:alpha"); err != nil || !ok {
		t.Fatalf("re-acquire watch:alpha: ok=%v err=%v", ok, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = $1`, pid).Scan(&lockCount); err != nil {
		t.Fatal(err)
	}
	if lockCount != len(names) {
		t.Fatalf("re-acquire double-counted advisory lock: got %d, want %d", lockCount, len(names))
	}

	// Releasing one lock leaves the others intact on the same connection.
	locks.Release(ctx, "watch:gamma")
	if got := locks.HeldCount(); got != len(names)-1 {
		t.Fatalf("HeldCount after release = %d, want %d", got, len(names)-1)
	}
	if got := locks.BackendPID(); got != pid {
		t.Fatalf("BackendPID changed after single release: %d -> %d", pid, got)
	}
}

func TestSessionLocksExclusivityAndSessionDropRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := openTestDB(t)

	first := db.NewSessionLocks(pool)
	defer first.Close()
	second := db.NewSessionLocks(pool)
	defer second.Close()

	lostA, ok, err := first.Acquire(ctx, "watch:films")
	if err != nil || !ok {
		t.Fatalf("first.Acquire(watch:films): ok=%v err=%v", ok, err)
	}
	lostB, ok, err := first.Acquire(ctx, "watch:shows")
	if err != nil || !ok {
		t.Fatalf("first.Acquire(watch:shows): ok=%v err=%v", ok, err)
	}

	// Second worker cannot acquire a location owned by the first worker.
	if _, ok, err := second.Acquire(ctx, "watch:films"); err != nil || ok {
		t.Fatalf("second.Acquire(watch:films) while held: ok=%v err=%v, want false/nil", ok, err)
	}

	// Kill the first worker's pinned lock session on Postgres.
	pid := first.BackendPID()
	// With a timeout it returns once the backend is gone; without one the lock may still be held.
	if _, err := pool.Exec(ctx, "SELECT pg_terminate_backend($1, 10000)", pid); err != nil {
		t.Fatal(err)
	}

	// Check detects the dropped session and immediately revokes every held lock.
	if err := first.Check(ctx); err == nil {
		t.Fatal("first.Check() after pg_terminate_backend succeeded, want error")
	}
	for name, ch := range map[string]<-chan struct{}{"watch:films": lostA, "watch:shows": lostB} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("lost channel for %s was not closed immediately on session drop", name)
		}
	}
	if first.HeldCount() != 0 {
		t.Fatalf("first.HeldCount() after drop = %d, want 0", first.HeldCount())
	}

	// Second worker can now take over leadership.
	lostTakeover, ok, err := second.Acquire(ctx, "watch:films")
	if err != nil || !ok || lostTakeover == nil {
		t.Fatalf("second.Acquire(watch:films) after drop: ok=%v err=%v", ok, err)
	}

	// First worker reconnects cleanly on its next Acquire without getting stuck.
	if _, ok, err := first.Acquire(ctx, "watch:shows"); err != nil || !ok {
		t.Fatalf("first.Acquire(watch:shows) after reconnect: ok=%v err=%v", ok, err)
	}
}
