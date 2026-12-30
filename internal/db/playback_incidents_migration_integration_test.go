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

// The incidents migration only adds four nullable columns an earlier release
// neither reads nor writes, empty on every playback it finds, without raising
// minimum_revision: an earlier release's insert and report still work and leave
// them as they were, the columns take the incident a refused ask writes and
// forget it as a healthy report does, and the previous release still opens the
// upgraded database.
func TestPlaybackIncidentsMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the drop below.
	t.Cleanup(admin.Close)
	const name = "playback_incidents_upgrade"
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
		if entry.Name() >= "0049" {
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
	// A playback an earlier release is serving, with a report in.
	if _, err := pool.Exec(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-a', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 500, 12000)`); err != nil {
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
		if entry.Name() >= "0050" {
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

	const incident = `num_nonnulls(incident_used_ms, incident_at, healthy_since, healthy_from_ms)`
	var set int
	if err := pool.QueryRow(ctx, `SELECT `+incident+` FROM playbacks WHERE link_hash = convert_to('row-a', 'UTF8')`).Scan(&set); err != nil {
		t.Fatal(err)
	}
	if set != 0 {
		t.Errorf("an existing playback has %d of its four incident columns set, want none", set)
	}

	// An earlier release's insert names none of the new columns and leaves them empty.
	var insertID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-old', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 300, 9000)
		RETURNING id::text, `+incident).Scan(&insertID, &set); err != nil {
		t.Fatalf("an old-style playback insert after upgrade: %v", err)
	}
	if set != 0 {
		t.Errorf("an old-style insert set %d incident columns, want none", set)
	}

	// A refused ask of this release writes the incident, and a report of an earlier
	// release moves the position alone and leaves the incident where it was.
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET incident_used_ms = 7000, incident_at = '2026-01-02 03:00:00+00', healthy_since = '2026-01-02 03:00:10+00', healthy_from_ms = 61000
		WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("a refused ask charging the incident: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET position_ms = 15000 WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("an earlier release's report: %v", err)
	}
	var kept bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(incident_used_ms = 7000 AND incident_at = '2026-01-02 03:00:00+00'::timestamptz
			AND healthy_since = '2026-01-02 03:00:10+00'::timestamptz AND healthy_from_ms = 61000 AND position_ms = 15000, false)
		FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("the incident a refused ask wrote, or the position an earlier release's report moved, did not read back as written")
	}
	// A report that forgives the incident writes NULL for all four.
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET incident_used_ms = NULL, incident_at = NULL, healthy_since = NULL, healthy_from_ms = NULL WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("a report forgiving the incident: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT `+incident+` FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&set); err != nil || set != 0 {
		t.Errorf("a report that forgave the incident left %d of its columns set (%v)", set, err)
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
