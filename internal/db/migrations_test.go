package db

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

// A migration set is a numbered sequence with no gaps and no repeats. Anything
// else is refused before a connection is made to the database.
func TestBrokenMigrationSetsAreRefused(t *testing.T) {
	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"a gap", map[string]string{"0001_mark.sql": "one", "0003_engine.sql": "three"}},
		{"a repeated number", map[string]string{"0001_mark.sql": "one", "0001_again.sql": "again"}},
		{"an unnumbered file", map[string]string{"0001_mark.sql": "one", "notes.txt": "not a migration"}},
		{"a badly numbered file", map[string]string{"0001_mark.sql": "one", "0002_engine.sql": "two", "0002x_extra.sql": "extra"}},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			files := fstest.MapFS{}
			for name, body := range item.files {
				files["migrations/"+name] = &fstest.MapFile{Data: []byte(body)}
			}
			migrationSource = files
			if _, err := latestRevision(); err == nil {
				t.Errorf("a broken migration set was accepted")
			}
		})
	}
}

// The check happens before the connection: a broken set is named even when no
// Postgres is listening at the address given to Open.
func TestBrokenMigrationsStopBeforeConnecting(t *testing.T) {
	original := migrationSource
	t.Cleanup(func() { migrationSource = original })
	files := fstest.MapFS{"migrations/0001_mark.sql": &fstest.MapFile{Data: []byte("one")}, "migrations/0003_engine.sql": &fstest.MapFile{Data: []byte("three")}}
	migrationSource = files
	_, err := Open(context.Background(), Settings{Host: "127.0.0.1", Port: 1, Name: "films", User: "viewer", Password: "secret", TLS: "disable"})
	if err == nil || !strings.Contains(err.Error(), "while checking the database") {
		t.Errorf("Open with broken migrations returned %v, want a refusal from the migration check", err)
	}
}
