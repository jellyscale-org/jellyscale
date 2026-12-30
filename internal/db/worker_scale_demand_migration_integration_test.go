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

// The worker_scale_demand view migration adds only a definer-rights read-only
// view without raising minimum_revision, so an earlier release can still open
// the upgraded database and the view answers the warm floor on an empty install.
func TestWorkerScaleDemandMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const name = "worker_scale_demand_upgrade"
	// Create jellyscale_scaler before the migration runs so we verify the
	// conditional grant. Register cleanup before database cleanup (LIFO) so
	// the database and its grants are dropped before the role.
	var createdRole bool
	if err := admin.QueryRow(ctx, "SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'jellyscale_scaler')").Scan(&createdRole); err != nil {
		t.Fatal(err)
	}
	if createdRole {
		if _, err := admin.Exec(ctx, "CREATE ROLE jellyscale_scaler LOGIN"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Exec(context.Background(), "DROP ROLE IF EXISTS jellyscale_scaler") }) //nolint:errcheck
	}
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
		if entry.Name() >= "0057" {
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
	var minimumBefore int
	if err := pool.QueryRow(ctx, "SELECT minimum_revision FROM jellyscale_schema").Scan(&minimumBefore); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	pool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0058" {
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
	var desired float64
	if err := pool.QueryRow(ctx, "SELECT desired_workers FROM worker_scale_demand").Scan(&desired); err != nil {
		t.Fatalf("query worker_scale_demand: %v", err)
	}
	if desired != 2 {
		t.Errorf("empty database desired_workers = %v, want 2", desired)
	}
	var granted bool
	if err := pool.QueryRow(ctx, "SELECT has_table_privilege('jellyscale_scaler', 'worker_scale_demand', 'SELECT')").Scan(&granted); err != nil {
		t.Fatalf("check conditional grant: %v", err)
	}
	if !granted {
		t.Error("migration did not grant SELECT on worker_scale_demand to existing jellyscale_scaler role")
	}
	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("the previous release opening the upgraded database: %v", err)
	} else {
		old.Close()
	}
}
