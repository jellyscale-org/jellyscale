//go:build integration

package collection

import (
	"context"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

type whiteboxFiles struct {
	store.Store
	onList func(folder string)
}

func (f *whiteboxFiles) Check(context.Context) string { return "" }

func (f *whiteboxFiles) List(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error) {
	if f.onList != nil {
		f.onList(folder)
	}
	return f.Store.List(ctx, folder)
}

func openWhiteboxPool(t *testing.T, d servertest.Database) *pgxpool.Pool {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: d.Name, User: d.User, Password: d.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func nonBlankTestBytes(seed byte, size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((int(seed)*31 + i*17 + (i>>8)*7) & 0xff)
	}
	return buf
}

// Verifies a targeted commit executing while a --gone scan waits never alters
// the waiting scan's gone confirmation list.
func TestTargetedCommitPreservesWaitingGoneScan(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	st := &whiteboxFiles{Store: store.NewPosix(dir)}
	ctx := context.Background()
	if err := st.Put(ctx, "Films/Velvet Ridge (2025)/Velvet Ridge (2025).mkv", bytesReader(nonBlankTestBytes(11, 4096))); err != nil {
		t.Fatal(err)
	}

	if _, err := Request(ctx, pool, []string{"films"}); err != nil {
		t.Fatal(err)
	}
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: "Films/Velvet Ridge (2025)"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Pool:      pool,
		Locations: []Location{{Name: "films", Files: st}},
		Worker:    "worker-a",
		Out:       io.Discard,
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	didWork, queued, err := scanner.runHints(ctx)
	if err != nil {
		t.Fatalf("runHints failed: %v", err)
	}
	if !didWork || queued {
		t.Fatalf("runHints = (didWork=%v, queued=%v), want (true, false)", didWork, queued)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources WHERE store_key = 'Films/Velvet Ridge (2025)/Velvet Ridge (2025).mkv'"); n != 1 {
		t.Fatalf("expected targeted commit to insert Velvet Ridge, got %d", n)
	}
	var gone []string
	if err := pool.QueryRow(ctx, "SELECT gone FROM scans WHERE state = 'waiting'").Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0] != "films" {
		t.Fatalf("waiting --gone confirmation mutated by targeted commit: %v", gone)
	}
}

// Verifies that when a hint is superseded mid-inspection (last_seen_at advances
// before commit), the stale worker aborts without writing and leaves the newer
// hint intact.
func TestTargetedStaleHintWorkerAbortsWithoutWriting(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	dir := t.TempDir()
	ctx := context.Background()
	folder := "Films/Opal Creek (2024)"
	st := &whiteboxFiles{Store: store.NewPosix(dir)}
	if err := st.Put(ctx, folder+"/Opal Creek (2024).mkv", bytesReader(nonBlankTestBytes(21, 4096))); err != nil {
		t.Fatal(err)
	}
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: folder}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	bumped := false
	st.onList = func(f string) {
		if f == folder && !bumped {
			bumped = true
			_, _ = pool.Exec(ctx, "UPDATE scan_hints SET last_seen_at = last_seen_at + interval '10 seconds' WHERE location = 'films' AND folder = $1", folder)
		}
	}

	scanner := &Scanner{
		Pool:      pool,
		Locations: []Location{{Name: "films", Files: st}},
		Worker:    "worker-a",
		Out:       io.Discard,
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	if _, _, err := scanner.runHints(ctx); err != nil {
		t.Fatalf("runHints returned unexpected error: %v", err)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources"); n != 0 {
		t.Fatalf("stale worker wrote %d media_sources rows after hint was superseded", n)
	}
	var worker *string
	if err := pool.QueryRow(ctx, "SELECT worker FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&worker); err != nil {
		t.Fatalf("superseded hint was deleted: %v", err)
	}
	if worker != nil {
		t.Fatalf("expected lease released on superseded hint, got worker=%q", *worker)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET worker = 'other-worker', lease_expires_at = clock_timestamp() + interval '30 seconds'"); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimDueHints(ctx, pool, "worker-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 0 {
		t.Fatalf("expected leased hint skipped, claimed %d", len(claimed))
	}

	// Verify an empty curWorker (lease expired/cleared) also causes abort without writing.
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET worker = NULL, lease_expires_at = NULL, last_seen_at = clock_timestamp() - interval '1 second', settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	cleared := false
	st.onList = func(f string) {
		if f == folder && !cleared {
			cleared = true
			_, _ = pool.Exec(ctx, "UPDATE scan_hints SET worker = NULL, lease_expires_at = NULL WHERE location = 'films' AND folder = $1", folder)
		}
	}
	if _, _, err := scanner.runHints(ctx); err != nil {
		t.Fatalf("runHints returned unexpected error on cleared lease: %v", err)
	}
	if n := servertest.CountRows(t, d.Name, "SELECT count(*) FROM media_sources"); n != 0 {
		t.Fatalf("lease-cleared worker wrote %d media_sources rows", n)
	}
}

// Verifies idle workers with an empty scan_hints queue do not call Disagree.
func TestTargetedIdleQueueSkipsDisagreeCheck(t *testing.T) {
	d := servertest.NewDatabase(t)
	pool := openWhiteboxPool(t, d)
	disagreeCalls := 0
	scanner := &Scanner{
		Pool:   pool,
		Worker: "worker-idle",
		Out:    io.Discard,
		Disagree: func(context.Context, pgx.Tx) (bool, error) {
			disagreeCalls++
			return true, nil
		},
	}
	if _, _, err := scanner.runHints(context.Background()); err != nil {
		t.Fatalf("runHints failed: %v", err)
	}
	if disagreeCalls != 0 {
		t.Fatalf("idle queue called Disagree %d times, want 0", disagreeCalls)
	}
}

type byteReadCloser struct {
	data []byte
	pos  int
}

func bytesReader(data []byte) *byteReadCloser { return &byteReadCloser{data: data} }

func (b *byteReadCloser) Read(p []byte) (int, error) {
	if b.pos >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.pos:])
	b.pos += n
	return n, nil
}
