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
// every existing profile of an account takes its account's name, an account
// with no name leaves profiles empty without copying its email, an earlier
// release's insert keeps working with the empty default, minimum_revision is
// not raised, and a second startup leaves upgraded names untouched.
func TestProfileNamesMigrationBackfillsExistingProfilesAndIsIdempotent(t *testing.T) {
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
	var namedAccount, emptyAccount string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, email)
		VALUES ('https://id.example.test', 'profile-names-subject', 'Ada', 'ada@example.test') RETURNING id::text`).Scan(&namedAccount); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, email)
		VALUES ('https://id.example.test', 'profile-names-empty', '', 'secret-email@example.test') RETURNING id::text`).Scan(&emptyAccount); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var namedFirst, namedSecond, emptyProfile string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, namedAccount).Scan(&namedFirst); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, namedAccount).Scan(&namedSecond); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text`, emptyAccount).Scan(&emptyProfile); err != nil {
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
		if entry.Name() >= "0038" {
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
	var firstAfter, secondAfter, emptyAfter string
	if err := pool.QueryRow(ctx, `SELECT name FROM profiles WHERE id = $1::uuid`, namedFirst).Scan(&firstAfter); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM profiles WHERE id = $1::uuid`, namedSecond).Scan(&secondAfter); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM profiles WHERE id = $1::uuid`, emptyProfile).Scan(&emptyAfter); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if firstAfter != "Ada" || secondAfter != "Ada" {
		pool.Close()
		t.Fatalf("the existing profiles' names after upgrade are %q and %q, want both Ada", firstAfter, secondAfter)
	}
	if emptyAfter != "" {
		pool.Close()
		t.Fatalf("a profile of an account with no name got %q, want empty and never its email", emptyAfter)
	}
	var minimumAfter int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAfter); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if minimumAfter != minimumBefore {
		pool.Close()
		t.Fatalf("minimum_revision changed from %d to %d; the migration is additive", minimumBefore, minimumAfter)
	}
	// An earlier release's insert of a new profile omits name and still works.
	var oldInsertID, oldInsertName string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id) VALUES ($1::uuid) RETURNING id::text, name`, namedAccount).Scan(&oldInsertID, &oldInsertName); err != nil {
		pool.Close()
		t.Fatalf("an old-style profile insert after upgrade: %v", err)
	}
	if oldInsertName != "" {
		pool.Close()
		t.Fatalf("an old-style profile insert got name %q, want the empty default", oldInsertName)
	}
	// A directly stored name, including unsafe legacy text, is not rewritten by a
	// later startup.
	const legacyName = "Legacy\u202eName"
	var legacyID string
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, namedAccount, legacyName).Scan(&legacyID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, row := range []struct {
		id   string
		want string
	}{
		{namedFirst, "Ada"},
		{namedSecond, "Ada"},
		{emptyProfile, ""},
		{oldInsertID, ""},
		{legacyID, legacyName},
	} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT name FROM profiles WHERE id = $1::uuid`, row.id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != row.want {
			t.Fatalf("after a second startup profile %s is named %q, want %q", row.id, got, row.want)
		}
	}
	var minimumAgain int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumAgain); err != nil {
		t.Fatal(err)
	}
	if minimumAgain != minimumBefore {
		t.Fatalf("minimum_revision changed again from %d to %d on the second startup", minimumBefore, minimumAgain)
	}
}
