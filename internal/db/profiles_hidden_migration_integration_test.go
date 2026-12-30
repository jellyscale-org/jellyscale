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

// The hidden people migration only adds a column an earlier release never reads
// or writes, without raising minimum_revision: nobody is hidden by the upgrade,
// an earlier release's insert of a person still works and shows them, a person
// hidden afterwards stays hidden through a later startup, and the previous
// release still opens the upgraded database.
func TestHiddenProfilesMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first, so it runs after the drop below.
	t.Cleanup(admin.Close)
	const name = "hidden_profiles_upgrade"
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
		if entry.Name() >= "0045" {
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
	var account, first, second string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, email)
		VALUES ('https://id.example.test', 'hidden-profiles-subject', 'Ada', 'ada@example.test') RETURNING id::text`).Scan(&account); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	for _, person := range []struct {
		name string
		id   *string
	}{{"Ada", &first}, {"Guest", &second}} {
		if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, account, person.name).Scan(person.id); err != nil {
			pool.Close()
			t.Fatal(err)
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
		if entry.Name() >= "0046" {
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
	hidden := func(id string) bool {
		t.Helper()
		var is bool
		if err := pool.QueryRow(ctx, `SELECT hidden_at IS NOT NULL FROM profiles WHERE id = $1::uuid`, id).Scan(&is); err != nil {
			t.Fatalf("reading whether profile %s is hidden: %v", id, err)
		}
		return is
	}
	minimum := func() int {
		t.Helper()
		var value int
		if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if hidden(first) || hidden(second) {
		pool.Close()
		t.Fatal("the upgrade hid a person who was there before it")
	}
	if got := minimum(); got != minimumBefore {
		pool.Close()
		t.Fatalf("minimum_revision changed from %d to %d; the migration is additive", minimumBefore, got)
	}
	// An earlier release's insert of a person names no hidden_at and shows them.
	var added string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, 'Added') RETURNING id::text`, account).Scan(&added); err != nil {
		pool.Close()
		t.Fatalf("an old-style insert of a person after the upgrade: %v", err)
	}
	if hidden(added) {
		pool.Close()
		t.Fatal("an old-style insert of a person came out hidden")
	}
	if _, err := pool.Exec(ctx, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, second); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if !hidden(second) || hidden(first) || hidden(added) {
		t.Fatalf("after a second startup the hidden flags are first %t, second %t, added %t, want only the second hidden", hidden(first), hidden(second), hidden(added))
	}
	if got := minimum(); got != minimumBefore {
		t.Fatalf("minimum_revision changed again from %d to %d on the second startup", minimumBefore, got)
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
