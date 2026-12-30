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

// The failure-inputs migration adds only a nullable column an earlier release
// ignores, without raising minimum_revision: a failure record from before it,
// and one an earlier release writes after it, keep no inputs, while a record
// of this release holds them as JSON.
func TestPlaybackFailuresInputsMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs last: the cleanup below drops the database through it.
	t.Cleanup(admin.Close)
	const name = "playback_failures_inputs_upgrade"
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
		if entry.Name() >= "0044" {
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
	// What an earlier release writes: no column for inputs.
	const insert = `INSERT INTO playback_failures (kind, title_id, reason, cause, fix)
		VALUES ('refused', gen_random_uuid(), 'machines-too-slow', $1, '') RETURNING id`
	var before string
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
		if entry.Name() >= "0045" {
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
	var inputs *string
	if err := pool.QueryRow(ctx, "SELECT inputs::text FROM playback_failures WHERE id = $1::uuid", before).Scan(&inputs); err != nil {
		t.Fatal(err)
	}
	if inputs != nil {
		t.Errorf("a failure from before the migration has inputs %s, want none", *inputs)
	}
	// An earlier release's insert that omits inputs still works and keeps none.
	var after string
	if err := pool.QueryRow(ctx, insert, "after").Scan(&after); err != nil {
		t.Fatalf("an old-style failure insert after upgrade: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT inputs::text FROM playback_failures WHERE id = $1::uuid", after).Scan(&inputs); err != nil || inputs != nil {
		t.Errorf("a failure an earlier release writes after the migration has inputs %v (error %v), want none", inputs, err)
	}
	// This release's record holds its inputs as JSON.
	var recorded string
	if err := pool.QueryRow(ctx, `UPDATE playback_failures SET inputs = '{"cost": 3.6, "workers": [{"cores": 3}]}'::jsonb WHERE id = $1::uuid
		RETURNING inputs->'workers'->0->>'cores'`, after).Scan(&recorded); err != nil || recorded != "3" {
		t.Errorf("a record's inputs read back cores %q (error %v), want 3", recorded, err)
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
