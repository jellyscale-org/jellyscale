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

// The profile display name migration is additive and keeps existing identities:
// existing profiles take their account's name, an earlier release's insert keeps
// working with the empty default, and minimum_revision is not raised.
func TestProfileNamesMigrationBackfillsExistingProfilesAndKeepsOldInserts(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const name = "profile_names_upgrade"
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
		if entry.Name() >= "0037" {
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
	var accountID, profileID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name)
		VALUES ('https://id.example.test', 'profile-names-subject', 'Ada') RETURNING id::text`).Scan(&accountID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var minimumBefore int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	migrationSource = original
	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var profileName string
	if err := pool.QueryRow(ctx, `SELECT name FROM profiles WHERE id = $1::uuid`, profileID).Scan(&profileName); err != nil {
		t.Fatal(err)
	}
	if profileName != "Ada" {
		t.Fatalf("the existing profile's name after upgrade is %q, want Ada", profileName)
	}
	var minimumAfter int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAfter); err != nil {
		t.Fatal(err)
	}
	if minimumAfter != minimumBefore {
		t.Fatalf("minimum_revision changed from %d to %d; the migration is additive", minimumBefore, minimumAfter)
	}
	// An earlier release's insert of a new profile omits name and still works.
	var oldInsertName string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING name`, accountID).Scan(&oldInsertName); err != nil {
		t.Fatalf("an old-style profile insert after upgrade: %v", err)
	}
	if oldInsertName != "" {
		t.Fatalf("an old-style profile insert got name %q, want the empty default", oldInsertName)
	}
}
