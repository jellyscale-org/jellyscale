//go:build integration

package db

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// A release from before the transcode store kept pieces in generations would read and write pieces where a removal
// deletes them, so once the database has them no such release starts against it.
func TestAReleaseFromBeforeGenerationsIsRefused(t *testing.T) {
	refusesReleaseBefore(t, "generations_mark", 26)
}

// A worker from before budgets knows none and would claim jobs past them, so once the database has them no such
// release starts against it.
func TestAReleaseFromBeforeBudgetsIsRefused(t *testing.T) {
	refusesReleaseBefore(t, "budgets_mark", 29)
}

// A release from before prepared renditions knows neither the prepare flag nor prepared_renditions, so an older
// worker or sweep would misclassify prepare jobs or remove kept renditions after a day.
func TestAReleaseFromBeforePreparedIsRefused(t *testing.T) {
	refusesReleaseBefore(t, "prepared_mark", 35)
}

// refusesReleaseBefore sets up a database named name at this release, then starts a release that has only the
// migrations before revision, which must be refused for a minimum of at least revision.
func refusesReleaseBefore(t *testing.T, name string, revision int) {
	t.Helper()
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") }) //nolint:errcheck
	// Its own database: a Config's ConnString is the string it was parsed from, whatever its Database says.
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name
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
		if entry.Name() >= fmt.Sprintf("%04d", revision) {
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
		t.Fatalf("a release at revision %d started", revision-1)
	}
	got := regexp.MustCompile(`needs schema revision (\d+) or newer`).FindStringSubmatch(err.Error())
	if got == nil {
		t.Fatalf("a release at revision %d was refused with %v, not for its revision", revision-1, err)
	}
	if minimum, _ := strconv.Atoi(got[1]); minimum < revision {
		t.Errorf("a release at revision %d was refused for revision %d, want %d or newer", revision-1, minimum, revision)
	}
}
