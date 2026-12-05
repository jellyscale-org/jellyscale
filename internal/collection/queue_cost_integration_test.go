//go:build integration

package collection

// What the queue costs Postgres is the work its statements do, as Postgres
// counts it: with nothing to do it must not grow with the library.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	costCopies = 5_000
	// Far under one buffer for each copy of the library: what reading an index
	// where there is nothing, or one row, takes.
	idleBuffers = 100
	dueBuffers  = 1_000
)

type statement struct {
	sql  string
	args []any
}

// sentStatements keeps what a pool sends while it records.
type sentStatements struct {
	mutex     sync.Mutex
	recording bool
	sent      []statement
}

func (record *sentStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, started pgx.TraceQueryStartData) context.Context {
	record.mutex.Lock()
	defer record.mutex.Unlock()
	if record.recording {
		record.sent = append(record.sent, statement{started.SQL, slices.Clone(started.Args)})
	}
	return ctx
}

func (record *sentStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (record *sentStatements) during(do func()) []statement {
	record.mutex.Lock()
	record.recording, record.sent = true, nil
	record.mutex.Unlock()
	do()
	record.mutex.Lock()
	defer record.mutex.Unlock()
	record.recording = false
	return record.sent
}

// expectCheap runs each statement that reads again, as Postgres explains it, in
// a transaction that is rolled back.
func expectCheap(t *testing.T, pool *pgxpool.Pool, sent []statement, atMost int, when string) {
	t.Helper()
	ctx := context.Background()
	for _, each := range sent {
		first, _, _ := strings.Cut(strings.TrimSpace(each.sql), " ")
		if first = strings.TrimSpace(first); !strings.HasPrefix(first, "SELECT") && !strings.HasPrefix(first, "WITH") {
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
		var plans []struct {
			Plan struct {
				Hit  int `json:"Shared Hit Blocks"`
				Read int `json:"Shared Read Blocks"`
			}
			JIT json.RawMessage
		}
		if err := json.Unmarshal(explained, &plans); err != nil {
			t.Fatal(err)
		}
		if used := plans[0].Plan.Hit + plans[0].Plan.Read; used > atMost {
			t.Errorf("%s, a statement used %d buffers of a library of %d copies, over %d:\n%s", when, used, costCopies, atMost, each.sql)
		}
		if plans[0].JIT != nil {
			t.Errorf("%s, Postgres took a statement for so costly that it compiled it:\n%s", when, each.sql)
		}
	}
}

// readLibrary is a library with every film read and nothing to do: each copy
// with a file beside it, some files that are no video, and what waits without
// being due: hidden copies not checked; readings, replaced copies and files
// beside that wait for their retry; and the readings that first reads a store
// ended leave behind, which no copy has.
func readLibrary(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	numbered := " FROM generate_series(1, $1::int) n"
	run(t, pool, "INSERT INTO items (id, kind) SELECT md5('i' || n)::uuid, 'film'"+numbered, costCopies)
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, state, reason, reader, claimed_reader, retry_at)
		SELECT md5('r' || n)::uuid, 'video', 'identity ' || n, 'f', md5('m' || n)::uuid, 't',
			CASE WHEN n % 10 = 0 THEN 'failed' ELSE 'read' END,
			CASE WHEN n % 100 = 0 THEN 'read-failed' WHEN n % 10 = 0 THEN 'not-a-video' END,
			CASE WHEN n % 100 = 0 THEN 0 ELSE $2 END, $2,
			CASE WHEN n % 100 = 0 THEN now() + interval '1 day' END`+numbered, costCopies, readerVersion)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state,
			reading_id, checked_token, seen_token)
		SELECT md5('m' || n)::uuid, md5('i' || n)::uuid, 'films', 'film ' || n, 't', 1, 'identity ' || n, '',
			CASE WHEN n % 100 = 1 THEN 'hidden' ELSE 'present' END, md5('r' || n)::uuid,
			CASE WHEN n % 100 <> 1 THEN 't' END, 't'`+numbered, costCopies)
	run(t, pool, `INSERT INTO readings (id, kind, media_source_id, token, state, reader)
		SELECT md5('s' || n)::uuid, 'subtitle', md5('m' || n)::uuid, 't', 'read', $2`+numbered, costCopies, readerVersion)
	run(t, pool, `INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token)
		SELECT md5('m' || n)::uuid, 'beside ' || n, md5('s' || n)::uuid, 't', 't'`+numbered, costCopies)
	run(t, pool, `UPDATE media_sources SET checked_token = NULL, claimed_reader = $1, attempts = 1, retry_at = now() + interval '1 day'
		WHERE state = 'present' AND store_key LIKE '%2'`, readerVersion)
	run(t, pool, `UPDATE side_files SET checked_token = NULL, attempts = 1, retry_at = now() + interval '1 day'
		WHERE key LIKE '%3'`)
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, media_source_id, token, retry_at)
		SELECT md5('f' || n)::uuid, 'video', 'not read ' || n, md5('m' || n)::uuid, 't', now() - interval '1 day'`+numbered+
		" WHERE n % 50 = 0", costCopies)
	run(t, pool, "VACUUM ANALYZE")
}

func costReader(pool *pgxpool.Pool, films Files) *Reader {
	return &Reader{Pool: pool, Worker: "w", Locations: []Location{{Name: "films", Files: films}},
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
}

func TestAnIdleReaderAsksOneStatementThatDoesNotGrowWithTheLibrary(t *testing.T) {
	record := &sentStatements{}
	pool := tracedPool(t, record)
	readLibrary(t, pool)
	reader := costReader(pool, nil)
	general, checks := reader.takes()
	for name, takes := range map[string][]takeWork{"a general reader": general, "the reader of checks": checks} {
		sent := record.during(func() {
			worked, err := reader.next(context.Background(), takes)
			if err != nil || worked {
				t.Errorf("%s of an idle library worked %v, %v", name, worked, err)
			}
		})
		if len(sent) != 1 {
			t.Errorf("%s sent %d statements with nothing to do; want one", name, len(sent))
		}
		expectCheap(t, pool, sent, idleBuffers, name+" with nothing to do")
	}
}

// Each kind of work is found among a library's read films, at a cost that does
// not grow with them either.
func TestEachKindOfDueWorkIsTakenWithoutReadingTheLibrary(t *testing.T) {
	const one = " WHERE id = md5('m7')::uuid"
	const itsReading = " WHERE id = md5('r7')::uuid"
	const itsBeside = " WHERE media_source_id = md5('m7')::uuid"
	const itsBesideReading = " WHERE id = md5('s7')::uuid"
	lapsed := "worker = 'gone', lease_expires_at = now() - interval '1 minute'"
	// No film of the library is in its location, so a check finds it gone and a
	// read is told it changed.
	kinds := []struct {
		name, due, taken string
		raised           map[string]int64
	}{
		{name: "a replaced copy to check", due: "UPDATE media_sources SET checked_token = NULL" + one,
			taken: "attempts > 0 FROM media_sources" + one},
		{name: "a new copy to read", due: "UPDATE media_sources SET checked_token = NULL, content_identity = 'new'" + one,
			taken: "retry_at IS NOT NULL OR missing FROM media_sources" + one},
		{name: "a file beside to check", due: "UPDATE side_files SET checked_token = NULL" + itsBeside,
			taken: "attempts > 0 FROM side_files" + itsBeside},
		{name: "a film waiting to be read", due: "UPDATE readings SET state = 'waiting', claimed_reader = 0" + itsReading,
			taken: "reason = 'changed' FROM media_sources" + one},
		{name: "a film an older reader read", due: "UPDATE readings SET reader = 0, claimed_reader = 0" + itsReading,
			taken: "reason = 'changed' FROM media_sources" + one},
		{name: "a retry that has come", due: "UPDATE readings SET state = 'failed', reason = 'read-failed', retry_at = now() - interval '1 second'" + itsReading,
			taken: "reason = 'changed' FROM media_sources" + one},
		{name: "a file beside waiting to be read", due: "UPDATE readings SET state = 'waiting'" + itsBesideReading,
			taken: "reason = 'changed' FROM side_files" + itsBeside},
		{name: "a file beside an older reader read", due: "UPDATE readings SET reader = 0" + itsBesideReading,
			taken: "reason = 'changed' FROM side_files" + itsBeside},
		{name: "a film a raised limit reads again", raised: map[string]int64{"keyframes": 1},
			due:   "UPDATE readings SET limits_hit = '{keyframes}'" + itsReading,
			taken: "reason = 'changed' FROM media_sources" + one},
		{name: "a copy a raised limit checks again", raised: map[string]int64{"requests": 1},
			due: `WITH own AS (INSERT INTO readings (id, kind, media_source_id, token, state, reader, unfingerprinted_limit)
				VALUES (md5('own')::uuid, 'video', md5('m7')::uuid, 't', 'read', ` + fmt.Sprint(readerVersion) + `, 'requests') RETURNING id)
				UPDATE media_sources SET reading_id = own.id FROM own WHERE media_sources.id = md5('m7')::uuid`,
			taken: "attempts > 0 FROM media_sources" + one},
		{name: "a reading whose worker is gone", due: "UPDATE readings SET " + lapsed + itsReading,
			taken: "worker IS NULL FROM readings" + itsReading},
		{name: "a check whose worker is gone", due: "UPDATE media_sources SET " + lapsed + one,
			taken: "worker IS NULL FROM media_sources" + one},
		{name: "a check beside whose worker is gone", due: "UPDATE side_files SET " + lapsed + itsBeside,
			taken: "worker IS NULL FROM side_files" + itsBeside},
	}
	before := raisedLimits
	t.Cleanup(func() { raisedLimits = before })
	for _, kind := range kinds {
		t.Run(kind.name, func(t *testing.T) {
			raisedLimits = before
			if kind.raised != nil {
				raisedLimits = kind.raised
			}
			record := &sentStatements{}
			pool := tracedPool(t, record)
			readLibrary(t, pool)
			films, _ := listedCopy(t, pool)
			// The copy that brought the location is not part of the library.
			run(t, pool, "DELETE FROM media_sources WHERE store_key = 'film.mkv'")
			run(t, pool, kind.due)
			reader := costReader(pool, films.Locations[0].Files)
			general, _ := reader.takes()
			sent := record.during(func() {
				if _, err := reader.next(context.Background(), general); err != nil {
					t.Fatal(err)
				}
			})
			if !holds(t, pool, kind.taken) {
				t.Error("it was not taken")
			}
			expectCheap(t, pool, sent, dueBuffers, "with "+kind.name)
		})
	}
}
