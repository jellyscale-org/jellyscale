//go:build integration

package transcode

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
)

// scaleQuery reads the single-line query from the optional KEDA component.
// Reading the manifest keeps one definition of what KEDA executes.
func scaleQuery(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaledobject.yaml")
	if err != nil {
		t.Fatalf("read the autoscaling example: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "query:"); ok {
			query := strings.Trim(strings.TrimSpace(value), `"`)
			if query == "" || query == ">-" || query == "|" {
				t.Fatalf("the autoscaling example's query must be a non-empty inline string, got %q", value)
			}
			return query
		}
	}
	t.Fatal("the autoscaling example has no query")
	return ""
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

// Each demand term in worker_scale_demand contributes as documented, and terms
// outside their decay windows or caused by the store add nothing.
func TestWorkerScaleDemandSignals(t *testing.T) {
	pool, err := dbtest.OpenDSN(context.Background(), ownDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	query := scaleQuery(t)

	cases := []struct {
		name  string
		setup string
		want  int
	}{
		{
			name: "idle with no live workers uses fallback cores",
			want: 2,
		},
		{
			name: "queued non-prepare job within window adds demand",
			setup: `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, cost, created_at)
				VALUES ('q', '{}', 'a', 0, 0, 'queued', 2, now() - interval '2 seconds')`,
			want: 3,
		},
		{
			name: "queued job outside 6s window adds nothing",
			setup: `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, cost, created_at)
				VALUES ('q', '{}', 'a', 0, 0, 'queued', 2, now() - interval '10 seconds')`,
			want: 2,
		},
		{
			name: "prepare job adds nothing",
			setup: `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, cost, prepare, helper, created_at)
				VALUES ('p', '{}', 'a', 0, 0, 'queued', 4, true, true, now())`,
			want: 2,
		},
		{
			name: "legacy running job with null cost falls back to 4.8 cores over 4-core default",
			setup: `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
				VALUES ('r', '{}', 'a', 0, 0, 'running', 'a', now() + interval '1 hour', NULL)`,
			want: 4, // 2 + ceil(4.8 / 4)
		},
		{
			name: "running job with expired lease adds nothing",
			setup: `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
				VALUES ('r', '{}', 'a', 0, 0, 'running', 'a', now() - interval '1 second', 4)`,
			want: 2,
		},
		{
			name: "waiting playback adds one worker",
			setup: `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, spent_at, held_at)
				VALUES ('00000000-0000-0000-0000-000000000001', '\x01', '00000000-0000-0000-0000-000000000010',
				        '00000000-0000-0000-0000-000000000020', '00000000-0000-0000-0000-000000000030',
				        '00000000-0000-0000-0000-000000000040', '{}', 0,
				        now() - interval '5 seconds', now() - interval '2 seconds', now() - interval '2 seconds')`,
			want: 3,
		},
		{
			name: "held ask without spent film adds nothing",
			setup: `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, spent_at, held_at)
				VALUES ('00000000-0000-0000-0000-000000000001', '\x01', '00000000-0000-0000-0000-000000000010',
				        '00000000-0000-0000-0000-000000000020', '00000000-0000-0000-0000-000000000030',
				        '00000000-0000-0000-0000-000000000040', '{}', 0,
				        now() - interval '2 seconds', now() - interval '5 seconds', now() - interval '2 seconds')`,
			want: 2,
		},
		{
			name: "waiting playback with failing store adds nothing",
			setup: `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, spent_at, held_at, store_failing_since)
				VALUES ('00000000-0000-0000-0000-000000000001', '\x01', '00000000-0000-0000-0000-000000000010',
				        '00000000-0000-0000-0000-000000000020', '00000000-0000-0000-0000-000000000030',
				        '00000000-0000-0000-0000-000000000040', '{}', 0,
				        now() - interval '5 seconds', now() - interval '2 seconds', now() - interval '2 seconds', now() - interval '10 seconds')`,
			want: 2,
		},
		{
			name: "waiting playback with recently ended store-slow job adds nothing",
			setup: `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, spent_at, held_at)
				VALUES ('00000000-0000-0000-0000-000000000001', '\x01', '00000000-0000-0000-0000-000000000010',
				        '00000000-0000-0000-0000-000000000020', '00000000-0000-0000-0000-000000000030',
				        '00000000-0000-0000-0000-000000000040', '{}', 0,
				        now() - interval '5 seconds', now() - interval '2 seconds', now() - interval '2 seconds');
				INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id)
				VALUES ('00000000-0000-0000-0000-000000000001', 's1', '00000000-0000-0000-0000-000000000020', 'dev');
				INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, slow_cause, ended_at)
				VALUES ('s1', '{}', 'a', 0, 0, 'failed', 'store', now() - interval '10 seconds')`,
			want: 2,
		},
		{
			name: "waiting playback after store-slow job ended over 20s ago adds one worker",
			setup: `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, spent_at, held_at)
				VALUES ('00000000-0000-0000-0000-000000000001', '\x01', '00000000-0000-0000-0000-000000000010',
				        '00000000-0000-0000-0000-000000000020', '00000000-0000-0000-0000-000000000030',
				        '00000000-0000-0000-0000-000000000040', '{}', 0,
				        now() - interval '5 seconds', now() - interval '2 seconds', now() - interval '2 seconds');
				INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id)
				VALUES ('00000000-0000-0000-0000-000000000001', 's1', '00000000-0000-0000-0000-000000000020', 'dev');
				INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, slow_cause, ended_at)
				VALUES ('s1', '{}', 'a', 0, 0, 'failed', 'store', now() - interval '25 seconds')`,
			want: 3,
		},
		{
			name: "machine-caused fall-behind record adds one worker",
			setup: `INSERT INTO spec_generations (spec_hash, generation, slow_cause, slow_at)
				VALUES ('m', 1, 'machine', now() - interval '10 seconds')`,
			want: 3,
		},
		{
			name: "store-caused fall-behind record adds nothing",
			setup: `INSERT INTO spec_generations (spec_hash, generation, slow_cause, slow_at)
				VALUES ('s', 1, 'store', now() - interval '10 seconds')`,
			want: 2,
		},
		{
			name: "refused capacity playback failures add one worker each",
			setup: `INSERT INTO playback_failures (kind, title_id, reason, cause, at) VALUES
				('refused', '00000000-0000-0000-0000-000000000030', 'machines-busy', 'capacity', now() - interval '10 seconds'),
				('refused', '00000000-0000-0000-0000-000000000030', 'machines-too-slow', 'machine', now() - interval '10 seconds'),
				('refused', '00000000-0000-0000-0000-000000000030', 'cannot-convert-now', 'store', now() - interval '10 seconds'),
				('ended', '00000000-0000-0000-0000-000000000030', 'machines-busy', 'capacity', now() - interval '10 seconds'),
				('refused', '00000000-0000-0000-0000-000000000030', 'machines-busy', 'capacity', now() - interval '90 seconds')`,
			want: 4,
		},
		{
			name: "live worker cores scale job demand",
			setup: `INSERT INTO transcode_nodes (id, cores, seen_at) VALUES ('a', 8, now());
				INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
				VALUES ('j1', '{}', 'a', 0, 0, 'running', 'a', now() + interval '1 hour', 4.8)`,
			want: 3, // 2 + ceil(4.8 / 8)
		},
	}

	if _, err := pool.Exec(ctx, `TRUNCATE transcode_jobs, transcode_nodes, playbacks, transcode_viewers, spec_generations, playback_failures`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if tc.setup != "" {
				if _, err := tx.Exec(ctx, tc.setup); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			var got float64
			if err := tx.QueryRow(ctx, query).Scan(&got); err != nil {
				t.Fatalf("query: %v", err)
			}
			if int(got) != tc.want {
				t.Errorf("desired_workers = %v, want %d", got, tc.want)
			}
		})
	}
}

// KEDA logs in as jellyscale_scaler, never as the database owner. With only the
// grants of scaler-grants.sql, on a database whose PUBLIC may neither connect nor
// use the schema (CloudNativePG revokes CONNECT on the databases it makes), the
// role reads only worker_scale_demand, previous direct table/column grants are
// revoked on upgrade, and it can write nothing and read no underlying table.
func TestTheScalerRoleReadsOnlyWhatTheQueryNeeds(t *testing.T) {
	ctx := context.Background()
	shared := testenv.DatabaseURL(t)
	// Register role cleanup before ownDatabase (LIFO) so the cloned database and
	// its grants are dropped before the role, and create the role after
	// ownDatabase so migration 0057 does not grant on the shared template DB.
	role := pgx.Identifier{scalerRole(t)}.Sanitize()
	t.Cleanup(func() { superuser(t, shared, "DROP ROLE IF EXISTS "+role) })
	own := ownDatabase(t)
	superuser(t, shared, "CREATE ROLE "+role+" LOGIN PASSWORD 'scaler'")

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

	// Simulate an upgraded database that still holds the old column-level grants.
	exec(`GRANT SELECT (cores, slots, seen_at) ON transcode_nodes TO jellyscale_scaler`)
	exec(`GRANT SELECT (cost, state, created_at, lease_expires_at, ended_at, prepare, spec_hash, slow_cause) ON transcode_jobs TO jellyscale_scaler`)
	exec(`GRANT SELECT (id, ended_at, made_at, held_at, spent_at, store_failing_since, behind_warned_at) ON playbacks TO jellyscale_scaler`)
	exec(`GRANT SELECT (spec_hash, play_session_id) ON transcode_viewers TO jellyscale_scaler`)
	exec(`GRANT SELECT (slow_cause, slow_at) ON spec_generations TO jellyscale_scaler`)
	exec(`GRANT SELECT (kind, reason, at) ON playback_failures TO jellyscale_scaler`)

	grants, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaler-grants.sql")
	if err != nil {
		t.Fatalf("read the scaler's grants: %v", err)
	}
	exec(string(grants))
	exec(string(grants)) // Idempotent when re-run after upgrades.

	config, err := pgx.ParseConfig(own)
	if err != nil {
		t.Fatal(err)
	}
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
	for _, read := range []string{
		`SELECT * FROM transcode_nodes`,
		`SELECT * FROM transcode_jobs`,
		`SELECT * FROM playbacks`,
		`SELECT * FROM transcode_viewers`,
		`SELECT * FROM spec_generations`,
		`SELECT * FROM playback_failures`,
		`SELECT count(*) FROM profiles`,
	} {
		_, err := scaler.Exec(ctx, read)
		denied(read, err)
	}

	// Exactly one table-level SELECT grant (on worker_scale_demand), no column
	// grants on any other relation, no non-SELECT grants, and no memberships.
	var viewSelects, extraTable, extraColumn, memberships int
	if err := owner.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM information_schema.table_privileges
			WHERE grantee = 'jellyscale_scaler' AND table_name = 'worker_scale_demand' AND privilege_type = 'SELECT'),
		(SELECT count(*) FROM information_schema.table_privileges
			WHERE grantee = 'jellyscale_scaler' AND NOT (table_name = 'worker_scale_demand' AND privilege_type = 'SELECT')),
		(SELECT count(*) FROM information_schema.column_privileges
			WHERE grantee = 'jellyscale_scaler' AND NOT (table_name = 'worker_scale_demand' AND privilege_type = 'SELECT')),
		(SELECT count(*) FROM pg_auth_members WHERE member = 'jellyscale_scaler'::regrole)`).Scan(&viewSelects, &extraTable, &extraColumn, &memberships); err != nil {
		t.Fatal(err)
	}
	if viewSelects != 1 || extraTable != 0 || extraColumn != 0 || memberships != 0 {
		t.Errorf("scaler grants: viewSelects=%d extraTable=%d extraColumn=%d memberships=%d, want 1, 0, 0, 0",
			viewSelects, extraTable, extraColumn, memberships)
	}

	// Without SELECT on the view itself, the query fails with permission denied.
	exec("REVOKE SELECT ON worker_scale_demand FROM jellyscale_scaler")
	_, err = scaler.Exec(ctx, query)
	denied("the query without SELECT on worker_scale_demand", err)
	exec("GRANT SELECT ON worker_scale_demand TO jellyscale_scaler")
}
