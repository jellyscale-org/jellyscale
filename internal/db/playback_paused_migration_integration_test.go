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

// The paused marker migration adds only a column an earlier release ignores
// and defaults it false, without raising minimum_revision.
func TestPlaybackPausedMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "playback_paused_upgrade"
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
		if entry.Name() >= "0040" {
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
	if _, err := pool.Exec(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-a', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 500, 0)`); err != nil {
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
		if entry.Name() >= "0041" {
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
	var rowPaused bool
	if err := pool.QueryRow(ctx, `SELECT paused FROM playbacks WHERE link_hash = convert_to('row-a', 'UTF8')`).Scan(&rowPaused); err != nil {
		t.Fatal(err)
	}
	if rowPaused {
		t.Error("an existing playback was marked paused")
	}
	// An earlier release's insert that omits paused still works and is not paused.
	var insertID string
	var insertPaused bool
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-old', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 300, 9000)
		RETURNING id::text, paused`).Scan(&insertID, &insertPaused); err != nil {
		t.Fatalf("an old-style playback insert after upgrade: %v", err)
	}
	if insertPaused {
		t.Error("an old-style playback insert was marked paused")
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET paused = true WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatal(err)
	}
	var updated bool
	if err := pool.QueryRow(ctx, `SELECT paused FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Error("a report could not mark a playback paused")
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
