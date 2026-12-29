//go:build integration

package collection

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

type delayedListFiles struct {
	store.Store
	listFn func(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error)
}

func (f *delayedListFiles) Check(context.Context) string { return "" }

func (f *delayedListFiles) List(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error) {
	if f.listFn != nil {
		return f.listFn(ctx, folder)
	}
	return f.Store.List(ctx, folder)
}

// Simulates SMB/NFS cache delay where a remotely hinted folder returns
// ErrNotFound on early reads, then becomes visible before the retry window ends.
func TestExternalHintRetriesDelayedFolderCreation(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	ctx := context.Background()
	folder := "Films/Silver Pine (2025)"
	key := folder + "/Silver Pine (2025).mkv"
	posix := store.NewPosix(dir)
	if err := posix.Put(ctx, key, bytesReader(nonBlankTestBytes(31, 4096))); err != nil {
		t.Fatal(err)
	}

	var listCalls atomic.Int32
	st := &delayedListFiles{
		Store: posix,
		listFn: func(ctx context.Context, f string) ([]store.Object, []store.Skipped, error) {
			if f == folder && listCalls.Add(1) <= 2 {
				return nil, nil, store.ErrNotFound
			}
			return posix.List(ctx, f)
		},
	}

	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder, External: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Pool:                  pool,
		Locations:             []Location{{Name: "films", Files: st}},
		Worker:                "worker-ext",
		Out:                   io.Discard,
		Disagree:              func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		ExternalRetryBackoffs: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
	}

	// Attempts 0 and 1: folder not visible yet -> hint retained with incremented attempts.
	for wantAttempt := 1; wantAttempt <= 2; wantAttempt++ {
		if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
		didWork, _, err := scanner.runHints(ctx)
		if err != nil {
			t.Fatalf("attempt %d runHints failed: %v", wantAttempt, err)
		}
		if didWork {
			t.Fatalf("attempt %d should keep retrying without reporting progress", wantAttempt)
		}
		var attempts int
		if err := pool.QueryRow(ctx, "SELECT attempts FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&attempts); err != nil {
			t.Fatalf("attempt %d hint was dropped too early: %v", wantAttempt, err)
		}
		if attempts != wantAttempt {
			t.Fatalf("attempts = %d, want %d", attempts, wantAttempt)
		}
	}

	// Attempt 2: folder becomes visible -> film committed and hint deleted.
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	didWork, _, err := scanner.runHints(ctx)
	if err != nil {
		t.Fatalf("final runHints failed: %v", err)
	}
	if !didWork {
		t.Fatal("expected runHints to commit once folder became visible")
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources WHERE store_key = $1", key); n != 1 {
		t.Fatalf("media_sources count = %d, want 1", n)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scan_hints"); n != 0 {
		t.Fatalf("scan_hints remaining = %d, want 0", n)
	}
}

// Simulates SMB/NFS directory cache lag where an existing folder initially
// appears unchanged (only previously known file), then the new file appears.
func TestExternalHintRetriesUnchangedFolderUntilNewFileAppears(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	ctx := context.Background()
	folder := "Films/Amber Coast (2025)"
	oldKey := folder + "/Amber Coast (2025) - 720p.mkv"
	newKey := folder + "/Amber Coast (2025) - 1080p.mkv"
	posix := store.NewPosix(dir)
	if err := posix.Put(ctx, oldKey, bytesReader(nonBlankTestBytes(41, 4096))); err != nil {
		t.Fatal(err)
	}

	// Seed the first file cleanly.
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	scanner := &Scanner{
		Pool:                  pool,
		Locations:             []Location{{Name: "films", Files: posix}},
		Worker:                "worker-ext",
		Out:                   io.Discard,
		Disagree:              func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		ExternalRetryBackoffs: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
	}
	if _, _, err := scanner.runHints(ctx); err != nil {
		t.Fatal(err)
	}

	// Add second file on disk later; first external inspection still sees only oldKey.
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder, External: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	didWork, _, err := scanner.runHints(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if didWork {
		t.Fatal("unchanged external folder should retry instead of clearing immediately")
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1 AND attempts = 1", folder); n != 1 {
		t.Fatalf("expected external hint kept at attempts=1, got %d", n)
	}

	// Now the new file becomes visible over SMB/NFS.
	if err := posix.Put(ctx, newKey, bytesReader(nonBlankTestBytes(42, 4096))); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	didWork, _, err = scanner.runHints(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !didWork {
		t.Fatal("expected external retry to discover newly visible file")
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources WHERE store_key = $1", newKey); n != 1 {
		t.Fatalf("new file count = %d, want 1", n)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scan_hints"); n != 0 {
		t.Fatalf("scan_hints remaining = %d, want 0", n)
	}
}

// Verifies an external hint that never appears gives up after the bounded retry
// count and never blocks other hints waiting in the queue.
func TestExternalHintGivesUpBoundedAndDoesNotBlockOthers(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	ctx := context.Background()
	ghostFolder := "Films/Ghost Folder (2025)"
	realFolder := "Films/Cedar Bay (2025)"
	realKey := realFolder + "/Cedar Bay (2025).mkv"
	posix := store.NewPosix(dir)
	if err := posix.Put(ctx, realKey, bytesReader(nonBlankTestBytes(51, 4096))); err != nil {
		t.Fatal(err)
	}

	if err := AddHints(ctx, pool, []Hint{
		{Location: "films", Folder: ghostFolder, External: true},
		{Location: "films", Folder: realFolder, External: false},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Pool:                  pool,
		Locations:             []Location{{Name: "films", Files: posix}},
		Worker:                "worker-ext",
		Out:                   io.Discard,
		Disagree:              func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		ExternalRetryBackoffs: []time.Duration{time.Minute, time.Minute},
	}

	// First pass backs off ghostFolder by 1 minute and still commits realFolder immediately.
	if _, _, err := scanner.runHints(ctx); err != nil {
		t.Fatal(err)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources WHERE store_key = $1", realKey); n != 1 {
		t.Fatalf("healthy sibling hint was blocked; realKey count = %d, want 1", n)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scan_hints WHERE folder = $1 AND attempts = 1", ghostFolder); n != 1 {
		t.Fatalf("expected ghostFolder retained with attempts=1, got %d", n)
	}

	// Advance past remaining retry limit (2 retries -> 3rd not-found clears it).
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := scanner.runHints(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scan_hints"); n != 0 {
		t.Fatalf("ghostFolder was not cleared after bounded retries; remaining = %d", n)
	}
}

// Verifies requeueHintFailed releases this worker's lease when a newer hint
// arrived while listing was in flight, so the row does not stall for leaseTime.
func TestRequeueHintFailedReleasesLeaseWhenSuperseded(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	ctx := context.Background()
	folder := "Films/Superseded Folder (2025)"

	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder, External: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimDueHints(ctx, pool, "worker-a", 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimDueHints = (%v, %v), want 1 hint", claimed, err)
	}
	// Advance last_seen_at to simulate a newer hint arriving mid-inspection.
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET last_seen_at = clock_timestamp() + interval '10 seconds' WHERE location = 'films' AND folder = $1", folder); err != nil {
		t.Fatal(err)
	}
	if err := requeueHintFailed(ctx, pool, claimed[0], "worker-a", nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	var worker *string
	var lease *time.Time
	if err := pool.QueryRow(ctx, "SELECT worker, lease_expires_at FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&worker, &lease); err != nil {
		t.Fatal(err)
	}
	if worker != nil || lease != nil {
		t.Fatalf("lease was not released on superseded requeue: worker=%v lease=%v", worker, lease)
	}
}

// Verifies a fresh external hint resets attempts > 0 (outside pending stability
// checks) so a new event gets a fresh bounded visibility retry budget.
func TestAddHintsResetsAttemptsOnFreshExternalHint(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	ctx := context.Background()
	folder := "Films/Retry Reset (2025)"

	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder, External: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET attempts = 4 WHERE location = 'films' AND folder = $1", folder); err != nil {
		t.Fatal(err)
	}
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder, External: true}); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := pool.QueryRow(ctx, "SELECT attempts FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Fatalf("attempts = %d after fresh external hint, want 0", attempts)
	}
}

// Verifies external hint bursts exceeding MaxTargetedBatch cannot bypass the
// remote catch-up cooldown even when Interval is shorter than 1 minute.
func TestExternalHintBurstRespectsCatchUpPacing(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	ctx := context.Background()
	posix := store.NewPosix(dir)

	// Record a scan that finished 10 seconds ago (past Interval=5s, inside 1m catch-up cooldown).
	if _, err := pool.Exec(ctx, `INSERT INTO scans (trigger, state, started_at, ended_at)
		VALUES ('scheduled', 'finished', clock_timestamp() - interval '15 seconds', clock_timestamp() - interval '10 seconds')`); err != nil {
		t.Fatal(err)
	}
	if err := AddHints(ctx, pool, []Hint{
		{Location: "films", Folder: "Films/Burst One", External: true},
		{Location: "films", Folder: "Films/Burst Two", External: true},
		{Location: "films", Folder: "Films/Burst Three", External: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Pool:                  pool,
		Locations:             []Location{{Name: "films", Files: posix}},
		Worker:                "worker-pace",
		Out:                   io.Discard,
		Interval:              5 * time.Second,
		MaxTargetedBatch:      2,
		Disagree:              func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		ExternalRetryBackoffs: []time.Duration{time.Minute},
	}
	_, queued, err := scanner.runHints(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if queued {
		t.Fatal("external hint burst bypassed remote catch-up cooldown and queued a full scan")
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'"); n != 0 {
		t.Fatalf("waiting scans = %d, want 0", n)
	}
}
