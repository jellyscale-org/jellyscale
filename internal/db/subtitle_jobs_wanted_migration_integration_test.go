//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// The wanted-windows migration adds only a column an earlier release ignores and
// defaults it to none, without raising minimum_revision: a subtitle job from before
// it, and one an earlier release queues after it, want no window.
func TestSubtitleJobsWantedMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "subtitle_jobs_wanted_upgrade"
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
		if entry.Name() >= "0053" {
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
	const insert = "INSERT INTO subtitle_jobs (key, item_id, source_id, idx) VALUES ($1, 'film', 'file', 3)"
	if _, err := pool.Exec(ctx, insert, "before"); err != nil {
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
		if entry.Name() >= "0054" {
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
	// An empty list, not NULL: the worker and the stream side append to it and read its end.
	wantsNothing := func(key string) bool {
		t.Helper()
		var none bool
		if err := pool.QueryRow(ctx, "SELECT coalesce(wanted = '{}', false) FROM subtitle_jobs WHERE key = $1", key).Scan(&none); err != nil {
			t.Fatalf("reading the wanted windows of %s: %v", key, err)
		}
		return none
	}
	if !wantsNothing("before") {
		t.Error("a job from before the migration wants a window or has no list, want an empty list")
	}
	// An earlier release's insert that omits wanted still works and wants nothing.
	if _, err := pool.Exec(ctx, insert, "after"); err != nil {
		t.Fatalf("an old-style job insert after upgrade: %v", err)
	}
	if !wantsNothing("after") {
		t.Error("a job an earlier release queues after the migration wants a window or has no list, want an empty list")
	}
	if _, err := pool.Exec(ctx, "UPDATE subtitle_jobs SET wanted = NULL WHERE key = 'after'"); err == nil {
		t.Error("a job's wanted windows were set to NULL, want the list kept")
	}
	if _, err := pool.Exec(ctx, "UPDATE subtitle_jobs SET wanted = ARRAY[4, 1] WHERE key = 'after'"); err != nil {
		t.Fatal(err)
	}
	var windows []int32
	if err := pool.QueryRow(ctx, "SELECT wanted FROM subtitle_jobs WHERE key = 'after'").Scan(&windows); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(windows, []int32{4, 1}) {
		t.Errorf("a job's wanted windows are %v, want [4 1] in the order they were put", windows)
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
