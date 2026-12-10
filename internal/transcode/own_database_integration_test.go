//go:build integration

package transcode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
)

// Each engine test has a database of its own, copied from one this process migrated, so no test sees
// another's rows, locks or sessions, whichever tests were dealt into the process before it.

var (
	migratedOnce sync.Once
	migratedName string // The database the copies are made from; TestMain drops it.
	migratedErr  error
	ownDatabases sync.Map // A top-level test's name to its database's DSN, so every kit of the test and its subtests shares it.
)

// ownDatabase is the DSN of the test's own database, shared with its subtests. The first call makes it
// and drops it when the (sub)test that called ends, after the cleanups registered later, the stray check
// among them.
func ownDatabase(t *testing.T) string {
	t.Helper()
	top, _, _ := strings.Cut(t.Name(), "/")
	if dsn, ok := ownDatabases.Load(top); ok {
		return dsn.(string)
	}
	shared := testenv.DatabaseURL(t)
	migratedOnce.Do(func() { migratedName, migratedErr = migrate(shared) })
	if migratedErr != nil {
		t.Fatalf("migrating the database the tests copy: %v", migratedErr)
	}
	name := "engine_test_" + randomHex(t)
	superuser(t, shared, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+" TEMPLATE "+pgx.Identifier{migratedName}.Sanitize())
	t.Cleanup(func() {
		ownDatabases.Delete(top)
		superuser(t, shared, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	})
	dsn := withDatabase(t, shared, name)
	ownDatabases.Store(top, dsn)
	return dsn
}

// migrate makes a database and runs the server's migrations in it, leaving no session in it, which
// a copy would refuse.
func migrate(shared string) (string, error) {
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	name := "engine_migrated_" + hex.EncodeToString(suffix)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, shared)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return "", err
	}
	parsed, err := url.Parse(shared)
	if err != nil {
		return "", err
	}
	parsed.Path = "/" + name
	pool, err := dbtest.OpenDSN(ctx, parsed.String())
	if err != nil {
		return "", err
	}
	pool.Close()
	return name, nil
}

// dropMigrated drops the database the copies were made from, once every test has ended.
func dropMigrated(shared string) {
	if migratedName == "" {
		return
	}
	ctx := context.Background()
	if conn, err := pgx.Connect(ctx, shared); err == nil {
		_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{migratedName}.Sanitize()+" WITH (FORCE)")
		conn.Close(ctx)
	}
}

func superuser(t *testing.T, dsn, sql string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func withDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	return parsed.String()
}

func randomHex(t *testing.T) string {
	t.Helper()
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(suffix)
}
