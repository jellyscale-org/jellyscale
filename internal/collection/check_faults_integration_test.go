//go:build integration

package collection

// Checks that something other than the film cuts short. They claim and run one
// check at a time, so that the fault can be put at the step it names.

import (
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// tracedPool is a migrated database of its own, and a pool on it whose
// statements the tracer sees.
func tracedPool(t *testing.T, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	address, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + database.Name
	migrated, err := dbtest.OpenDSN(context.Background(), address.String())
	if err != nil {
		t.Fatal(err)
	}
	migrated.Close()
	settings, err := pgxpool.ParseConfig(address.String())
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func run(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func holds(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) bool {
	t.Helper()
	var held bool
	if err := pool.QueryRow(context.Background(), "SELECT "+sql, args...).Scan(&held); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return held
}

// faultedStatements fails each statement it is told to, as a database that
// drops it would.
type faultedStatements struct{ faulted map[string]bool }

func (faults *faultedStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, started pgx.TraceQueryStartData) context.Context {
	if !faults.faulted[started.SQL] {
		return ctx
	}
	dropped, drop := context.WithCancel(ctx)
	drop()
	return dropped
}

func (faults *faultedStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// listedCopy is one unchecked copy of a file that is no video, as a scan leaves
// it, and a reader that checks it.
func listedCopy(t *testing.T, pool *pgxpool.Pool) (reader *Reader, copyID string) {
	t.Helper()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "film.mkv"), []byte("these bytes are no video at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := store.NewPosix(folder)
	object, err := files.Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := contentIdentity(context.Background(), files, video{Key: object.Key, Size: object.Size, Token: object.ETag})
	if err != nil {
		t.Fatal(err)
	}
	item, copyID := uuid.NewString(), uuid.NewString()
	run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
		VALUES ($1, $2, 'films', 'film.mkv', $3, $3, $4, $5, '', 'present')`, copyID, item, object.ETag, object.Size, identity)
	return &Reader{Pool: pool, Worker: "w", Locations: []Location{{Name: "films", Files: files}},
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}, copyID
}

func TestADatabaseFaultInACheckIsNeverRecordedAgainstTheFilm(t *testing.T) {
	faults := &faultedStatements{faulted: map[string]bool{ownReadingSQL: true, identitySeenSQL: true}}
	pool := tracedPool(t, faults)
	reader, copyID := listedCopy(t, pool)
	ctx := context.Background()
	job, err := reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claiming the first read: %v, %v", job, err)
	}
	reader.check(ctx, *job)

	if !holds(t, pool, "(SELECT reason IS NULL AND worker IS NULL FROM media_sources WHERE id = $1::uuid)", copyID) {
		t.Error("the database's fault is recorded on the copy")
	}
	if !holds(t, pool, `NOT EXISTS (SELECT 1 FROM readings
		WHERE state <> 'waiting' OR reason IS NOT NULL OR worker IS NOT NULL OR attempts <> 0)`) {
		t.Error("the database's fault is recorded against the film")
	}
	if again, err := reader.claimFirstRead(ctx); err != nil || again != nil {
		t.Errorf("the check was taken again at once (%v, %v): a fault that lasts would spin the readers", again, err)
	}

	faults.faulted = nil
	run(t, pool, "UPDATE media_sources SET retry_at = now() - interval '1 second'")
	job, err = reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claiming it once the fault cleared: %v, %v", job, err)
	}
	reader.check(ctx, *job)
	if !holds(t, pool, "EXISTS (SELECT 1 FROM checked_sources WHERE id = $1::uuid AND reading_state = 'failed' AND reading_reason = 'not-a-video')", copyID) {
		t.Error("the film was not read once the fault cleared")
	}
}

// movedOn is a location whose file has another version than the one listed,
// and gives the read of its identity but no other.
type movedOn struct {
	Files
	reads *int
	fault error
}

func (files movedOn) Stat(ctx context.Context, key string) (store.Object, error) {
	object, err := files.Files.Stat(ctx, key)
	object.ETag = "seen-since"
	return object, err
}

func (files movedOn) ReadRange(ctx context.Context, key string, from, length int64, _ string) ([]byte, error) {
	*files.reads++
	if *files.reads > 1 {
		return nil, files.fault
	}
	return files.Files.ReadRange(ctx, key, from, length, "")
}

func (files movedOn) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, files.fault
}

// A copy being checked again for a raised limit is in use until another version
// of its file is seen, however that check then ends.
func TestARecheckThatSeesAnotherVersionLeavesTheCopyUnchecked(t *testing.T) {
	before := raisedLimits
	t.Cleanup(func() { raisedLimits = before })
	for name, fault := range map[string]error{"a read finds it changed": store.ErrChanged, "the store then refuses": store.ErrRefused} {
		t.Run(name, func(t *testing.T) {
			raisedLimits = before
			pool := tracedPool(t, nil)
			reader, copyID := listedCopy(t, pool)
			ctx := context.Background()
			reading := uuid.NewString()
			run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, unfingerprinted_limit)
				SELECT $1, 'video', id, object_etag, 'read', $3, 'requests' FROM media_sources WHERE id = $2`, reading, copyID, readerVersion)
			run(t, pool, "UPDATE media_sources SET reading_id = $1, checked_token = object_etag WHERE id = $2", reading, copyID)
			raisedLimits = map[string]int64{"requests": 1}
			job, err := reader.claimCheck(ctx, true)
			if err != nil || job == nil {
				t.Fatalf("claiming the recheck: %v, %v", job, err)
			}
			reader.Locations[0].Files = movedOn{Files: reader.Locations[0].Files, reads: new(int), fault: fault}
			reader.check(ctx, *job)

			if !holds(t, pool, "(SELECT checked_token IS NULL AND worker IS NULL FROM media_sources WHERE id = $1::uuid)", copyID) {
				t.Error("the copy is still checked, though another version of its file was seen")
			}
			if !holds(t, pool, "(SELECT retry_at IS NULL OR retry_at <= clock_timestamp() FROM media_sources WHERE id = $1::uuid)", copyID) {
				t.Error("the check of the version just seen is not due at once")
			}
		})
	}
}

// A lapsed lease on a reading that already has a fingerprint must not blame an
// unchecked copy that merely happened to create it; only a lapsed first-read
// placeholder does.
func TestALapsedSharedReadingNeverBlamesAnUnrelatedUncheckedCopy(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copyID := listedCopy(t, pool)
	ctx := context.Background()

	shared := uuid.NewString()
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, state, worker, lease_expires_at, retry_at)
		VALUES ($1, 'video', 'shared-id', 'shared-fp', $2, 'old-token', 'waiting', 'gone', clock_timestamp() - interval '1 minute', clock_timestamp() + interval '5 minutes')`,
		shared, copyID)

	if err := reader.endLapsed(ctx); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT state = 'failed' AND reason = 'read-failed' AND worker IS NULL FROM readings WHERE id = $1::uuid)", shared) {
		t.Error("the lapsed shared reading was not recorded as failed")
	}
	if !holds(t, pool, "(SELECT reason IS NULL AND attempts = 0 AND retry_at IS NULL FROM media_sources WHERE id = $1::uuid)", copyID) {
		t.Error("a lapsed shared reading blamed an unchecked copy")
	}

	// Positive control: a lapsed first-read placeholder does record on its unchecked copy.
	placeholder := uuid.NewString()
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, state, worker, lease_expires_at, retry_at)
		VALUES ($1, 'video', 'first-id', '', $2, 'old-token', 'waiting', 'gone', clock_timestamp() - interval '1 minute', clock_timestamp() + interval '5 minutes')`,
		placeholder, copyID)

	if err := reader.endLapsed(ctx); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT reason = 'read-failed' AND attempts = 1 AND retry_at IS NOT NULL FROM media_sources WHERE id = $1::uuid)", copyID) {
		t.Error("a lapsed first-read placeholder did not record its failure on its unchecked copy")
	}
}
