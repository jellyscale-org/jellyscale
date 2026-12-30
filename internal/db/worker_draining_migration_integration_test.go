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

// The worker draining migration adds transcode_nodes.draining (default false)
// and updates worker_scale_demand to exclude draining workers from worker_cores
// without raising minimum_revision or losing jellyscale_scaler's SELECT grant.
func TestWorkerDrainingMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const name = "worker_draining_upgrade"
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
		if entry.Name() >= "0068" {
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
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, seen_at) VALUES ('active', 'worker', 4, now())`); err != nil {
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
		if entry.Name() >= "0069" {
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
		t.Fatalf("minimum_revision changed from %d to %d; 0068 must not raise it", minimumBefore, minimumAfter)
	}
	var draining bool
	if err := pool.QueryRow(ctx, "SELECT draining FROM transcode_nodes WHERE id = 'active'").Scan(&draining); err != nil {
		t.Fatal(err)
	}
	if draining {
		t.Fatal("existing worker row defaulted to draining = true, want false")
	}
	var granted bool
	if err := pool.QueryRow(ctx, "SELECT has_table_privilege('jellyscale_scaler', 'worker_scale_demand', 'SELECT')").Scan(&granted); err != nil {
		t.Fatalf("check grant: %v", err)
	}
	if !granted {
		t.Fatal("jellyscale_scaler lost SELECT on worker_scale_demand after 0068")
	}

	// Verify worker_scale_demand excludes draining workers from worker_cores:
	// With active=4 and draining=12, excluding draining gives AVG=4 so a 5-core
	// job demands 2 + ceil(5/4) = 4 workers (counting it would give AVG=8 -> 3).
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, seen_at, draining) VALUES ('leaving', 'worker', 12, now(), true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
		VALUES ('h', '{}', 'viewer', 0, 0, 'running', 'leaving', now() + interval '1 hour', 5)`); err != nil {
		t.Fatal(err)
	}
	var desired float64
	if err := pool.QueryRow(ctx, "SELECT desired_workers FROM worker_scale_demand").Scan(&desired); err != nil {
		t.Fatal(err)
	}
	if desired != 4 {
		t.Fatalf("desired_workers = %v, want 4 (draining worker must be excluded from worker_cores)", desired)
	}

	migrationSource = older
	if old, err := openDSN(ctx, address.String()); err != nil {
		t.Fatalf("previous release opening upgraded database: %v", err)
	} else {
		old.Close()
	}
}
