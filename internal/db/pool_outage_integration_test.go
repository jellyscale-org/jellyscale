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

// outageCauses are the causes the design names for a lost connection and for a restart
// (docs/design/JS-301.md, Start-up messages). A pool's warning may carry only these.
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

// A pool made by Open says when Postgres goes away and when it is back, with a reason from
// the fixed causes and never the driver's text (Platform rule 11: nothing fails silently).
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
	away := recordWithMessage(logs.String(), "Postgres is away")
	if away == nil || !carriesACause(away) {
		t.Errorf("the pool did not log Postgres going away with a fixed cause:\n%s", logs.String())
	}

	deadline := time.Now().Add(reachBound)
	for recordWithMessage(logs.String(), "Postgres is back") == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the pool did not log Postgres coming back within %v:\n%s", reachBound, logs.String())
		}
		time.Sleep(20 * time.Millisecond)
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

// recordWithMessage returns the first JSON log record in out whose message holds text, or nil.
func recordWithMessage(out, text string) map[string]any {
	for _, line := range strings.Split(out, "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		if message, _ := record["msg"].(string); strings.Contains(message, text) {
			return record
		}
	}
	return nil
}

// carriesACause says whether one of the record's values is one of the fixed causes.
func carriesACause(record map[string]any) bool {
	for _, value := range record {
		if text, _ := value.(string); slices.Contains(outageCauses, text) {
			return true
		}
	}
	return false
}
