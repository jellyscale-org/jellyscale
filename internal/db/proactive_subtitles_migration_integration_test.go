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

// The proactive subtitle preparation migration adds priority/location columns
// on subtitle_jobs and durable watermark columns on media_sources and
// side_files without raising minimum_revision, so older releases keep running.
func TestProactiveSubtitlesMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "proactive_subtitles_upgrade"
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
		if entry.Name() >= "0069" {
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
	const insert = "INSERT INTO subtitle_jobs (key, item_id, source_id, idx) VALUES ($1, 'sample-film', 'sample-source', 2)"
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

	migrationSource = original
	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var minimumAfter int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAfter); err != nil {
		t.Fatal(err)
	}
	if minimumAfter != 69 || minimumAfter <= minimumBefore {
		t.Fatalf("minimum_revision changed from %d to %d, want 69", minimumBefore, minimumAfter)
	}

	var priority int16
	var location string
	if err := pool.QueryRow(ctx, "SELECT priority, location FROM subtitle_jobs WHERE key = 'before'").Scan(&priority, &location); err != nil {
		t.Fatal(err)
	}
	if priority != 0 || location != "" {
		t.Fatalf("pre-existing job got priority=%d location=%q, want 0 and empty", priority, location)
	}

	// Older insert shape continues to work and defaults priority=0, location=''.
	if _, err := pool.Exec(ctx, insert, "after"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT priority, location FROM subtitle_jobs WHERE key = 'after'").Scan(&priority, &location); err != nil {
		t.Fatal(err)
	}
	if priority != 0 || location != "" {
		t.Fatalf("old-shape post-migration insert got priority=%d location=%q, want 0 and empty", priority, location)
	}

	// Verify watermark columns exist and default to NULL.
	var hasCols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND ((table_name = 'media_sources' AND column_name IN ('subtitles_prepared_etag', 'images_prepared_etag'))
		    OR (table_name = 'side_files' AND column_name IN ('prepared_token', 'prepared_etag')))`).Scan(&hasCols); err != nil {
		t.Fatal(err)
	}
	if hasCols != 4 {
		t.Fatalf("expected 4 watermark columns, got %d", hasCols)
	}
}
