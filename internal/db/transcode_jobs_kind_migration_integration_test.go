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

// The kind migration adds a text column defaulting to muxed with no CHECK
// constraint and without raising minimum_revision: existing rows backfill as
// muxed, inserts omitting kind (from an earlier replica) default to muxed, and
// inserts naming a future kind (such as audio) succeed.
func TestTranscodeJobsKindMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "transcode_jobs_kind_upgrade"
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
		if entry.Name() >= "0056" {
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
	const insert = `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state)
		VALUES ($1, '{}'::jsonb, 'viewer', 0, 0, 'queued') RETURNING id`
	var before int64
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
		if entry.Name() >= "0057" {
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

	kindOf := func(id int64) string {
		t.Helper()
		var kind string
		if err := pool.QueryRow(ctx, "SELECT kind FROM transcode_jobs WHERE id = $1", id).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		return kind
	}
	if got := kindOf(before); got != "muxed" {
		t.Errorf("existing row backfilled kind = %q, want %q", got, "muxed")
	}

	var after int64
	if err := pool.QueryRow(ctx, insert, "after").Scan(&after); err != nil {
		t.Fatalf("old-style insert omitting kind failed after upgrade: %v", err)
	}
	if got := kindOf(after); got != "muxed" {
		t.Errorf("insert omitting kind got %q, want %q", got, "muxed")
	}

	var future int64
	if err := pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, kind)
		VALUES ('future-audio', '{}'::jsonb, 'viewer', 0, 0, 'queued', 'audio') RETURNING id`).Scan(&future); err != nil {
		t.Fatalf("insert with future kind 'audio' failed: %v", err)
	}
	if got := kindOf(future); got != "audio" {
		t.Errorf("insert with kind 'audio' got %q, want %q", got, "audio")
	}

	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("previous release opening upgraded database failed: %v", err)
	} else {
		old.Close()
	}
}
