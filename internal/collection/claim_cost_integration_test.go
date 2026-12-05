//go:build integration

package collection

// What a claim costs Postgres, counted as Postgres counts it, when a large
// backlog is due: never time. A claim walks the queue in the order it claims by
// and stops at the first it can take, so its work must not grow with the
// backlog. Every claim a reader sends counts, those that find nothing too.
//
// The libraries are made by the application's own writers: a scan of real files
// writes the copies, the files beside them and their readings, and a check's
// writer the readings of films. Only what is due or not, and what was tried
// how often and when, is then set, through columns that are there to be set.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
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

const (
	// How many digits of a file's number its key holds, after "Film ".
	numberOf = "(substring(m.store_key from 6 for 5))::int"
	later    = "now() + interval '1 day'"
)

func filmKey(number int) string { return fmt.Sprintf("Film %05d (2001).mkv", number) }

// libraryOfFilms scans a folder of films, one file for each of copies, and one
// file beside each when beside says so, written by the scan as it writes any.
// It returns the database that holds what the scan wrote, to be cloned.
func libraryOfFilms(t *testing.T, copies int, beside bool) (database string, rig *orderRig) {
	t.Helper()
	rig = newOrderRig(t)
	for number := 1; number <= copies; number++ {
		rig.write(filmKey(number), orderBody(fmt.Sprint("film ", number)))
		if beside {
			rig.write(strings.TrimSuffix(filmKey(number), ".mkv")+".en.sup", orderBody(fmt.Sprint("sup ", number)))
		}
	}
	rig.scan()
	if listed := rig.number("SELECT count(*) FROM media_sources"); listed != copies {
		t.Fatalf("the scan wrote %d copies; want %d", listed, copies)
	}
	return rig.database(), rig
}

func (rig *orderRig) database() string {
	rig.t.Helper()
	var name string
	if err := rig.pool.QueryRow(context.Background(), "SELECT current_database()").Scan(&name); err != nil {
		rig.t.Fatal(err)
	}
	return name
}

// ownReadings has the writer of a check's end make each copy's reading of its
// own, waiting to be read, as it does for a film no tool can describe. With
// fingerprinted, each is of the copy's content, as one read by a tool is.
func (rig *orderRig) ownReadings(fingerprinted bool) {
	rig.t.Helper()
	ctx := context.Background()
	type held struct{ id, identity, etag string }
	rows, err := rig.pool.Query(ctx, "SELECT id::text, content_identity, object_etag FROM media_sources")
	if err != nil {
		rig.t.Fatal(err)
	}
	copies, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found held, err error) {
		err = row.Scan(&found.id, &found.identity, &found.etag)
		return found, err
	})
	if err != nil {
		rig.t.Fatal(err)
	}
	err = pgx.BeginFunc(ctx, rig.pool, func(tx pgx.Tx) error {
		for _, each := range copies {
			job := checkJob{copyJob: copyJob{sourceID: each.id, identity: each.identity, etag: each.etag}}
			found := examined{token: each.etag}
			if fingerprinted {
				found.fingerprint = "f"
			}
			if _, err := targetReading(ctx, tx, job, found); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		rig.t.Fatal(err)
	}
}

// cloned is a pool on a database of its own made from the one named, which no
// session is on.
func cloned(t *testing.T, source string, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	name := "jellyscale_test_" + servertest.RandomHex(t, 6)
	t.Cleanup(func() { servertest.DropDatabase(t, name) })
	servertest.RunSQL(t, "postgres", "CREATE DATABASE "+servertest.Quote(name)+" TEMPLATE "+servertest.Quote(source))
	address, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name
	migrated, err := dbtest.OpenDSN(context.Background(), address.String())
	if err != nil {
		t.Fatal(err)
	}
	migrated.Close()
	settings, err := pgxpool.ParseConfig(address.String())
	if err != nil {
		t.Fatal(err)
	}
	settings.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// libraries are the databases of one size of library: films with a file beside
// each and a reading of each of its own, and films whose content was read
// before.
type libraries struct{ films, known string }

func buildLibraries(t *testing.T, copies int) libraries {
	t.Helper()
	began := time.Now()
	films, rig := libraryOfFilms(t, copies, true)
	rig.ownReadings(false)
	rig.pool.Close()
	// A scan that finds the content already read writes its copies as copies of
	// content that was read before: the first one made the readings.
	known, again := libraryOfFilms(t, copies, false)
	again.ownReadings(true)
	run(t, again.pool, fmt.Sprintf("UPDATE readings SET state = 'read', reader = %d, claimed_reader = %d", readerVersion, readerVersion))
	run(t, again.pool, "DELETE FROM media_sources")
	again.scan()
	if listed := again.number("SELECT count(*) FROM media_sources WHERE unchecked"); listed != copies {
		t.Fatalf("the second scan wrote %d copies; want %d", listed, copies)
	}
	again.pool.Close()
	t.Logf("built the libraries of %d films in %s", copies, time.Since(began).Round(time.Second))
	return libraries{films: films, known: known}
}

const (
	readFilms = "UPDATE readings SET state = 'read', reader = %d, claimed_reader = %d WHERE %s"
	linkFilms = `UPDATE media_sources m SET reading_id = r.id, checked_token = m.object_etag
		FROM readings r WHERE r.kind = 'video' AND r.media_source_id = m.id`
)

// backlog is a library in which one kind of work is all due: what is made of
// the library of films, or of films read before, by these statements.
type backlog struct {
	name  string
	known bool
	make  []string
	// taken say, once every claim has been tried, that the work was taken: a
	// claim that found it ignored is not a cheap one.
	taken []string
}

func filmsRead(where string) string {
	return fmt.Sprintf(readFilms, readerVersion, readerVersion, where)
}

// olderRead is what the reader before this one read.
func olderRead(where string) string {
	return fmt.Sprintf(readFilms, readerVersion-1, readerVersion-1, where)
}

// A claim finds its due item among rows that are backed off for long. These
// are the groups of films of the last backlog, by the number of the film.
func group(number string) string { return numberOf + " % 3 = " + number }

func dueOf(kind string, numbers string) string {
	return fmt.Sprintf("EXISTS (SELECT 1 FROM %s WHERE %s)", kind, numbers)
}

var backlogs = []backlog{
	{
		name:  "every copy unchecked, its content never seen",
		make:  []string{"DELETE FROM side_files", "DELETE FROM readings"},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name:  "every copy unchecked, its content seen",
		known: true,
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name:  "every film waiting to be read",
		make:  []string{"DELETE FROM side_files", "DELETE FROM readings WHERE kind <> 'video'", linkFilms},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name:  "every file beside a film unchecked",
		make:  []string{filmsRead("true"), linkFilms, "UPDATE side_files SET checked_token = NULL"},
		taken: []string{"EXISTS (SELECT 1 FROM side_files WHERE attempts > 0)"},
	},
	{
		name:  "every reading of a file beside a film waiting",
		make:  []string{filmsRead("kind = 'video'"), linkFilms},
		taken: []string{"EXISTS (SELECT 1 FROM side_files WHERE attempts > 0)"},
	},
	{
		name:  "every film read by an older reader",
		make:  []string{olderRead("kind = 'video'"), filmsRead("kind <> 'video'"), linkFilms},
		taken: []string{"EXISTS (SELECT 1 FROM media_sources WHERE attempts > 0)"},
	},
	{
		name:  "every file beside a film read by an older reader",
		make:  []string{filmsRead("kind = 'video'"), olderRead("kind <> 'video'"), linkFilms},
		taken: []string{"EXISTS (SELECT 1 FROM side_files WHERE attempts > 0)"},
	},
	{
		// A third of the films each: those to check, with three new ones; those
		// waiting, with three new ones; and those with files beside them to check,
		// with three new ones. The rest of each is backed off for a day, tried three
		// times, and sorts after the new ones. Postgres explains the claims once
		// all have been tried, which takes at most two of the new ones of a kind,
		// so each claim still finds one. What a claim may walk is the rows that sort
		// before the first it can take: backed-off rows tried less than it (a
		// store that refuses many films for long makes a claim grow, a stated
		// limit) are none here. A claim that walks the backed-off rows to find the
		// new ones, or sorts them all, is the work this checks a claim doesn't do.
		name:  "many backed-off rows of every kind, and new ones due",
		known: false,
		make: []string{
			"DELETE FROM side_files s USING media_sources m WHERE s.media_source_id = m.id AND NOT (" + group("0") + ")",
			"DELETE FROM readings r USING media_sources m WHERE r.kind <> 'video' AND r.media_source_id = m.id AND NOT (" + group("0") + ")",
			"DELETE FROM readings r USING media_sources m WHERE r.media_source_id = m.id AND " + group("1"),
			linkFilms,
			fmt.Sprintf("UPDATE readings r SET state = 'read', reader = %d, claimed_reader = %d FROM media_sources m WHERE r.media_source_id = m.id AND ",
				readerVersion, readerVersion) + group("0"),
			fmt.Sprintf("UPDATE media_sources m SET attempts = 3, claimed_reader = %d, retry_at = ", readerVersion) + later + " WHERE " + group("1") +
				" AND " + numberOf + " NOT IN (1, 4, 7)",
			fmt.Sprintf("UPDATE readings r SET attempts = 3, claimed_reader = %d, retry_at = ", readerVersion) + later +
				" FROM media_sources m WHERE r.kind = 'video' AND r.media_source_id = m.id AND " +
				group("2") + " AND " + numberOf + " NOT IN (2, 5, 8)",
			"UPDATE side_files s SET checked_token = NULL, attempts = CASE WHEN " + numberOf + " IN (3, 6, 9) THEN 0 ELSE 3 END, retry_at = CASE WHEN " + numberOf +
				" IN (3, 6, 9) THEN NULL ELSE " + later + " END FROM media_sources m WHERE s.media_source_id = m.id",
		},
		taken: []string{
			dueOf("media_sources m", "attempts > 0 AND store_key IN ('"+filmKey(1)+"', '"+filmKey(4)+"', '"+filmKey(7)+"')"),
			dueOf("media_sources m", "attempts > 0 AND store_key IN ('"+filmKey(2)+"', '"+filmKey(5)+"', '"+filmKey(8)+"')"),
			dueOf("side_files s JOIN media_sources m ON m.id = s.media_source_id",
				"s.attempts > 0 AND m.store_key IN ('"+filmKey(3)+"', '"+filmKey(6)+"', '"+filmKey(9)+"')"),
		},
	},
}

// A claim of the readers' that finds work must not read more of the library
// for a larger backlog, whatever kind of work is all due.
func TestAClaimDoesNotReadMoreOfTheLibraryForALargerBacklog(t *testing.T) {
	record := &sentStatements{}
	built := map[int]libraries{}
	for _, copies := range []int{smallBacklog, largeBacklog} {
		built[copies] = buildLibraries(t, copies)
	}
	for _, each := range backlogs {
		t.Run(each.name, func(t *testing.T) {
			costs := map[int]map[string]claimCost{}
			for _, copies := range []int{smallBacklog, largeBacklog} {
				source := built[copies].films
				if each.known {
					source = built[copies].known
				}
				pool := cloned(t, source, record)
				for _, statement := range each.make {
					run(t, pool, statement)
				}
				run(t, pool, "VACUUM ANALYZE")
				costs[copies] = claimsOf(t, pool, record, each.taken)
				for _, cost := range costs[copies] {
					if rows := cost.busiest.handled(); rows > rowsPerNode {
						t.Errorf("with %d copies a claim's %s%s handled %d rows, over %d:\n%s",
							copies, cost.busiest.NodeType, onRelation(cost.busiest), int(rows), rowsPerNode, cost.sql)
					}
				}
			}
			if len(costs[smallBacklog]) == 0 {
				t.Fatalf("no claim statements were explained at %d copies", smallBacklog)
			}
			for key, small := range costs[smallBacklog] {
				large, found := costs[largeBacklog][key]
				if !found {
					t.Errorf("a claim explained at %d copies was missing at %d:\n%s", smallBacklog, largeBacklog, small.sql)
					continue
				}
				if large.buffers > small.buffers+buffersPerBacklog {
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
