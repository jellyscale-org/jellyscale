//go:build integration

package db

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv"
)

// The words and fields a pool's outage lines carry (docs/design/JS-301.md, Logs).
const (
	awayMessage = "Postgres is away; requests that need it wait, and workers go on"
	backMessage = "Postgres is back"
	causeField  = "cause"
	awayField   = "was away"
)

// outageCauses are the only values the field cause takes: never library text.
var outageCauses = []string{"the connection to Postgres failed", "Postgres is restarting or shutting down"}

// reachBound only ends a wait that never comes: a right pool logs its recovery in milliseconds.
const reachBound = 10 * time.Second

// logBuffer collects the lines a pool's watcher writes while the check reads them.
type logBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (buffer *logBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.text.Write(data)
}

func (buffer *logBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.text.String()
}

// A pool made by Open logs Postgres going away and coming back, with the design's words: the
// away line carries cause, one of the two causes, and the back line carries was away. Neither
// carries the driver's text (Platform rule 11: nothing fails silently).
func TestAPoolLogsPostgresGoingAwayAndBackWithAFixedReason(t *testing.T) {
	var logs logBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	ctx := context.Background()
	dsn := testenv.DatabaseURL(t)
	pool, err := openDSN(ctx, dsn, WithMaxConns(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	endPoolBackend(t, dsn, pool)

	if _, err := pool.Exec(ctx, "SELECT 1"); err == nil {
		t.Fatal("a query on a connection Postgres had ended succeeded")
	}
	away := recordWithMessage(logs.String(), awayMessage)
	if away == nil {
		t.Fatalf("the pool did not log %q:\n%s", awayMessage, logs.String())
	}
	if cause, _ := away[causeField].(string); !slices.Contains(outageCauses, cause) {
		t.Errorf("the away line's %s is %q; want one of %q", causeField, cause, outageCauses)
	}

	deadline := time.Now().Add(reachBound)
	for recordWithMessage(logs.String(), backMessage) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the pool did not log %q within %v:\n%s", backMessage, reachBound, logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	back := recordWithMessage(logs.String(), backMessage)
	if _, ok := back[awayField]; !ok {
		t.Errorf("the back line has no field %q: %v", awayField, back)
	}
	if strings.Contains(logs.String(), "terminating connection") {
		t.Errorf("the driver's text reached the log:\n%s", logs.String())
	}
}

// endPoolBackend makes Postgres end the one connection the pool holds, as a restart does.
func endPoolBackend(t *testing.T, dsn string, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	held, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := held.Conn().PgConn().PID()
	held.Release()

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "SELECT pg_terminate_backend($1)", pid); err != nil {
		t.Fatal(err)
	}
}

// recordWithMessage returns the first JSON log record in out whose message is exactly text,
// or nil. The design says the message is exactly its words.
func recordWithMessage(out, text string) map[string]any {
	for _, line := range strings.Split(out, "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		if message, _ := record["msg"].(string); message == text {
			return record
		}
	}
	return nil
}
