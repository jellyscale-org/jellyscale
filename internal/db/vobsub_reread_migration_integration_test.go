//go:build integration

package db

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// Reader 7 lists every language of a VobSub index, which reader 6 did not, and
// reads nothing else differently. The migration that comes with it records every
// reading that is not a pair's as read by 7, so an upgrade has the pairs read
// again and no film, text subtitle file or sound file; a reading no file refers
// to is never claimed, so it is recorded too. It leaves minimum_revision as it
// is, so the previous release still opens the upgraded database.
func TestTheVobSubMigrationLeavesOnlyPairsToBeReadAgain(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the drop below.
	t.Cleanup(admin.Close)
	const name = "vobsub_reread_upgrade"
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
		if entry.Name() >= "0050" {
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

	// Each reading is what reader 6 left, but for the one an older reader left.
	readings := []struct {
		name, kind, container, state string
		file, partner                string // The file that holds it and its .sub; no file for "".
		reader, want                 int
	}{
		{"a film", "video", "mkv", "read", "", "", 6, 8},
		{"an mp4 film", "video", "mp4", "read", "", "", 6, 7},
		{"a film that could not be read", "video", "", "failed", "", "", 6, 8},
		{"a text subtitle file", "subtitle", "", "read", "Film.en.srt", "", 6, 8},
		{"a picture subtitle file", "subtitle", "", "read", "Film.es.sup", "", 6, 8},
		{"a sound file", "audio", "", "read", "Film.it.mka", "", 6, 8},
		{"a reading no file refers to", "subtitle", "", "read", "", "", 6, 8},
		{"a VobSub pair", "subtitle", "", "read", "Film.idx", "Film.sub", 6, 6},
		{"a VobSub pair that could not be read", "subtitle", "", "failed", "Film.de.idx", "Film.de.sub", 6, 6},
		{"a VobSub pair of the reader before", "subtitle", "", "read", "Film.fr.idx", "Film.fr.sub", 5, 5},
		{"a film of the reader before", "video", "mkv", "read", "", "", 5, 5},
	}
	const item, copyID = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	idOf := func(at int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+at) }
	type statement struct {
		sql  string
		args []any
	}
	seed := []statement{
		{"INSERT INTO items (id) VALUES ($1::uuid)", []any{item}},
		{"INSERT INTO media_sources (id, item_id, store_key, size, object_etag) VALUES ($1::uuid, $2::uuid, 'Film.mkv', 1, 'etag')", []any{copyID, item}},
	}
	for at, each := range readings {
		seed = append(seed, statement{`INSERT INTO readings (id, kind, media_source_id, token, container, state, reader, claimed_reader)
			VALUES ($1::uuid, $2, $3::uuid, $4, NULLIF($5, ''), $6, $7, $7)`, []any{idOf(at), each.kind, copyID, fmt.Sprintf("token %d", at), each.container, each.state, each.reader}})
		if each.file != "" {
			seed = append(seed, statement{"INSERT INTO side_files (media_source_id, key, partner_key, reading_id) VALUES ($1::uuid, $2, $3, $4::uuid)",
				[]any{copyID, each.file, each.partner, idOf(at)}})
		}
	}
	for _, each := range seed {
		if _, err := pool.Exec(ctx, each.sql, each.args...); err != nil {
			pool.Close()
			t.Fatalf("seeding with %q: %v", each.sql, err)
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
		if entry.Name() >= "0056" {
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
	for at, each := range readings {
		var reader int
		if err := pool.QueryRow(ctx, "SELECT reader FROM readings WHERE id = $1::uuid", idOf(at)).Scan(&reader); err != nil {
			t.Fatalf("reading of %s: %v", each.name, err)
		}
		if reader != each.want {
			t.Errorf("%s, read by %d, is recorded as read by %d after the upgrade, want %d", each.name, each.reader, reader, each.want)
		}
	}
	var minimum int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimum); err != nil || minimum != minimumBefore {
		t.Fatalf("minimum_revision is %d (%v), was %d: the migration leaves it", minimum, err, minimumBefore)
	}

	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
