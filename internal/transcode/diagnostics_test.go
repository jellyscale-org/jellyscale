package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// sqlError formats err with every Postgres detail field when err carries a
// PgError, so a failing test never hides DETAIL, HINT, WHERE or constraints.
func sqlError(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err.Error()
	}
	var extra []string
	if pgErr.Detail != "" {
		extra = append(extra, "detail="+pgErr.Detail)
	}
	if pgErr.Hint != "" {
		extra = append(extra, "hint="+pgErr.Hint)
	}
	if pgErr.Where != "" {
		extra = append(extra, "where="+pgErr.Where)
	}
	if pgErr.TableName != "" {
		extra = append(extra, "table="+pgErr.TableName)
	}
	if pgErr.ConstraintName != "" {
		extra = append(extra, "constraint="+pgErr.ConstraintName)
	}
	if len(extra) == 0 {
		return err.Error()
	}
	return err.Error() + " [" + strings.Join(extra, "; ") + "]"
}

func compactSQL(sql string) string {
	one := strings.Join(strings.Fields(sql), " ")
	if len(one) > 240 {
		return one[:240] + "..."
	}
	return one
}

// teeHandler forwards every log record to two slog handlers, so a test that
// reads a worker's own log still sends those lines to the rig's failure dump.
type teeHandler struct {
	first, second slog.Handler
}

func (h teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.first.Enabled(ctx, level) || h.second.Enabled(ctx, level)
}

func (h teeHandler) Handle(ctx context.Context, record slog.Record) error {
	var firstErr, secondErr error
	if h.first.Enabled(ctx, record.Level) {
		firstErr = h.first.Handle(ctx, record.Clone())
	}
	if h.second.Enabled(ctx, record.Level) {
		secondErr = h.second.Handle(ctx, record.Clone())
	}
	return errors.Join(firstErr, secondErr)
}

func (h teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return teeHandler{first: h.first.WithAttrs(attrs), second: h.second.WithAttrs(attrs)}
}

func (h teeHandler) WithGroup(name string) slog.Handler {
	return teeHandler{first: h.first.WithGroup(name), second: h.second.WithGroup(name)}
}

var dumpedTests sync.Map

// dumpEngineStateOnce logs the database state at most once per failing test,
// even when a test creates several rigs on the same *testing.T.
func dumpEngineStateOnce(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if _, already := dumpedTests.LoadOrStore(t, struct{}{}); already {
		return
	}
	t.Cleanup(func() { dumpedTests.Delete(t) })
	dumpEngineState(t, pool)
}

// dumpEngineState logs the job, node, viewer, sweep, reaper and lock rows held
// in Postgres when a test fails, before workers are torn down.
func dumpEngineState(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	if pool == nil {
		return
	}
	var out strings.Builder
	writeSection := func(name, query string, format func(pgx.Rows) (string, error)) {
		// A bound for each section: a table the test left locked must not hide the sections after it.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fmt.Fprintf(&out, "=== %s ===\n", name)
		rows, err := pool.Query(ctx, query)
		if err != nil {
			fmt.Fprintf(&out, "  query error: %s\n", sqlError(err))
			return
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			line, err := format(rows)
			if err != nil {
				fmt.Fprintf(&out, "  scan error: %s\n", sqlError(err))
				return
			}
			out.WriteString("  ")
			out.WriteString(line)
			out.WriteByte('\n')
			count++
		}
		if err := rows.Err(); err != nil {
			fmt.Fprintf(&out, "  rows error: %s\n", sqlError(err))
		}
		if count == 0 {
			out.WriteString("  (none)\n")
		}
	}

	writeSection("transcode_jobs", `
		SELECT id, spec_hash, owner, start_segment, next_segment, state,
			COALESCE(worker, ''), helper,
			COALESCE(round(extract(epoch FROM lease_expires_at - now())::numeric, 3)::text || 's', 'null'),
			COALESCE(error, ''),
			round(extract(epoch FROM now() - created_at)::numeric, 3)::text || 's',
			COALESCE(round(extract(epoch FROM now() - ended_at)::numeric, 3)::text || 's', 'null')
		FROM transcode_jobs ORDER BY id`,
		func(rows pgx.Rows) (string, error) {
			var id int64
			var hash, owner, state, worker, leaseIn, errText, age, endedAgo string
			var start, next int
			var helper bool
			if err := rows.Scan(&id, &hash, &owner, &start, &next, &state, &worker, &helper, &leaseIn, &errText, &age, &endedAgo); err != nil {
				return "", err
			}
			return fmt.Sprintf("id=%d spec=%s owner=%s seg=%d..%d state=%s worker=%q helper=%v lease_in=%s age=%s ended_ago=%s err=%q",
				id, hash, owner, start, next, state, worker, helper, leaseIn, age, endedAgo, errText), nil
		})

	writeSection("subtitle_jobs", `
		SELECT key, kind, state, COALESCE(worker, ''), attempts,
			COALESCE(round(extract(epoch FROM lease_expires_at - now())::numeric, 3)::text || 's', 'null'),
			permanent, COALESCE(error, '')
		FROM subtitle_jobs ORDER BY created_at`,
		func(rows pgx.Rows) (string, error) {
			var key, kind, state, worker, leaseIn, errText string
			var attempts int
			var permanent bool
			if err := rows.Scan(&key, &kind, &state, &worker, &attempts, &leaseIn, &permanent, &errText); err != nil {
				return "", err
			}
			return fmt.Sprintf("key=%s kind=%s state=%s worker=%q attempts=%d lease_in=%s permanent=%v err=%q",
				key, kind, state, worker, attempts, leaseIn, permanent, errText), nil
		})

	writeSection("transcode_nodes", `
		SELECT id, roles, store, slots, cores::float8, locked, session,
			round(extract(epoch FROM now() - seen_at)::numeric, 3)::text || 's'
		FROM transcode_nodes ORDER BY id`,
		func(rows pgx.Rows) (string, error) {
			var id, roles, storeURI, session, seenAgo string
			var slots int
			var cores float64
			var locked bool
			if err := rows.Scan(&id, &roles, &storeURI, &slots, &cores, &locked, &session, &seenAgo); err != nil {
				return "", err
			}
			return fmt.Sprintf("id=%s roles=%q store=%q slots=%d cores=%.2f locked=%v session=%s seen_ago=%s",
				id, roles, storeURI, slots, cores, locked, session, seenAgo), nil
		})

	writeSection("transcode_viewers", `
		SELECT play_session_id, spec_hash, device_id, job_id, segment, stopped,
			round(extract(epoch FROM now() - last_seen_at)::numeric, 3)::text || 's'
		FROM transcode_viewers ORDER BY spec_hash, play_session_id`,
		func(rows pgx.Rows) (string, error) {
			var psid, hash, device, seenAgo string
			var jobID int64
			var segment int
			var stopped bool
			if err := rows.Scan(&psid, &hash, &device, &jobID, &segment, &stopped, &seenAgo); err != nil {
				return "", err
			}
			return fmt.Sprintf("psid=%s spec=%s device=%s job=%d seg=%d stopped=%v seen_ago=%s",
				psid, hash, device, jobID, segment, stopped, seenAgo), nil
		})

	writeSection("transcode_reaper / sweeps / sweep_evictions", `
		SELECT 'reaper holder=' || holder || ' until_in=' || round(extract(epoch FROM until - now())::numeric, 3)::text || 's' FROM transcode_reaper
		UNION ALL
		SELECT 'sweep name=' || name || ' age=' || round(extract(epoch FROM now() - at)::numeric, 3)::text || 's store_bytes=' || COALESCE(store_bytes::text, 'null') FROM sweeps
		UNION ALL
		SELECT 'eviction spec=' || spec_hash FROM sweep_evictions`,
		func(rows pgx.Rows) (string, error) {
			var line string
			return line, rows.Scan(&line)
		})

	writeSection("pg_locks and active sessions", `
		SELECT a.pid, COALESCE(a.application_name, ''), COALESCE(a.state, ''),
			COALESCE(a.wait_event_type, ''), COALESCE(a.wait_event, ''),
			l.locktype, COALESCE(l.relation::regclass::text, ''),
			COALESCE(l.classid::text, ''), COALESCE(l.objid::text, ''), COALESCE(l.objsubid::text, ''),
			l.mode, l.granted, pg_blocking_pids(a.pid), left(COALESCE(a.query, ''), 180)
		FROM pg_locks l
		JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.pid <> pg_backend_pid()
			AND (l.locktype = 'advisory' OR NOT l.granted
				OR a.state IN ('active', 'idle in transaction', 'idle in transaction (aborted)'))
		ORDER BY l.granted, a.pid, l.locktype`,
		func(rows pgx.Rows) (string, error) {
			var pid int32
			var app, state, waitType, waitEvent, lockType, rel, classID, objID, subID, mode, query string
			var granted bool
			var blockers []int32
			if err := rows.Scan(&pid, &app, &state, &waitType, &waitEvent, &lockType, &rel, &classID, &objID, &subID, &mode, &granted, &blockers, &query); err != nil {
				return "", err
			}
			return fmt.Sprintf("pid=%d app=%q state=%q wait=%s/%s lock=%s rel=%s key=%s/%s/%s mode=%s granted=%v blockers=%v query=%q",
				pid, app, state, waitType, waitEvent, lockType, rel, classID, objID, subID, mode, granted, blockers, compactSQL(query)), nil
		})

	t.Logf("engine state at failure:\n%s", out.String())
}
