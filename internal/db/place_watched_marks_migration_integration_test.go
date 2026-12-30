//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// The place_watched_marks migration only adds a table earlier releases never
// read or write and leaves places and minimum_revision unchanged, so rolling
// upgrades and rollbacks keep existing places intact and profile deletes
// cascade cleanly even under an earlier release.
func TestPlaceWatchedMarksMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const name = "place_watched_marks_upgrade"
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
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	password, _ := address.User.Password()
	settings := Settings{
		Host:     address.Hostname(),
		Port:     uint16(port),
		Name:     name,
		User:     address.User.Username(),
		Password: password,
		TLS:      "disable",
	}

	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	older := fstest.MapFS{}
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0064" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		older["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = older

	pool, err := Open(ctx, settings)
	if err != nil {
		t.Fatalf("open before migration 0064: %v", err)
	}
	var minBefore int
	if err := pool.QueryRow(ctx, `SELECT minimum_revision FROM public.jellyscale_schema`).Scan(&minBefore); err != nil {
		t.Fatal(err)
	}
	const accountID = "00000000-0000-4000-8000-000000000002"
	const profileID = "11111111-1111-4111-8111-111111111112"
	const titleID = "22222222-2222-4222-8222-222222222223"
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, issuer, subject) VALUES ($1::uuid, 'https://issuer.example.test', 'subj-2')`, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, account_id) VALUES ($1::uuid, $2::uuid)`, profileID, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms, moved_at, played_at) VALUES ($1::uuid, $2::uuid, 0, clock_timestamp(), clock_timestamp())`, profileID, titleID); err != nil {
		t.Fatal(err)
	}
	pool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0065" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		target["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = target
	pool, err = Open(ctx, settings)
	if err != nil {
		t.Fatalf("open after migration 0064: %v", err)
	}
	defer pool.Close()

	var minAfter int
	if err := pool.QueryRow(ctx, `SELECT minimum_revision FROM public.jellyscale_schema`).Scan(&minAfter); err != nil {
		t.Fatal(err)
	}
	if minAfter != minBefore {
		t.Errorf("minimum_revision raised from %d to %d; additive migration must not raise it", minBefore, minAfter)
	}
	var played bool
	if err := pool.QueryRow(ctx, `SELECT played_at IS NOT NULL FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, titleID).Scan(&played); err != nil {
		t.Fatal(err)
	}
	if !played {
		t.Errorf("existing played_at lost across migration")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO place_watched_marks (profile_id, title_id, watched, marked_at) VALUES ($1::uuid, $2::uuid, true, clock_timestamp())`, profileID, titleID); err != nil {
		t.Fatalf("insert into place_watched_marks: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO place_continue_overrides (profile_id, show_id, episode_id, at, marked_at) VALUES ($1::uuid, $2::uuid, NULL, clock_timestamp(), clock_timestamp())`, profileID, titleID); err != nil {
		t.Fatalf("insert into place_continue_overrides: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM profiles WHERE id = $1::uuid`, profileID); err != nil {
		t.Fatalf("delete profile: %v", err)
	}
	for _, table := range []string{"place_watched_marks", "place_continue_overrides"} {
		var left int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE profile_id = $1::uuid`, profileID).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Errorf("%s has %d rows after deleting profile, want 0 (cascade)", table, left)
		}
	}
}
