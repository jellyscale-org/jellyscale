//go:build integration

package db_test

import (
	"context"
	"testing"

	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

// Our connections run without JIT, whatever the database is set to: compiling a
// limited profile's lists costs far more than running them.
func TestConnectionsTurnJITOff(t *testing.T) {
	database := servertest.NewDatabase(t)
	servertest.RunSQL(t, "postgres", "ALTER DATABASE "+servertest.Quote(database.Name)+" SET jit = on")
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var jit string
	if err := pool.QueryRow(context.Background(), "SHOW jit").Scan(&jit); err != nil {
		t.Fatal(err)
	}
	if jit != "off" {
		t.Errorf("jit is %s on a pool connection, want off", jit)
	}
}
