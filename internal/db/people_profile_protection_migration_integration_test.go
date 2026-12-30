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

func TestProfileProtectionMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const name = "profile_protection_upgrade"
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
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	older := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0070" {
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
	var accountID, profileID, deviceID string
	if err := pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name)
		VALUES ('https://id.example.test', 'upgrade-sub', 'Parent') RETURNING id::text`).Scan(&accountID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, 'Parent') RETURNING id::text`, accountID).Scan(&profileID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', decode('01020304', 'hex')) RETURNING id::text`,
		accountID, profileID).Scan(&deviceID); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	var minBefore int
	if err := pool.QueryRow(ctx, `SELECT minimum_revision FROM jellyscale_schema`).Scan(&minBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	migrationSource = original
	pool, err = openDSN(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	var minAfter int
	if err := pool.QueryRow(ctx, `SELECT minimum_revision FROM jellyscale_schema`).Scan(&minAfter); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if minAfter != minBefore {
		pool.Close()
		t.Fatalf("minimum_revision changed from %d to %d; 0070 is additive", minBefore, minAfter)
	}
	var pinHash *string
	var failed int
	var limited, pinRequired, shared bool
	if err := pool.QueryRow(ctx, `SELECT a.pin_hash, a.pin_failed_attempts, p.limited, d.pin_required, d.shared
		FROM accounts a JOIN profiles p ON p.account_id = a.id JOIN devices d ON d.account_id = a.id
		WHERE a.id = $1::uuid`, accountID).Scan(&pinHash, &failed, &limited, &pinRequired, &shared); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	if pinHash != nil || failed != 0 || limited || pinRequired || shared {
		pool.Close()
		t.Fatalf("unexpected defaults after 0070: pinHash=%v failed=%d limited=%v pinRequired=%v shared=%v", pinHash, failed, limited, pinRequired, shared)
	}
	pool.Close()

	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("previous release failed to open upgraded db: %v", err)
	} else {
		old.Close()
	}
}
