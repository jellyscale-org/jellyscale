//go:build integration

package main_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv"
)

// The Postgres test/integration.sh started is shared with other checks, so each
// check makes its own database and login role, and removes them when it ends.

// testDatabase is a database one check made for itself, owned by a login role of
// its own, which is the user the server signs in as.
type testDatabase struct {
	name     string
	user     string
	password string // The server's secret for this check. Unique, so that an answer or a log line holding it is caught.
}

// newDatabase makes an empty database owned by a new role.
func newDatabase(t *testing.T) testDatabase {
	t.Helper()
	user, password := newRole(t)
	name := "js301_" + randomHex(t, 6)
	t.Cleanup(func() { dropDatabase(t, name) })
	runSQL(t, "postgres", "CREATE DATABASE "+quote(name)+" OWNER "+quote(user))
	return testDatabase{name: name, user: user, password: password}
}

// newRole makes a login role whose password is unique to the check.
func newRole(t *testing.T) (string, string) {
	t.Helper()
	name := "js301_" + randomHex(t, 6)
	password := "js301-secret-" + randomHex(t, 12)
	t.Cleanup(func() { runSQL(t, "postgres", "DROP ROLE IF EXISTS "+quote(name)) })
	runSQL(t, "postgres", "CREATE ROLE "+quote(name)+" LOGIN PASSWORD '"+password+"'")
	return name, password
}

func dropDatabase(t *testing.T, name string) {
	t.Helper()
	runSQL(t, "postgres", "DROP DATABASE IF EXISTS "+quote(name)+" WITH (FORCE)")
}

func quote(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

// connect opens a superuser connection to database on the Postgres the run started.
func connect(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = database
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect to database %s: %v", database, err)
	}
	return conn
}

// postgresAddress is the host and port the test Postgres listens on.
func postgresAddress(t *testing.T) (string, uint16) {
	t.Helper()
	cfg, err := pgx.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Host, cfg.Port
}

// runSQL runs sql on database as the superuser, failing the check on an error.
func runSQL(t *testing.T, database, sql string, args ...any) {
	t.Helper()
	conn := connect(t, database)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// countRows runs a query that returns one count on database.
func countRows(t *testing.T, database, sql string, args ...any) int {
	t.Helper()
	conn := connect(t, database)
	defer conn.Close(context.Background())
	var count int
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&count); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return count
}

// tablesIn lists the tables of the public schema of database.
func tablesIn(t *testing.T, database string) []string {
	t.Helper()
	conn := connect(t, database)
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), "SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename")
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// markExists says whether database holds the mark of a set-up: the table migration
// one creates (docs/design/JS-301.md, Starting the api role).
func markExists(t *testing.T, database string) bool {
	t.Helper()
	return countRows(t, database, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'jellyscale_schema'") == 1
}

// mark reads the revision and the minimum revision of the database's mark.
func mark(t *testing.T, database string) (int, int) {
	t.Helper()
	conn := connect(t, database)
	defer conn.Close(context.Background())
	var revision, minimum int
	if err := conn.QueryRow(context.Background(), "SELECT revision, minimum_revision FROM jellyscale_schema").Scan(&revision, &minimum); err != nil {
		t.Fatal(err)
	}
	return revision, minimum
}

// The mark is one row when replicas agree on the set-up.
func markRows(t *testing.T, database string) int {
	t.Helper()
	return countRows(t, database, "SELECT count(*) FROM jellyscale_schema")
}

// waitingOnAdvisory counts the sessions of database waiting for an advisory lock.
func waitingOnAdvisory(t *testing.T, database string) int {
	t.Helper()
	return countRows(t, "postgres", "SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND wait_event_type = 'Lock' AND wait_event = 'advisory'", database)
}

// holdKey is an advisory lock only the checks take; the server never does.
const holdKey = 730101

// holdMarkSQL makes the creation of the mark wait until the check releases holdKey.
// The migration that creates the mark is then held inside its transaction, with the
// migration lock taken, while the check starts the other replicas.
const holdMarkSQL = `
CREATE FUNCTION js301_hold_mark() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands() WHERE object_identity = 'public.jellyscale_schema') THEN
    PERFORM pg_advisory_lock(730101);
    PERFORM pg_advisory_unlock(730101);
  END IF;
END $$;
CREATE EVENT TRIGGER js301_hold_mark ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION js301_hold_mark();`

const dropHoldMarkSQL = `
DROP EVENT TRIGGER IF EXISTS js301_hold_mark;
DROP FUNCTION IF EXISTS js301_hold_mark();`

// holdMarkCreation holds the creation of the mark until the returned release runs.
func holdMarkCreation(t *testing.T, database string) (release func()) {
	t.Helper()
	t.Cleanup(func() { runSQL(t, database, dropHoldMarkSQL) })
	runSQL(t, database, holdMarkSQL)
	holder := connect(t, database)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_lock($1)", holdKey); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", holdKey); err != nil {
			t.Fatal(err)
		}
	}
}

// failMarkSQL makes the first row of the mark fail to insert, after its table exists.
// A set-up that is not one transaction keeps the table it made, and the check finds
// it; a set-up that is one transaction leaves nothing.
const failMarkSQL = `
CREATE FUNCTION js301_fail_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'js301: the set-up is stopped before the mark is written';
END $$;
CREATE FUNCTION js301_fail_mark() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands() WHERE object_identity = 'public.jellyscale_schema') THEN
    EXECUTE 'CREATE TRIGGER js301_fail_row BEFORE INSERT ON public.jellyscale_schema FOR EACH ROW EXECUTE FUNCTION js301_fail_row()';
  END IF;
END $$;
CREATE EVENT TRIGGER js301_fail_mark ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION js301_fail_mark();`

const dropFailMarkSQL = `
DROP EVENT TRIGGER IF EXISTS js301_fail_mark;
DROP FUNCTION IF EXISTS js301_fail_mark();
DROP FUNCTION IF EXISTS js301_fail_row() CASCADE;`

// failMarkCreation makes the creation of the mark fail until the returned remove runs.
func failMarkCreation(t *testing.T, database string) (remove func()) {
	t.Helper()
	t.Cleanup(func() { runSQL(t, database, dropFailMarkSQL) })
	runSQL(t, database, failMarkSQL)
	return func() { runSQL(t, database, dropFailMarkSQL) }
}
