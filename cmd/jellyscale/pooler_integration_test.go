//go:build integration

package main_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

// The images of this check: a Postgres of its own, which a pooler in a container
// can reach, and PgBouncer.
const (
	poolerPostgres = "mirror.gcr.io/library/postgres:18-alpine"
	poolerImage    = "edoburu/pgbouncer@sha256:8638aa563607256d3c7440437534195f1066a92b68015d89ae9d6b935b444a6d"
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		t.Fatalf("this test needs docker and the images %s and %s: docker %s: %v", poolerPostgres, poolerImage, args[0], err)
	}
	return strings.TrimSpace(string(out))
}

// sessionPooler starts a Postgres with PgBouncer before it in session mode, and
// returns the port the pooler answers on.
func sessionPooler(t *testing.T, password string) uint16 {
	t.Helper()
	tag := servertest.RandomHex(t, 4)
	postgres, pooler := "jellyscale-it-pooled-pg-"+tag, "jellyscale-it-pgbouncer-"+tag
	label := "jellyscale-it-run=" + os.Getenv("JELLYSCALE_IT_RUN")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", pooler, postgres).Run() })
	// The pooler shares the Postgres container's network, so both ports are its.
	docker(t, "run", "-d", "--rm", "--name", postgres, "--label", label, "-e", "POSTGRES_PASSWORD="+password,
		"-p", "127.0.0.1::6432", poolerPostgres)
	docker(t, "run", "-d", "--rm", "--name", pooler, "--label", label, "--network", "container:"+postgres,
		"-e", "DB_HOST=127.0.0.1", "-e", "DB_USER=postgres", "-e", "DB_PASSWORD="+password, "-e", "LISTEN_PORT=6432",
		"-e", "AUTH_TYPE=scram-sha-256", "-e", "POOL_MODE=session", "-e", "DEFAULT_POOL_SIZE=60", poolerImage)
	_, published, _ := strings.Cut(strings.Split(docker(t, "port", postgres, "6432/tcp"), "\n")[0], ":")
	port, err := strconv.ParseUint(published, 10, 16)
	if err != nil {
		t.Fatalf("the pooler's port %q: %v", published, err)
	}
	return uint16(port)
}

// An operator may put a session-mode pooler before Postgres and set nothing up
// for it: every role starts through it, and a session there still ends a
// transaction left idle for 5 s.
func TestEveryRoleWorksBehindASessionModePoolerAndItsSessionsEndAnIdleTransaction(t *testing.T) {
	password := "pooled-" + servertest.RandomHex(t, 8)
	settings := db.Settings{Host: "127.0.0.1", Port: sessionPooler(t, password), Name: "postgres", User: "postgres", Password: password, TLS: "disable"}
	database := servertest.Database{Name: settings.Name, User: settings.User, Password: password}
	lines := servertest.Settings(t, database, "127.0.0.1:0")
	lines = servertest.WithSetting(t, lines, "database.host", settings.Host)
	lines = servertest.WithSetting(t, lines, "database.port", strconv.Itoa(int(settings.Port)))
	lines = append(lines, "made.location = made", "location.made.kind = disk", "location.made.path = "+t.TempDir(),
		"location.films.kind = disk", "location.films.path = "+t.TempDir())
	config := servertest.ConfigFile(t, lines)

	ctx := context.Background()
	// The pooler answers once its Postgres does.
	servertest.WaitUntil(t, "Postgres answering through the pooler", func() bool {
		conn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
			settings.User, password, settings.Host, settings.Port, settings.Name))
		if err != nil {
			return false
		}
		defer conn.Close(ctx)
		return conn.Ping(ctx) == nil
	})
	servertest.Serve(t, servertest.Env(password), config)
	worker := servertest.Start(t, servertest.Env(password), "worker", "--config", config)
	worker.Await(t, "the ready line", servertest.Text("Ready: jellyscale worker."))
	worker.Await(t, "the scan at start finishing", servertest.Text("finished: "))

	pool, err := db.Open(ctx, settings)
	if err != nil {
		t.Fatalf("connecting through the pooler as the server does: %v", err)
	}
	defer pool.Close()
	own, err := db.NewLock(ctx, pool)
	if err != nil {
		t.Fatalf("a connection of its own through the pooler: %v", err)
	}
	defer own.Release()
	var pooled, apart string
	if err := pool.QueryRow(ctx, "SHOW idle_in_transaction_session_timeout").Scan(&pooled); err != nil {
		t.Fatal(err)
	}
	if err := own.Conn().QueryRow(ctx, "SHOW idle_in_transaction_session_timeout").Scan(&apart); err != nil {
		t.Fatal(err)
	}
	if pooled != "5s" || apart != "5s" {
		t.Errorf("through the pooler the timeout reads %q in the pool and %q on a connection of its own, want 5s", pooled, apart)
	}
}
