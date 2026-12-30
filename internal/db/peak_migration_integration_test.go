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

// The peak migration only adds columns and a table an earlier release never
// reads or writes, without raising minimum_revision: a film read before it has
// no peak (never a low one), an earlier release's insert of a reading still
// works and has none, a peak that is half set or heavier in its picture than in
// the whole is refused, a scan goes with its reading, and the previous release
// still opens the upgraded database.
func TestPeakMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the drop below.
	t.Cleanup(admin.Close)
	const name = "peak_upgrade"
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
		if entry.Name() >= "0047" {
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
	const insert = `INSERT INTO readings (id, kind, token, state, reader, tracks) VALUES (gen_random_uuid(), 'video', $1, 'read', 5, '{}') RETURNING id::text`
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
		if entry.Name() >= "0048" {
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
	hasPeak := func(id string) bool {
		t.Helper()
		var has bool
		if err := pool.QueryRow(ctx, `SELECT num_nonnulls(peak_bps, video_peak_bps, init_bytes, peak_exact) > 0
			OR EXISTS (SELECT 1 FROM peak_scans WHERE id = $1::uuid) FROM readings WHERE id = $1::uuid`, id).Scan(&has); err != nil {
			t.Fatalf("reading whether reading %s has a peak: %v", id, err)
		}
		return has
	}
	if hasPeak(before) {
		t.Fatal("the upgrade gave a film read before it a peak or a scan")
	}
	var minimum int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimum); err != nil || minimum != minimumBefore {
		t.Fatalf("minimum_revision is %d (%v), was %d: the migration is additive", minimum, err, minimumBefore)
	}
	// An earlier release's insert names none of the new columns and has no peak.
	var added string
	if err := pool.QueryRow(ctx, insert, "added").Scan(&added); err != nil {
		t.Fatalf("an old-style insert of a reading after the upgrade: %v", err)
	}
	if hasPeak(added) {
		t.Fatal("an old-style insert of a reading came out with a peak")
	}

	for _, each := range []struct {
		name, set string
		refused   bool
	}{
		{"a bound", "peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = 4096, peak_exact = false", false},
		{"an exact peak", "peak_bps = 9000000, video_peak_bps = 9000000, init_bytes = 0, peak_exact = true", false},
		{"no peak", "peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL", false},
		{"a rate and nothing else", "peak_bps = 9000000", true},
		{"no exactness", "peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = 4096", true},
		{"a picture heavier than the whole", "peak_bps = 9000000, video_peak_bps = 9000001, init_bytes = 4096, peak_exact = true", true},
		{"no rate at all", "peak_bps = 0, video_peak_bps = 0, init_bytes = 4096, peak_exact = true", true},
		{"negative init bytes", "peak_bps = 9000000, video_peak_bps = 8000000, init_bytes = -1, peak_exact = true", true},
	} {
		_, err := pool.Exec(ctx, "UPDATE readings SET "+each.set+" WHERE id = $1::uuid", added)
		if each.refused && err == nil {
			t.Errorf("%s was accepted", each.name)
		}
		if !each.refused && err != nil {
			t.Errorf("%s was refused: %v", each.name, err)
		}
	}

	if _, err := pool.Exec(ctx, "INSERT INTO peak_scans (id) VALUES ($1::uuid)", added); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM readings WHERE id = $1::uuid", added); err != nil {
		t.Fatalf("deleting a reading that has a scan: %v", err)
	}
	var scans int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM peak_scans WHERE id = $1::uuid", added).Scan(&scans); err != nil || scans != 0 {
		t.Fatalf("a reading's scan outlived it: %d scans (%v)", scans, err)
	}

	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
