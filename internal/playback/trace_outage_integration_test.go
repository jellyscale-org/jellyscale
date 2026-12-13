//go:build integration

package playback

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

const traceChannelTimeout = 30 * time.Second

type traceSummary struct{ dropped, unconfirmed uint64 }

// traceHandler keeps the failure writer's lines and signals the two it sends
// for an outage, so a check waits on the writer, not on a duration.
type traceHandler struct {
	mu        sync.Mutex
	records   []slog.Record
	away      chan struct{}
	recovered chan traceSummary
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
		var summary traceSummary
		record.Attrs(func(attr slog.Attr) bool {
			switch attr.Key {
			case "dropped":
				summary.dropped = attr.Value.Uint64()
			case "unconfirmed":
				summary.unconfirmed = attr.Value.Uint64()
			}
			return true
		})
		select {
		case handler.recovered <- summary:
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

// traceRig is one failure writer, its database through a proxy, and a direct
// pool the test reads while the proxy holds or refuses connections. The timer
// steps and the write deadline are the test's, so nothing waits on a duration
// to know when the writer failed or recovered.
type traceRig struct {
	t       *testing.T
	proxy   *testenv.DBProxy
	pool    *pgxpool.Pool
	direct  *pgxpool.Pool
	logs    *traceHandler
	retry   chan time.Time
	service *Service
	titleID string
}

func newTraceRig(t *testing.T) *traceRig {
	t.Helper()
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

	logs := &traceHandler{away: make(chan struct{}), recovered: make(chan traceSummary, 1)}
	rig := &traceRig{
		t: t, proxy: proxy, pool: pool, direct: direct, logs: logs,
		retry:   make(chan time.Time, 16),
		titleID: titleID,
	}
	rig.service = &Service{
		Pool: pool, Log: slog.New(logs), FailureRetry: rig.retry,
		FailureWriteWait: 300 * time.Millisecond,
	}
	return rig
}

func (rig *traceRig) record() {
	rig.t.Helper()
	rig.service.recordFailure("refused", rig.titleID, "", TrackNotFound,
		cause{why: "a subtitle named as sound", fix: "pick an audio track"})
}

func (rig *traceRig) countRows() int {
	rig.t.Helper()
	var count int
	err := rig.direct.QueryRow(context.Background(), `SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid`, rig.titleID).Scan(&count)
	if err != nil {
		rig.t.Fatal(err)
	}
	return count
}

func (rig *traceRig) step() {
	rig.t.Helper()
	rig.retry <- time.Now()
}

func (rig *traceRig) awaitAway() {
	rig.t.Helper()
	select {
	case <-rig.logs.away:
	case <-time.After(traceChannelTimeout):
		rig.t.Fatal("the writer never said the database was away")
	}
}

func (rig *traceRig) awaitRecovered() traceSummary {
	rig.t.Helper()
	select {
	case summary := <-rig.logs.recovered:
		return summary
	case <-time.After(traceChannelTimeout):
		rig.t.Fatal("the writer never reported recovery")
		return traceSummary{}
	}
}

func (rig *traceRig) noPrivateWords() {
	rig.t.Helper()
	for _, forbidden := range []string{"Trace Tracks", rig.titleID, "/", "raw"} {
		if strings.Contains(rig.logs.text(), forbidden) {
			rig.t.Errorf("an outage log line carries %q: %s", forbidden, rig.logs.text())
		}
	}
}

// A stalled first connection hides an overflowing queue from the writer until
// it times out. Every overflow is counted when it is enqueued, so the recovery
// line reports all of them, not just the one failed write the writer saw.
func TestATraceWriterCountsRecordsDroppedBeforeItNoticesAnOutage(t *testing.T) {
	rig := newTraceRig(t)
	rig.proxy.Hold() // The writer's first connection cannot reach Postgres.
	defer rig.proxy.Release()

	const overflow = 17
	rig.record()
	servertest.WaitUntil(t, "the writer to take the first record", func() bool {
		return len(rig.service.failCh) == 0
	})
	for range failureQueueSize + overflow {
		rig.record()
	}
	rig.awaitAway()
	if got := rig.logs.count(traceAwayLine); got != 1 {
		t.Errorf("%d outage-start lines for a stalled connection, want one", got)
	}

	rig.proxy.Release()
	rig.step()
	summary := rig.awaitRecovered()
	if summary.dropped != overflow+1 || summary.unconfirmed != 0 {
		t.Errorf("recovery reported %d dropped and %d unconfirmed, want %d and 0",
			summary.dropped, summary.unconfirmed, overflow+1)
	}
	if got := rig.logs.count(traceRecoveredLine); got != 1 {
		t.Errorf("%d recovery lines, want one", got)
	}
	servertest.WaitUntil(t, "the queued records to be written after recovery", func() bool {
		return rig.countRows() == failureQueueSize
	})
	rig.noPrivateWords()
}

// A reply held until the write times out leaves a row that may or may not be
// stored. It is counted as unconfirmed, never as dropped, and tracing still
// works after the reply is let go.
func TestATraceWriterDoesNotCallLostRepliesDropped(t *testing.T) {
	rig := newTraceRig(t)
	replied := make(chan struct{})
	rig.proxy.OnStatement(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playback_failures")) },
		nil,
		func() { <-replied },
	)

	rig.record() // Its reply is held until the writer's deadline passes.
	rig.record() // Waits in the queue until the writer comes back.
	rig.awaitAway()
	close(replied)

	rig.step()
	summary := rig.awaitRecovered()
	if summary.unconfirmed != 1 || summary.dropped != 0 {
		t.Errorf("recovery reported %d unconfirmed and %d dropped, want 1 and 0", summary.unconfirmed, summary.dropped)
	}
	servertest.WaitUntil(t, "a normal write after the lost reply", func() bool {
		return rig.countRows() == 1
	})
	rig.noPrivateWords()
}

// The queue can be empty when the database answers again. The writer probes
// after its backoff and still sends the recovery summary.
func TestATraceWriterReportsRecoveryWithAnEmptyQueue(t *testing.T) {
	rig := newTraceRig(t)
	rig.proxy.Away()
	defer rig.proxy.Back()

	rig.record()
	rig.awaitAway()
	if got := rig.service.failDropped.Load(); got != 1 {
		t.Errorf("%d records dropped before the probe, want one", got)
	}

	rig.proxy.Back()
	rig.step()
	summary := rig.awaitRecovered()
	if summary.dropped != 1 || summary.unconfirmed != 0 {
		t.Errorf("recovery reported %d dropped and %d unconfirmed, want 1 and 0", summary.dropped, summary.unconfirmed)
	}
	rig.record()
	servertest.WaitUntil(t, "a write after recovery with nothing queued", func() bool {
		return rig.countRows() == 1
	})
	rig.noPrivateWords()
}

// The writer connects with its own configuration: when only its backend is
// ended, the request pool is not marked away and its idle connection stands.
func TestAFailureWriterDoesNotResetRequestConnections(t *testing.T) {
	rig := newTraceRig(t)
	ctx := context.Background()
	rig.record()
	servertest.WaitUntil(t, "the writer's first record", func() bool {
		return rig.countRows() == 1
	})

	request, err := rig.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var requestPID int
	if err := request.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&requestPID); err != nil {
		t.Fatal(err)
	}
	request.Release()

	var writerPID int
	servertest.WaitUntil(t, "the writer's own session", func() bool {
		err := rig.direct.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			WHERE application_name = $1 AND pid <> $2 AND query LIKE 'INSERT INTO playback_failures%' LIMIT 1`,
			rig.proxy.Name(), requestPID).Scan(&writerPID)
		return err == nil
	})
	if _, err := rig.direct.Exec(ctx, `SELECT pg_terminate_backend($1::int)`, writerPID); err != nil {
		t.Fatal(err)
	}

	rig.record() // Uses the ended writer backend.
	rig.awaitAway()
	if db.Of(rig.pool).Away() {
		t.Error("a writer connection failure marked the request pool away")
	}
	var alive int
	if err := rig.direct.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE pid = $1::int`, requestPID).Scan(&alive); err != nil {
		t.Fatal(err)
	}
	if alive != 1 {
		t.Errorf("%d request sessions remained after the writer failed, want the one that could still ping", alive)
	}
	rig.noPrivateWords()
}
