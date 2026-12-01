//go:build integration

package collection

// What a claim costs Postgres, counted as Postgres counts it, when a large
// backlog is due: never time. A claim walks the queue in the order it claims by
// and stops at the first it can take, so its work must not grow with the
// backlog. Every claim a reader sends counts, those that find nothing too.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

const (
	smallBacklog = 5_000
	largeBacklog = 20_000
	// A claim may read this many more buffers for 15,000 more copies due.
	buffersPerBacklog = 50
	// The most rows one plan node of a claim may handle.
	rowsPerNode = 100
)

// claimPlan is the part of Postgres's explanation the bounds are counted from.
type claimPlan struct {
	NodeType            string      `json:"Node Type"`
	Relation            string      `json:"Relation Name"`
	ActualRows          float64     `json:"Actual Rows"`
	ActualLoops         float64     `json:"Actual Loops"`
	RemovedByFilter     float64     `json:"Rows Removed by Filter"`
	RemovedByRecheck    float64     `json:"Rows Removed by Index Recheck"`
	RemovedByJoinFilter float64     `json:"Rows Removed by Join Filter"`
	SharedHit           float64     `json:"Shared Hit Blocks"`
	SharedRead          float64     `json:"Shared Read Blocks"`
	Plans               []claimPlan `json:"Plans"`
}

// handled is the rows the node looked at in all its loops, those it passed on
// and those it threw away.
func (plan claimPlan) handled() float64 {
	return (plan.ActualRows + plan.RemovedByFilter + plan.RemovedByRecheck + plan.RemovedByJoinFilter) * plan.ActualLoops
}

// busiest is the node that handled the most rows.
func (plan claimPlan) busiest() claimPlan {
	found := plan
	for _, child := range plan.Plans {
		if inner := child.busiest(); inner.handled() > found.handled() {
			found = inner
		}
	}
	return found
}

// claimCost is what one claim costs.
type claimCost struct {
	sql     string
	buffers float64
	busiest claimPlan
}

// isClaim says a statement takes work from the queue: it skips what another
// reader holds, and takes one.
func isClaim(each statement) bool {
	return strings.Contains(each.sql, "SKIP LOCKED") && strings.Contains(each.sql, "LIMIT")
}

// explainedClaims explains each claim among the statements sent, in a
// transaction that is rolled back, by what it sent and with.
func explainedClaims(t *testing.T, pool *pgxpool.Pool, sent []statement) map[string]claimCost {
	t.Helper()
	ctx := context.Background()
	costs := map[string]claimCost{}
	for _, each := range sent {
		if !isClaim(each) {
			continue
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var explained []byte
		err = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+each.sql, each.args...).Scan(&explained)
		if rollback := tx.Rollback(ctx); err != nil || rollback != nil {
			t.Fatalf("explaining %s: %v, %v", each.sql, err, rollback)
		}
		var plans []struct{ Plan claimPlan }
		if err := json.Unmarshal(explained, &plans); err != nil {
			t.Fatal(err)
		}
		plan := plans[0].Plan
		costs[each.sql+fmt.Sprint(each.args)] = claimCost{sql: each.sql, buffers: plan.SharedHit + plan.SharedRead, busiest: plan.busiest()}
	}
	return costs
}

// backlog is a library in which one kind of work is all due.
type backlog struct {
	name  string
	build func(t *testing.T, pool *pgxpool.Pool, copies int)
	// taken are what says, once every claim has been tried, that the work was
	// taken: a claim that found it ignored is not a cheap one.
	taken []string
}

const (
	generated = " FROM generate_series(1, $1::int) n"
	newItems  = "INSERT INTO items (id, kind) SELECT md5('i' || n)::uuid, 'film'" + generated
)

// withCopies adds a film and a copy of it, n of them, the oldest added last.
// columns and values add to what a copy is made with.
func withCopies(t *testing.T, pool *pgxpool.Pool, copies int, columns, values string) {
	t.Helper()
	run(t, pool, newItems, copies)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity,
			read_key, state, added_at`+columns+`)
		SELECT md5('m' || n)::uuid, md5('i' || n)::uuid, 'films', 'film ' || n, 't', 't', 1, 'identity ' || n, '', 'present',
			now() - make_interval(secs => n)`+values+generated, copies)
}

// aReadingOfEachCopy adds a reading of each copy's content, in the state given,
// that its copy is read by.
func aReadingOfEachCopy(t *testing.T, pool *pgxpool.Pool, copies int, state string) {
	t.Helper()
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, state, reader, claimed_reader)
		SELECT md5('r' || n)::uuid, 'video', 'identity ' || n, 'f', $2, CASE WHEN $2 = 'read' THEN 1 ELSE 0 END,
			CASE WHEN $2 = 'read' THEN 1 ELSE 0 END`+generated, copies, state)
}

// checkedCopies are copies that are checked, each by the reading of its content.
func checkedCopies(t *testing.T, pool *pgxpool.Pool, copies int) {
	t.Helper()
	withCopies(t, pool, copies, ", checked_token, reading_id", ", 't', md5('r' || n)::uuid")
}

var backlogs = []backlog{
	{
		name: "every copy unchecked, its content never seen",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			withCopies(t, pool, copies, "", "")
		},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name: "every copy unchecked, its content seen",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			withCopies(t, pool, copies, "", "")
			aReadingOfEachCopy(t, pool, copies, "read")
		},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name: "every film waiting to be read",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			aReadingOfEachCopy(t, pool, copies, "waiting")
			checkedCopies(t, pool, copies)
		},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name: "every file beside a film unchecked",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			aReadingOfEachCopy(t, pool, copies, "read")
			checkedCopies(t, pool, copies)
			run(t, pool, `INSERT INTO side_files (media_source_id, key, seen_token)
				SELECT md5('m' || n)::uuid, 'beside ' || n, 't'`+generated, copies)
		},
		taken: []string{"EXISTS (SELECT 1 FROM side_files WHERE attempts > 0)"},
	},
	{
		name: "every reading of a file beside a film waiting",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			aReadingOfEachCopy(t, pool, copies, "read")
			checkedCopies(t, pool, copies)
			run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state, reader)
				SELECT md5('s' || n)::uuid, 'subtitle', md5('m' || n)::uuid, 't', 'waiting', 0`+generated, copies)
			run(t, pool, `INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token)
				SELECT md5('m' || n)::uuid, 'beside ' || n, md5('s' || n)::uuid, 't', 't'`+generated, copies)
		},
		taken: []string{"EXISTS (SELECT 1 FROM side_files WHERE attempts > 0)"},
	},
	{
		name: "many backed-off rows of every kind, and one new item of each due",
		build: func(t *testing.T, pool *pgxpool.Pool, copies int) {
			const backedOff = "attempts = 3, claimed_reader = 1, retry_at = now() + interval '1 day'"
			// Copies to check, with one new one.
			withCopies(t, pool, copies, "", "")
			run(t, pool, "UPDATE media_sources SET "+backedOff+" WHERE id <> md5('m1')::uuid")
			// Films waiting, with one new one: their copies are checked and read
			// by readings of their own.
			run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, state, reader, claimed_reader, attempts, retry_at)
				SELECT md5('w' || n)::uuid, 'video', 'waiting ' || n, 'f', 'waiting', 0, 1, CASE WHEN n = 1 THEN 0 ELSE 3 END,
					CASE WHEN n = 1 THEN NULL ELSE now() + interval '1 day' END`+generated, copies)
			run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity,
					read_key, state, added_at, checked_token, reading_id)
				SELECT md5('w' || n)::uuid, md5('i' || n)::uuid, 'films', 'waiting film ' || n, 't', 't', 1, 'waiting ' || n, '',
					'present', now() - make_interval(secs => n), 't', md5('w' || n)::uuid`+generated, copies)
			// Files beside films to check, with one new one, on copies that are read.
			run(t, pool, `INSERT INTO side_files (media_source_id, key, seen_token, attempts, retry_at)
				SELECT md5('w' || n)::uuid, 'beside ' || n, 't', CASE WHEN n = 1 THEN 0 ELSE 3 END,
					CASE WHEN n = 1 THEN NULL ELSE now() + interval '1 day' END`+generated, copies)
		},
		taken: []string{
			"(SELECT attempts > 0 FROM media_sources WHERE id = md5('m1')::uuid)",
			"(SELECT attempts > 0 FROM media_sources WHERE id = md5('w1')::uuid)",
			"(SELECT attempts > 0 FROM side_files WHERE key = 'beside 1')",
		},
	},
}

// A claim of the readers' that finds work must not read more of the library
// for a larger backlog, whatever kind of work is all due.
func TestAClaimDoesNotReadMoreOfTheLibraryForALargerBacklog(t *testing.T) {
	record := &sentStatements{}
	pool := tracedPool(t, record)
	for _, each := range backlogs {
		t.Run(each.name, func(t *testing.T) {
			costs := map[int]map[string]claimCost{}
			for _, copies := range []int{smallBacklog, largeBacklog} {
				run(t, pool, "TRUNCATE side_files, media_sources, readings, items CASCADE")
				each.build(t, pool, copies)
				run(t, pool, "VACUUM ANALYZE")
				costs[copies] = claimsOf(t, pool, record, each.taken)
				for _, cost := range costs[copies] {
					if rows := cost.busiest.handled(); rows > rowsPerNode {
						t.Errorf("with %d copies a claim's %s%s handled %d rows, over %d:\n%s",
							copies, cost.busiest.NodeType, onRelation(cost.busiest), int(rows), rowsPerNode, cost.sql)
					}
				}
			}
			for key, small := range costs[smallBacklog] {
				large, found := costs[largeBacklog][key]
				if found && large.buffers > small.buffers+buffersPerBacklog {
					t.Errorf("a claim read %d buffers with %d copies and %d with %d, over %d more:\n%s",
						int(small.buffers), smallBacklog, int(large.buffers), largeBacklog, buffersPerBacklog, small.sql)
				}
			}
		})
	}
}

func onRelation(plan claimPlan) string {
	if plan.Relation == "" {
		return ""
	}
	return " of " + plan.Relation
}

// claimsOf has a reader try every kind of claim once, one after another, and
// returns what each cost. taken must hold afterwards.
func claimsOf(t *testing.T, pool *pgxpool.Pool, record *sentStatements, taken []string) map[string]claimCost {
	t.Helper()
	// No file is in this location, so a check finds its film gone and a read is
	// told it changed: each claim is then followed by little work.
	reader := costReader(pool, store.NewPosix(t.TempDir()))
	general, _ := reader.takes()
	sent := record.during(func() {
		for _, take := range general {
			if _, err := reader.next(context.Background(), []takeWork{take}); err != nil {
				t.Fatal(err)
			}
		}
	})
	for _, check := range taken {
		if !holds(t, pool, check) {
			t.Errorf("the work was not taken: %s", check)
		}
	}
	return explainedClaims(t, pool, sent)
}
