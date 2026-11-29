//go:build integration

package library_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/library/librarytest"
	"jellyscale/internal/testenv"
)

// These need a disposable database and ffmpeg; test/integration.sh provides both.
func openDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testenv.DatabaseURL(t)
	ctx := context.Background()
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "TRUNCATE libraries CASCADE"); err != nil {
		t.Fatal(err)
	}
	return pool
}

func clip(t *testing.T, file string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", file).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
}

type fixture struct {
	pool  *pgxpool.Pool
	lib   *librarytest.Library
	media string
}

// scalar reads the one value a query returns.
func scalar[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var value T
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return value
}
