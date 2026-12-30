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

// The track picks migration adds only a table an earlier release ignores:
// minimum_revision is not raised and existing profile inserts keep working.
func TestTrackPicksMigrationIsAdditiveAndKeepsMinimumRevision(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "track_picks_upgrade"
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
		if entry.Name() >= "0038" {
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
	var accountID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject) VALUES ('https://id.example.test', 'track-picks') RETURNING id::text`).Scan(&accountID); err != nil {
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
		if entry.Name() >= "0039" {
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
	var profileID string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		t.Fatalf("an old-style profile insert after upgrade: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		VALUES ($1::uuid, '5eb97db7-0e14-4f7e-a883-38f7173f875f', 'a.0', 'a.1')`, profileID); err != nil {
		t.Fatalf("storing track picks after upgrade: %v", err)
	}
	var latest int
	if err := pool.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&latest); err != nil {
		t.Fatal(err)
	}
	// Reopening at the current revision is idempotent and keeps the picks.
	again, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatalf("reopening at revision %d: %v", latest, err)
	}
	var revisionAgain int
	if err := again.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&revisionAgain); err != nil {
		again.Close()
		t.Fatal(err)
	}
	if revisionAgain != latest {
		t.Errorf("reopening changed revision from %d to %d", latest, revisionAgain)
	}
	if count := countTrackPicks(t, again, profileID); count != 1 {
		t.Errorf("track picks after reopening: %d rows, want 1", count)
	}
	again.Close()
	// An earlier release at the prior revision still opens the upgraded database.
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
	migrationSource = target
	var revisionAfterOld int
	if err := pool.QueryRow(ctx, "SELECT revision FROM jellyscale_schema").Scan(&revisionAfterOld); err != nil {
		t.Fatal(err)
	}
	if revisionAfterOld != latest {
		t.Errorf("the previous release changed revision from %d to %d", latest, revisionAfterOld)
	}
	// Deleting the profile cascades its kept picks.
	if _, err := pool.Exec(ctx, `DELETE FROM profiles WHERE id = $1::uuid`, profileID); err != nil {
		t.Fatal(err)
	}
	if count := countTrackPicks(t, pool, profileID); count != 0 {
		t.Errorf("track picks after deleting the profile: %d rows, want 0", count)
	}
}

func countTrackPicks(t *testing.T, pool *pgxpool.Pool, profileID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid`, profileID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
