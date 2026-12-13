//go:build integration

package playback

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

const (
	traceAwayLine       = "playback failure records cannot be written while the database is away; tracing is unavailable"
	traceRecoveredLine  = "playback failure tracing recovered after the database came back"
	traceChannelTimeout = 30 * time.Second
)

// traceHandler keeps the failure writer's lines and signals the two it sends
// for an outage, so a check waits on the writer, not on a duration.
type traceHandler struct {
	mu        sync.Mutex
	records   []slog.Record
	away      chan struct{}
	recovered chan uint64
	onceAway  sync.Once
}

func (handler *traceHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler *traceHandler) Handle(_ context.Context, record slog.Record) error {
	handler.mu.Lock()
	handler.records = append(handler.records, record)
	handler.mu.Unlock()
	switch record.Message {
	case traceAwayLine:
		handler.onceAway.Do(func() { close(handler.away) })
	case traceRecoveredLine:
		var dropped uint64
		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key == "dropped" {
				dropped = attr.Value.Uint64()
			}
			return true
		})
		select {
		case handler.recovered <- dropped:
		default:
		}
	}
	return nil
}

func (handler *traceHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }
func (handler *traceHandler) WithGroup(string) slog.Handler      { return handler }

func (handler *traceHandler) count(message string) int {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	count := 0
	for _, record := range handler.records {
		if record.Message == message {
			count++
		}
	}
	return count
}

func (handler *traceHandler) text() string {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	var lines []string
	for _, record := range handler.records {
		lines = append(lines, record.Message)
		record.Attrs(func(attr slog.Attr) bool {
			lines = append(lines, attr.Key+"="+attr.Value.String())
			return true
		})
	}
	return strings.Join(lines, "\n")
}

func traceCount(t *testing.T, pool *pgxpool.Pool, titleID string) int {
	t.Helper()
	var count int
	err := pool.QueryRow(context.Background(), `SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid`, titleID).Scan(&count)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// An outage of the failure-record writer logs once when writes start failing
// and once when they recover with the records dropped meanwhile; it retries on
// steps from an injected timer, never one try and one line per queued record.
// Normal writes and a trace search work after the database comes back, and no
// line carries the film, an id, a path or a raw request value.
func TestATraceWriterOutageLogsOnceAndReportsWhatItDropped(t *testing.T) {
	ctx := context.Background()
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	pool, err := dbtest.OpenDSN(ctx, proxy.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	direct, err := dbtest.OpenDSN(ctx, testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(direct.Close)

	titleID := uuid.NewString()
	const title = "Trace Tracks"
	if _, err := direct.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1, 'film', $2, 'film|trace tracks||')`, titleID, title); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = direct.Exec(context.Background(), `DELETE FROM playback_failures WHERE title_id = $1::uuid`, titleID)
		_, _ = direct.Exec(context.Background(), `DELETE FROM items WHERE id = $1::uuid`, titleID)
	})

	logs := &traceHandler{away: make(chan struct{}), recovered: make(chan uint64, 1)}
	retry := make(chan time.Time, 8)
	service := &Service{Pool: pool, Log: slog.New(logs), FailureRetry: retry}
	record := func() {
		service.recordFailure("refused", titleID, "", TrackNotFound, cause{why: "a subtitle named as sound", fix: "pick an audio track"})
	}

	record()
	servertest.WaitUntil(t, "the first failure record to be written", func() bool {
		return traceCount(t, direct, titleID) == 1
	})

	proxy.Away()
	defer proxy.Back()
	const queued = 12
	for range queued {
		record()
	}
	select {
	case <-logs.away:
	case <-time.After(traceChannelTimeout):
		t.Fatal("the writer never said the database was away")
	}
	if got := logs.count(traceAwayLine); got != 1 {
		t.Errorf("%d outage-start lines for %d queued records, want one", got, queued)
	}
	if got := logs.count(traceRecoveredLine); got != 0 {
		t.Errorf("%d recovery lines before the database came back, want none", got)
	}

	// Three more failed writes on injected timer steps: each loses one record,
	// and none adds a line.
	const retriedWhileAway = 3
	for range retriedWhileAway {
		retry <- time.Now()
	}
	servertest.WaitUntil(t, "the three retried writes to fail", func() bool {
		return service.failDropped.Load() == retriedWhileAway+1
	})
	if got := logs.count(traceAwayLine) + logs.count(traceRecoveredLine); got != 1 {
		t.Errorf("%d outage lines after %d failed writes, want one", got, retriedWhileAway+1)
	}

	proxy.Back()
	retry <- time.Now()
	select {
	case dropped := <-logs.recovered:
		if dropped != retriedWhileAway+1 {
			t.Errorf("reported %d dropped records, want %d", dropped, retriedWhileAway+1)
		}
	case <-time.After(traceChannelTimeout):
		t.Fatal("the writer never reported recovery")
	}
	servertest.WaitUntil(t, "the queued records to be written after recovery", func() bool {
		return traceCount(t, direct, titleID) == queued-retriedWhileAway
	})

	// A failure after recovery takes no injected step, and a trace search finds
	// the film's retained failures.
	record()
	servertest.WaitUntil(t, "a normal write after recovery", func() bool {
		return traceCount(t, direct, titleID) == queued-retriedWhileAway+1
	})
	found, _, err := Trace(ctx, direct, title, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Title != title {
		t.Fatalf("trace after recovery found %+v, want the film's failures", found)
	}

	for _, forbidden := range []string{title, titleID, "/", "raw"} {
		if strings.Contains(logs.text(), forbidden) {
			t.Errorf("an outage log line carries %q: %s", forbidden, logs.text())
		}
	}
}
