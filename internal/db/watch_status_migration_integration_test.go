//go:build integration

package db

import (
	"context"
	"io/fs"
	"net/url"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

func TestWatchStatusMigrationIsAdditive(t *testing.T) {
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	const name = "watch_status_upgrade"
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
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	password, _ := address.User.Password()
	settings := Settings{
		Host:     address.Hostname(),
		Port:     uint16(port),
		Name:     name,
		User:     address.User.Username(),
		Password: password,
		TLS:      "disable",
	}

	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	older := fstest.MapFS{}
	entries, err := fs.ReadDir(original, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0066" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		older["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}

	migrationSource = older
	oldPool, err := Open(ctx, settings)
	if err != nil {
		t.Fatalf("open older schema: %v", err)
	}
	var oldMin, oldRev int
	if err := oldPool.QueryRow(ctx, "SELECT revision, minimum_revision FROM jellyscale_schema").Scan(&oldRev, &oldMin); err != nil {
		oldPool.Close()
		t.Fatal(err)
	}
	oldPool.Close()

	target := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() >= "0067" {
			continue
		}
		body, err := fs.ReadFile(original, "migrations/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		target["migrations/"+entry.Name()] = &fstest.MapFile{Data: body}
	}
	migrationSource = target
	newPool, err := Open(ctx, settings)
	if err != nil {
		t.Fatalf("upgrade to watch_status schema: %v", err)
	}
	t.Cleanup(newPool.Close)

	var newRev, newMin int
	if err := newPool.QueryRow(ctx, "SELECT revision, minimum_revision FROM jellyscale_schema").Scan(&newRev, &newMin); err != nil {
		t.Fatal(err)
	}
	if newRev != oldRev+1 {
		t.Fatalf("revision = %d, want %d", newRev, oldRev+1)
	}
	if newMin != oldMin {
		t.Fatalf("minimum_revision changed from %d to %d; 0066 must not raise it", oldMin, newMin)
	}

	if _, err := newPool.Exec(ctx, `INSERT INTO collection_watch_status (location, configured_mode, effective_mode, health, reason, watch_count)
		VALUES ('films', 'auto', 'inotify', 'healthy', '', 4)`); err != nil {
		t.Fatalf("insert valid watch status: %v", err)
	}
	if _, err := newPool.Exec(ctx, `INSERT INTO collection_watch_status (location, configured_mode, effective_mode, health)
		VALUES ('archive', 'auto', 'invalid', 'unsupported')`); err == nil {
		t.Fatal("invalid effective_mode was accepted")
	}
	if _, err := newPool.Exec(ctx, `INSERT INTO collection_watch_status (location, configured_mode, effective_mode, health)
		VALUES ('archive', 'auto', 'scheduled-only', 'invalid')`); err == nil {
		t.Fatal("invalid health was accepted")
	}
}
