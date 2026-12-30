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

// The reported position migration adds only a column an earlier release
// ignores and backfills it from the last known position, without raising
// minimum_revision.
func TestPlaybackReportedPositionMigrationBackfillsAndIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "reported_position_upgrade"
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
		if entry.Name() >= "0039" {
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
	for _, row := range []struct {
		link      string
		position  any
		fileStart int64
	}{
		{"row-a", int64(12345), 500},
		{"row-b", nil, 700},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
			VALUES (convert_to($1, 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, $2, $3)`,
			row.link, row.fileStart, row.position); err != nil {
			pool.Close()
			t.Fatal(err)
		}
	}
	var minimumBefore int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0040" {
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
	for _, row := range []struct {
		link string
		want int64
	}{
		{"row-a", 12345},
		{"row-b", 700},
	} {
		var got int64
		if err := pool.QueryRow(ctx, `SELECT reported_position_ms FROM playbacks WHERE link_hash = convert_to($1, 'UTF8')`, row.link).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != row.want {
			t.Errorf("%s reported_position_ms is %d, want %d", row.link, got, row.want)
		}
	}
	// An earlier release's insert that omits reported_position_ms still works.
	var oldInsertID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-old', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 300, 9000)
		RETURNING id::text`).Scan(&oldInsertID); err != nil {
		t.Fatalf("an old-style playback insert after upgrade: %v", err)
	}
	var oldReported *int64
	if err := pool.QueryRow(ctx, `SELECT reported_position_ms FROM playbacks WHERE id = $1::uuid`, oldInsertID).Scan(&oldReported); err != nil {
		t.Fatal(err)
	}
	if oldReported != nil {
		t.Errorf("an old-style insert set reported_position_ms to %d, want null", *oldReported)
	}
	latest, err := latestRevision()
	if err != nil {
		t.Fatal(err)
	}
	again, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	var revisionAgain int
	if err := again.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&revisionAgain); err != nil {
		again.Close()
		t.Fatal(err)
	}
	again.Close()
	if revisionAgain != latest {
		t.Errorf("reopening changed revision from %d to %d", latest, revisionAgain)
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
