//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
)

// scaleQuery is the folded query of the optional KEDA component. Reading the
// example keeps one definition of the signal: a query that stops counting
// running jobs fails the test below.
func scaleQuery(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaledobject.yaml")
	if err != nil {
		t.Fatalf("read the autoscaling example: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	start := 0
	for index, line := range lines {
		if strings.TrimSpace(line) == "query: >-" {
			start = index + 1
			break
		}
	}
	if start == 0 {
		t.Fatal("the autoscaling example has no query")
	}
	var parts []string
	for _, line := range lines[start:] {
		if !strings.HasPrefix(line, "          ") {
			break
		}
		parts = append(parts, strings.TrimSpace(line))
	}
	if len(parts) == 0 {
		t.Fatal("the autoscaling example's query is empty")
	}
	return strings.Join(parts, " ")
}

// Scale-down must not take a worker that running, admitted jobs occupy. Three
// busy workers with no unmet demand ask for at least three replicas; with their
// jobs gone the same workers go back to the two warm replicas.
func TestTheScalingQueryKeepsBusyWorkers(t *testing.T) {
	pool, err := dbtest.OpenDSN(context.Background(), ownDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	workersWanted := func() int {
		t.Helper()
		var got float64
		if err := pool.QueryRow(ctx, scaleQuery(t)).Scan(&got); err != nil {
			t.Fatalf("the autoscaling query: %v", err)
		}
		return int(got)
	}

	exec(`TRUNCATE transcode_jobs, transcode_nodes, playbacks, transcode_viewers, spec_generations, playback_failures`)
	exec(`INSERT INTO transcode_nodes (id, cores) VALUES ('a', 4), ('b', 4), ('c', 4)`)
	exec(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
		VALUES ('a', '{}', 'a', 0, 0, 'running', 'a', now() + interval '1 hour', 3),
		       ('b', '{}', 'b', 0, 0, 'running', 'b', now() + interval '1 hour', 3),
		       ('c', '{}', 'c', 0, 0, 'running', 'c', now() + interval '1 hour', 2)`)
	if got := workersWanted(); got < 3 {
		t.Errorf("three workers with running jobs costing 3, 3 and 2 cores want %d replicas, want at least 3", got)
	}
	exec(`DELETE FROM transcode_jobs`)
	if got := workersWanted(); got != 2 {
		t.Errorf("the same workers with no running jobs want %d replicas, want 2", got)
	}
}

// KEDA logs in as jellyscale_scaler, never as the database owner. With only the
// grants of scaler-grants.sql, on a database whose PUBLIC may neither connect nor
// use the schema (CloudNativePG revokes CONNECT on the databases it makes), the
// role runs the query and gets the warm floor; every column it holds is one the
// query needs; and it can write nothing and read nothing else.
func TestTheScalerRoleReadsOnlyWhatTheQueryNeeds(t *testing.T) {
	ctx := context.Background()
	shared := testenv.DatabaseURL(t)
	// Roles belong to the server, so this one is made before the test's database
	// and dropped after the database's cleanup has removed its grants.
	// The role the component's DatabaseRole makes; scaler-grants.sql names it too.
	role := pgx.Identifier{scalerRole(t)}.Sanitize()
	superuser(t, shared, "CREATE ROLE "+role+" LOGIN PASSWORD 'scaler'")
	t.Cleanup(func() { superuser(t, shared, "DROP ROLE "+role) })
	own := ownDatabase(t)

	owner, err := pgx.Connect(ctx, own)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(ctx) })
	exec := func(sql string) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("DO $$ BEGIN EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM PUBLIC', current_database()); END $$")
	exec("REVOKE USAGE ON SCHEMA public FROM PUBLIC")
	grants, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaler-grants.sql")
	if err != nil {
		t.Fatalf("read the scaler's grants: %v", err)
	}
	exec(string(grants))
	exec(string(grants)) // The operator runs it again after upgrades.

	config, err := pgx.ParseConfig(own)
	if err != nil {
		t.Fatal(err)
	}
	// The user the trigger logs in as, which the manifest test ties to the role.
	config.User, config.Password = scalerRole(t), "scaler"
	scaler, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("the scaler role cannot connect: %v", err)
	}
	t.Cleanup(func() { scaler.Close(ctx) })
	query := scaleQuery(t)
	var wanted float64
	if err := scaler.QueryRow(ctx, query).Scan(&wanted); err != nil {
		t.Fatalf("the scaler role cannot run the scaling query: %v", err)
	}
	if wanted != 2 {
		t.Errorf("an idle install wants %v workers as the scaler role, want the warm 2", wanted)
	}

	denied := func(what string, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s as the scaler role: got %v, want permission denied", what, err)
		}
	}
	for _, write := range []string{
		`INSERT INTO transcode_nodes (id, cores) VALUES ('scaler', 4)`,
		`UPDATE playbacks SET ended_at = now()`,
		`DELETE FROM playback_failures`,
		`TRUNCATE transcode_jobs`,
		`CREATE TABLE scaler_owned (id int)`,
	} {
		_, err := scaler.Exec(ctx, write)
		denied(write, err)
	}
	for _, read := range []string{`SELECT * FROM transcode_jobs`, `SELECT count(*) FROM profiles`} {
		_, err := scaler.Exec(ctx, read)
		denied(read, err)
	}

	// Nothing beyond column SELECTs: no table-wide right and no membership.
	var extra int
	if err := owner.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM information_schema.table_privileges WHERE grantee = 'jellyscale_scaler')
		+ (SELECT count(*) FROM information_schema.column_privileges WHERE grantee = 'jellyscale_scaler' AND privilege_type <> 'SELECT')
		+ (SELECT count(*) FROM pg_auth_members WHERE member = 'jellyscale_scaler'::regrole)`).Scan(&extra); err != nil {
		t.Fatal(err)
	}
	if extra != 0 {
		t.Errorf("the scaler role holds %d rights beyond column SELECTs", extra)
	}
	// Each column it may read is one the query needs: without it the query fails.
	rows, err := owner.Query(ctx, `SELECT table_name, column_name FROM information_schema.column_privileges
		WHERE grantee = 'jellyscale_scaler' ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([2]string, error) {
		var column [2]string
		return column, row.Scan(&column[0], &column[1])
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(columns) == 0 {
		t.Fatal("the scaler role holds no column")
	}
	for _, column := range columns {
		on := fmt.Sprintf("(%s) ON %s", pgx.Identifier{column[1]}.Sanitize(), pgx.Identifier{column[0]}.Sanitize())
		exec("REVOKE SELECT " + on + " FROM jellyscale_scaler")
		_, err := scaler.Exec(ctx, query)
		denied("the query without "+column[0]+"."+column[1], err)
		exec("GRANT SELECT " + on + " TO jellyscale_scaler")
	}
}
