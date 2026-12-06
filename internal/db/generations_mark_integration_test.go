//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// A release from before the transcode store kept pieces in generations would read and write pieces where a removal
// deletes them, so once the database has them no such release starts against it.
func TestAReleaseFromBeforeGenerationsIsRefused(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS generations_mark"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE generations_mark"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE IF EXISTS generations_mark WITH (FORCE)") }) //nolint:errcheck
	// Its own database: a Config's ConnString is the string it was parsed from, whatever its Database says.
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/generations_mark"
	pool, err := openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()

	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	older := fstest.MapFS{}
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0026" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		older["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = older
	pool, err = openDSN(ctx, address.String())
	if err == nil {
		pool.Close()
		t.Fatal("a release at revision 25 started against a database with generations")
	}
	if !strings.Contains(err.Error(), "needs schema revision 26 or newer") {
		t.Errorf("a release at revision 25 was refused with %v, want that the database needs revision 26", err)
	}
}
