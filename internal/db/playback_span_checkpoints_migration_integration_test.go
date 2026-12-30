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

// The span-checkpoints migration only adds four nullable columns an earlier
// release neither reads nor writes, empty on every playback it finds and beside
// a span anchor it leaves as it was, without raising minimum_revision: an earlier
// release's insert and its move of the anchor still work, the columns take the
// checkpoints a report writes, and the previous release still opens the upgraded
// database.
func TestPlaybackSpanCheckpointsMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the drop below.
	t.Cleanup(admin.Close)
	const name = "playback_span_checkpoints_upgrade"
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
		if entry.Name() >= "0048" {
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
	// A playback an earlier release is judging: its span anchor is set.
	if _, err := pool.Exec(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, made_ms, made_at)
		VALUES (convert_to('row-a', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 500, 0, 40000, '2026-01-02 03:04:05+00')`); err != nil {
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
		if entry.Name() >= "0049" {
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

	const checkpoints = `num_nonnulls(recovery_ms, recovery_at, spent_ms, spent_at)`
	var set int
	var anchored bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(made_ms = 40000 AND made_at = '2026-01-02 03:04:05+00'::timestamptz, false), `+checkpoints+`
		FROM playbacks WHERE link_hash = convert_to('row-a', 'UTF8')`).Scan(&anchored, &set); err != nil {
		t.Fatal(err)
	}
	if set != 0 {
		t.Errorf("an existing playback has %d of its four checkpoint columns set, want none", set)
	}
	if !anchored {
		t.Error("an existing playback's span anchor changed, want 40000 at 2026-01-02 03:04:05+00")
	}

	// An earlier release's insert names none of the new columns and leaves them empty.
	var insertID string
	if err := pool.QueryRow(ctx, `INSERT INTO playbacks (link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms)
		VALUES (convert_to('row-old', 'UTF8'), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}'::jsonb, 300, 9000)
		RETURNING id::text, `+checkpoints).Scan(&insertID, &set); err != nil {
		t.Fatalf("an old-style playback insert after upgrade: %v", err)
	}
	if set != 0 {
		t.Errorf("an old-style insert set %d checkpoint columns, want none", set)
	}

	// A report of this release writes the span's six columns together, and a report of
	// an earlier release moves the anchor alone and leaves the checkpoints where they were.
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET made_ms = 20000, made_at = '2026-01-02 03:00:00+00',
			recovery_ms = 60000, recovery_at = '2026-01-02 03:00:40+00', spent_ms = 72000, spent_at = '2026-01-02 03:01:10+00'
		WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("a report writing the span: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET made_ms = 90000, made_at = '2026-01-02 03:02:00+00' WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("an earlier release moving the anchor: %v", err)
	}
	var kept bool
	if err := pool.QueryRow(ctx, `SELECT COALESCE(recovery_ms = 60000 AND recovery_at = '2026-01-02 03:00:40+00'::timestamptz
			AND spent_ms = 72000 AND spent_at = '2026-01-02 03:01:10+00'::timestamptz AND made_ms = 90000, false)
		FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("the checkpoints a report wrote, or the anchor an earlier release moved, did not read back as written")
	}
	// A report that finds none writes NULL for the whole span.
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET recovery_ms = NULL, recovery_at = NULL, spent_ms = NULL, spent_at = NULL WHERE id = $1::uuid`, insertID); err != nil {
		t.Fatalf("a report clearing the checkpoints: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT `+checkpoints+` FROM playbacks WHERE id = $1::uuid`, insertID).Scan(&set); err != nil || set != 0 {
		t.Errorf("a report that cleared the checkpoints left %d of them set (%v)", set, err)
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
