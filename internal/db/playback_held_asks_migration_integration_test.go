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

// The held-asks migration adds only two nullable moments an earlier release
// ignores, empty on every playback it finds, without raising minimum_revision.
func TestPlaybackHeldAsksMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "playback_held_asks_upgrade"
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
		if entry.Name() >= "0046" {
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
		if entry.Name() >= "0047" {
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
	var heldAt, flaggedAt *string
	if err := pool.QueryRow(ctx, `SELECT held_at::text, behind_flagged_at::text FROM playbacks WHERE link_hash = convert_to('row-a', 'UTF8')`).Scan(&heldAt, &flaggedAt); err != nil {
		t.Fatal(err)
	}
	if heldAt != nil || flaggedAt != nil {
		t.Errorf("an existing playback has held_at set %v and behind_flagged_at set %v, want neither", heldAt != nil, flaggedAt != nil)
	}
	// An earlier release's insert that omits both still works and leaves both empty.
	var insertID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-old', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 300, 9000)
		RETURNING id::text, held_at::text, behind_flagged_at::text`).Scan(&insertID, &heldAt, &flaggedAt); err != nil {
		t.Fatalf("an old-style playback insert after upgrade: %v", err)
	}
	if heldAt != nil || flaggedAt != nil {
		t.Errorf("an old-style insert set held_at %v and behind_flagged_at %v, want neither", heldAt != nil, flaggedAt != nil)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET held_at = now(), behind_flagged_at = now() WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatal(err)
	}
	var set bool
	if err := pool.QueryRow(ctx, `SELECT held_at IS NOT NULL AND behind_flagged_at IS NOT NULL FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&set); err != nil || !set {
		t.Errorf("a report and a held ask could not note the playback: %v, %v", set, err)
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
