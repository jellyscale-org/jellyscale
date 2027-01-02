package servertest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv"
)

// The Postgres test/integration.sh started is shared with other checks, so each
// check makes its own database and login role, and removes them when it ends.

// Database is one a check made for itself, owned by a login role of its own,
// which is the user the server signs in as.
type Database struct {
	Name     string
	User     string
	Password string // The server's secret for this check. Unique, so that an answer or a log line holding it is caught.
}

// NewDatabase makes an empty database owned by a new role.
func NewDatabase(t *testing.T) Database {
	t.Helper()
	user, password := NewRole(t)
	name := "jellyscale_test_" + RandomHex(t, 6)
	t.Cleanup(func() { DropDatabase(t, name) })
	RunSQL(t, "postgres", "CREATE DATABASE "+Quote(name)+" OWNER "+Quote(user))
	return Database{Name: name, User: user, Password: password}
}

// NewRole makes a login role whose password is unique to the check.
func NewRole(t *testing.T) (string, string) {
	t.Helper()
	name := "jellyscale_test_" + RandomHex(t, 6)
	password := "role-secret-" + RandomHex(t, 12)
	t.Cleanup(func() { RunSQL(t, "postgres", "DROP ROLE IF EXISTS "+Quote(name)) })
	RunSQL(t, "postgres", "CREATE ROLE "+Quote(name)+" LOGIN PASSWORD '"+password+"'")
	return name, password
}

func DropDatabase(t *testing.T, name string) {
	t.Helper()
	RunSQL(t, "postgres", "DROP DATABASE IF EXISTS "+Quote(name)+" WITH (FORCE)")
}

func Quote(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

// Connect opens a superuser connection to database on the Postgres the run started.
func Connect(t *testing.T, database string) *pgx.Conn {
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

// PostgresAddress is the host and port the test Postgres listens on.
func PostgresAddress(t *testing.T) (string, uint16) {
	t.Helper()
	cfg, err := pgx.ParseConfig(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Host, cfg.Port
}

// RunSQL runs sql on database as the superuser, failing the check on an error.
func RunSQL(t *testing.T, database, sql string, args ...any) {
	t.Helper()
	conn := Connect(t, database)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// CountRows runs a query that returns one count on database.
func CountRows(t *testing.T, database, sql string, args ...any) int {
	t.Helper()
	conn := Connect(t, database)
	defer conn.Close(context.Background())
	var count int
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&count); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return count
}

// TablesIn lists the tables of the public schema of database.
func TablesIn(t *testing.T, database string) []string {
	t.Helper()
	conn := Connect(t, database)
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

// MarkExists says whether database holds the mark of a set-up: the table
// migration one creates.
func MarkExists(t *testing.T, database string) bool {
	t.Helper()
	return CountRows(t, database, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'jellyscale_schema'") == 1
}

// Mark reads the revision and the minimum revision of the database's mark.
func Mark(t *testing.T, database string) (int, int) {
	t.Helper()
	conn := Connect(t, database)
	defer conn.Close(context.Background())
	var revision, minimum int
	if err := conn.QueryRow(context.Background(), "SELECT revision, minimum_revision FROM jellyscale_schema").Scan(&revision, &minimum); err != nil {
		t.Fatal(err)
	}
	return revision, minimum
}

// MarkRows counts the mark's rows: one when replicas agree on the set-up.
func MarkRows(t *testing.T, database string) int {
	t.Helper()
	return CountRows(t, database, "SELECT count(*) FROM jellyscale_schema")
}

// WaitingOnAdvisory counts the sessions of database waiting for an advisory lock.
func WaitingOnAdvisory(t *testing.T, database string) int {
	t.Helper()
	return CountRows(t, "postgres", "SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND wait_event_type = 'Lock' AND wait_event = 'advisory'", database)
}

// holdKey is an advisory lock only the checks take; the server never does.
const holdKey = 730101

// holdMarkSQL makes the creation of the mark wait until the check releases holdKey.
// The migration that creates the mark is then held inside its transaction, with
// the migration lock taken, while the check starts the other replicas.
const holdMarkSQL = `
CREATE FUNCTION test_hold_mark() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands() WHERE object_identity = 'public.jellyscale_schema') THEN
    PERFORM pg_advisory_lock(730101);
    PERFORM pg_advisory_unlock(730101);
  END IF;
END $$;
CREATE EVENT TRIGGER test_hold_mark ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION test_hold_mark();`

const dropHoldMarkSQL = `
DROP EVENT TRIGGER IF EXISTS test_hold_mark;
DROP FUNCTION IF EXISTS test_hold_mark();`

// HoldMarkCreation holds the creation of the mark until the returned release runs.
func HoldMarkCreation(t *testing.T, database string) (release func()) {
	t.Helper()
	t.Cleanup(func() { RunSQL(t, database, dropHoldMarkSQL) })
	RunSQL(t, database, holdMarkSQL)
	holder := Connect(t, database)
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
CREATE FUNCTION test_fail_row() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'test set-up stop: the set-up is stopped before the mark is written';
END $$;
CREATE FUNCTION test_fail_mark() RETURNS event_trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_event_trigger_ddl_commands() WHERE object_identity = 'public.jellyscale_schema') THEN
    EXECUTE 'CREATE TRIGGER test_fail_row BEFORE INSERT ON public.jellyscale_schema FOR EACH ROW EXECUTE FUNCTION test_fail_row()';
  END IF;
END $$;
CREATE EVENT TRIGGER test_fail_mark ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION test_fail_mark();`

const dropFailMarkSQL = `
DROP EVENT TRIGGER IF EXISTS test_fail_mark;
DROP FUNCTION IF EXISTS test_fail_mark();
DROP FUNCTION IF EXISTS test_fail_row() CASCADE;`

// FailMarkCreation makes the creation of the mark fail until the returned
// remove runs.
func FailMarkCreation(t *testing.T, database string) (remove func()) {
	t.Helper()
	t.Cleanup(func() { RunSQL(t, database, dropFailMarkSQL) })
	RunSQL(t, database, failMarkSQL)
	return func() { RunSQL(t, database, dropFailMarkSQL) }
}

// NoPictureJobs keeps workers from queueing the jobs that keep pictures, for a
// test of what a scan and a request do with a picture that has no copy yet. A
// job would otherwise run only when the first scan beat the worker's first pass.
func NoPictureJobs(t *testing.T, database string) {
	t.Helper()
	RunSQL(t, database, `CREATE OR REPLACE FUNCTION no_picture_jobs() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END';
		CREATE OR REPLACE TRIGGER no_picture_jobs BEFORE INSERT ON subtitle_jobs
		FOR EACH ROW WHEN (NEW.kind = 'pictures' AND NEW.state = 'queued') EXECUTE FUNCTION no_picture_jobs()`)
}
