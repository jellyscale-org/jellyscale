//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// The stored-run migration adds only a column an earlier release ignores and
// defaults it to 0, without raising minimum_revision: a job row from before it,
// and one an earlier release queues after it, record no stored run.
func TestTranscodeJobsStoredToMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "transcode_jobs_stored_to_upgrade"
	for _, statement := range []string{"DROP DATABASE IF EXISTS " + name, "CREATE DATABASE " + name} {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") }) //nolint:errcheck
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name

	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	older := fstest.MapFS{}
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0042" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		older["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = older
	pool, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state)
		VALUES ($1, '{}'::jsonb, 'viewer', 3, 9, 'done') RETURNING id`
	var before int64
	if err := pool.QueryRow(ctx, insert, "before").Scan(&before); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var minimumBefore int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0043" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		target["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = target
	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var minimumAfter int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAfter); err != nil {
		t.Fatal(err)
	}
	if minimumAfter != minimumBefore {
		t.Fatalf("minimum_revision changed from %d to %d; the migration is additive", minimumBefore, minimumAfter)
	}
	var storedTo int
	if err := pool.QueryRow(ctx, "SELECT stored_to FROM transcode_jobs WHERE id = $1", before).Scan(&storedTo); err != nil {
		t.Fatal(err)
	}
	if storedTo != 0 {
		t.Errorf("a job from before the migration has stored_to %d, want 0", storedTo)
	}
	// An earlier release's insert that omits stored_to still works and records no run.
	var after int64
	if err := pool.QueryRow(ctx, insert, "after").Scan(&after); err != nil {
		t.Fatalf("an old-style job insert after upgrade: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT stored_to FROM transcode_jobs WHERE id = $1", after).Scan(&storedTo); err != nil || storedTo != 0 {
		t.Errorf("a job an earlier release queues after the migration has stored_to %d (error %v), want 0", storedTo, err)
	}
	if err := pool.QueryRow(ctx, "UPDATE transcode_jobs SET stored_to = 19 WHERE id = $1 RETURNING stored_to", after).Scan(&storedTo); err != nil || storedTo != 19 {
		t.Errorf("a worker recording a stored run: stored_to %d, error %v; want 19", storedTo, err)
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
