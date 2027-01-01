//go:build integration

package playback

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

const traceChannelTimeout = 30 * time.Second

type traceSummary struct {
	count uint64
	since string
}

func parseTraceSummary(message string) traceSummary {
	_, rest, _ := strings.Cut(message, "; ")
	var summary traceSummary
	_, _ = fmt.Sscan(rest, &summary.count)
	_, summary.since, _ = strings.Cut(rest, " since ")
	return summary
}

// traceHandler keeps the writer's lines and signals the ones a test waits on,
// so a check follows the writer's steps rather than a duration.
type traceHandler struct {
	mu        sync.Mutex
	records   []slog.Record
	down      chan struct{}
	recovered chan traceSummary
	periodic  chan traceSummary
}

func (handler *traceHandler) Enabled(context.Context, slog.Level) bool { return true }

func (handler *traceHandler) Handle(_ context.Context, record slog.Record) error {
	handler.mu.Lock()
	handler.records = append(handler.records, record)
	handler.mu.Unlock()
	switch {
	case record.Message == traceUnavailableLine:
		select {
		case handler.down <- struct{}{}:
		default:
		}
	case strings.HasPrefix(record.Message, traceRecoveredPrefix):
		select {
		case handler.recovered <- parseTraceSummary(record.Message):
		default:
		}
	case strings.HasPrefix(record.Message, traceStillPrefix):
		select {
		case handler.periodic <- parseTraceSummary(record.Message):
		default:
		}
	}
	return nil
}

func (handler *traceHandler) WithAttrs([]slog.Attr) slog.Handler { return handler }
func (handler *traceHandler) WithGroup(string) slog.Handler      { return handler }

func (handler *traceHandler) countPrefix(prefix string) int {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	count := 0
	for _, record := range handler.records {
		if strings.HasPrefix(record.Message, prefix) {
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
	}
	return strings.Join(lines, "\n")
}

// traceRig is one failure writer, its database through a proxy, and a direct
// pool the test reads while the proxy holds or refuses connections. The timer
// steps and write deadline are the test's, so nothing waits on a duration to
// know when the writer failed or recovered.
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

	logs := &traceHandler{
		down: make(chan struct{}, 4), recovered: make(chan traceSummary, 4), periodic: make(chan traceSummary, 4),
	}
	rig := &traceRig{
		t: t, proxy: proxy, pool: pool, direct: direct, logs: logs,
		retry: make(chan time.Time, 16), titleID: titleID,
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
		cause{why: "a subtitle named as sound", fix: "pick an audio track"}, nil)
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

func (rig *traceRig) awaitDown() {
	rig.t.Helper()
	select {
	case <-rig.logs.down:
	case <-time.After(traceChannelTimeout):
		rig.t.Fatal("the writer never said trace recording was unavailable")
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

// A read-only database answers reads but refuses inserts: it must not be
// called recovered. Only the first insert that succeeds after writes return
// sends the recovery summary, and at most one periodic line is sent meanwhile.
func TestATraceWriterOnlyRecoversAfterAnInsertSucceeds(t *testing.T) {
	rig := newTraceRig(t)
	ctx := context.Background()
	var name string
	if err := rig.direct.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := rig.direct.Exec(ctx, `ALTER DATABASE `+quoted+` SET default_transaction_read_only = on`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = rig.direct.Exec(context.Background(), `ALTER DATABASE `+quoted+` RESET default_transaction_read_only`)
	})

	const records = 5
	for range records {
		rig.record()
	}
	rig.awaitDown()
	for saved := uint64(1); saved <= uint64(failurePeriodicAfter); saved++ {
		servertest.WaitUntil(t, "the refused insert to be counted", func() bool {
			return rig.service.failUnsaved.Load() == saved
		})
		rig.step()
	}
	servertest.WaitUntil(t, "the refused insert after the periodic line to be counted", func() bool {
		return rig.service.failUnsaved.Load() == 1
	})
	if got := rig.logs.countPrefix(traceRecoveredPrefix); got != 0 {
		t.Errorf("%d recovery lines while inserts were refused, want none", got)
	}
	if got := rig.logs.countPrefix(traceStillPrefix); got != 1 {
		t.Errorf("%d periodic lines while still down, want one", got)
	}

	if _, err := rig.direct.Exec(ctx, `ALTER DATABASE `+quoted+` RESET default_transaction_read_only`); err != nil {
		t.Fatal(err)
	}
	rig.step()
	summary := rig.awaitRecovered()
	if summary.count == 0 || summary.since == "" {
		t.Errorf("recovery summary is %+v, want a count and the time it began", summary)
	}
	servertest.WaitUntil(t, "a successful insert after writes returned", func() bool {
		return rig.countRows() == 1
	})
	rig.noPrivateWords()
}

// Each outage gets its own summary: the count is reset when that summary is
// written, so the second one does not include the first one's records.
func TestTwoTraceOutagesReportTheirOwnCounts(t *testing.T) {
	rig := newTraceRig(t)
	oneOutage := func() traceSummary {
		before := rig.service.failUnsaved.Load()
		rig.proxy.Away()
		const records = 3
		for range records {
			rig.record()
		}
		rig.awaitDown()
		servertest.WaitUntil(t, "the first failed insert to be counted", func() bool {
			return rig.service.failUnsaved.Load() == before+1
		})
		rig.step()
		servertest.WaitUntil(t, "the second failed insert to be counted", func() bool {
			return rig.service.failUnsaved.Load() == before+2
		})
		rig.proxy.Back()
		rig.step()
		return rig.awaitRecovered()
	}

	first := oneOutage()
	second := oneOutage()
	if first.count != 2 || second.count != 2 {
		t.Errorf("outages reported %d and %d may-not-have-been-saved records, want 2 and 2", first.count, second.count)
	}
	servertest.WaitUntil(t, "one successful insert from each outage", func() bool {
		return rig.countRows() == 2
	})
	rig.noPrivateWords()
}

// A commit whose reply was held until the write timed out may or may not have
// been stored. It is counted once, in the one summary that covers it.
func TestATraceLostCommitReplyIsCountedAsMayNotHaveBeenSaved(t *testing.T) {
	rig := newTraceRig(t)
	replied := make(chan struct{})
	rig.proxy.OnStatement(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playback_failures")) },
		nil,
		func() { <-replied },
	)

	rig.record()
	rig.record()
	rig.awaitDown()
	close(replied)

	rig.step()
	summary := rig.awaitRecovered()
	if summary.count != 1 {
		t.Errorf("recovery reported %d records that may not have been saved, want the one lost reply", summary.count)
	}
	servertest.WaitUntil(t, "a normal write after the lost reply", func() bool {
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
	if _, err := rig.direct.Exec(ctx, `SELECT pg_terminate_backend($1::int, 10000)`, writerPID); err != nil {
		t.Fatal(err)
	}

	rig.record()
	rig.awaitDown()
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

// The trace writer counts each record it saves, each write that fails, and
// each recovery after recording was unavailable.
func TestTraceWriterCountsSavedFailedAndRecovered(t *testing.T) {
	rig := newTraceRig(t)
	savedBefore := counterValue(t, traceRecords.WithLabelValues("saved"))
	failedBefore := counterValue(t, traceRecords.WithLabelValues("failed"))
	recoveredBefore := counterValue(t, traceRecoveries)

	rig.record()
	servertest.WaitUntil(t, "a saved trace record to be counted", func() bool {
		return counterValue(t, traceRecords.WithLabelValues("saved")) == savedBefore+1
	})
	if got := rig.countRows(); got != 1 {
		t.Fatalf("%d trace rows after one saved record, want 1", got)
	}
	if got := counterValue(t, traceRecords.WithLabelValues("failed")); got != failedBefore {
		t.Errorf("failed records = %v before any failure, want %v", got, failedBefore)
	}
	if got := counterValue(t, traceRecoveries); got != recoveredBefore {
		t.Errorf("recoveries = %v before any outage, want %v", got, recoveredBefore)
	}

	rig.proxy.Away()
	rig.record()
	rig.awaitDown()
	if got := counterValue(t, traceRecords.WithLabelValues("failed")); got != failedBefore+1 {
		t.Errorf("a failed write added %v, want 1", got-failedBefore)
	}
	if got := counterValue(t, traceRecoveries); got != recoveredBefore {
		t.Errorf("recoveries = %v while unavailable, want %v", got, recoveredBefore)
	}

	rig.proxy.Back()
	rig.record()
	rig.step()
	rig.awaitRecovered()
	servertest.WaitUntil(t, "the recovered trace record to be saved and counted", func() bool {
		return counterValue(t, traceRecords.WithLabelValues("saved")) == savedBefore+2
	})
	if got := counterValue(t, traceRecoveries); got != recoveredBefore+1 {
		t.Errorf("recoveries rose by %v, want 1", got-recoveredBefore)
	}
	if got := rig.countRows(); got != 2 {
		t.Errorf("%d trace rows after the recovered write, want 2", got)
	}
}
