//go:build integration

package people_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// takeChecks is the statement that takes the right to check sign-ins, under the
// lease's documented name, waiting for whoever has it.
const takeChecks = "select pg_advisory_lock(hashtextextended('identity-refresh', 0))"

// holdPeriodicChecks takes the right to check sign-ins for the rest of the
// check. It waits for a pass that is running, and no replica starts another: a
// session then seen waiting on a lock is a request's.
func (deploy *deployment) holdPeriodicChecks() {
	deploy.t.Helper()
	holder := servertest.Connect(deploy.t, deploy.db.Name)
	deploy.t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := holder.Exec(context.Background(), takeChecks); err != nil {
		deploy.t.Fatal(err)
	}
}

// endPassAndHoldChecks lets the running periodic check, which release holds, go
// on to its end, and keeps any other from starting until resume: what it left
// due stays as it left it. It queues for the right to check while that pass has
// it, so that no later pass can take it first.
func (deploy *deployment) endPassAndHoldChecks(release func()) (resume func()) {
	deploy.t.Helper()
	holder := servertest.Connect(deploy.t, deploy.db.Name)
	// Only ends a hang: the held pass ends once release lets it.
	bound, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	taken, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		_, err := holder.Exec(bound, takeChecks)
		taken <- err
	}()
	deploy.t.Cleanup(func() {
		cancel()
		<-done
		_ = holder.Close(context.Background())
	})
	servertest.WaitUntil(deploy.t, "the right to check to be queued for", func() bool {
		return deploy.count(`select count(*)::text from pg_locks where locktype = 'advisory' and not granted
			and database = (select oid from pg_database where datname = current_database())`) == 1
	})
	release()
	if err := <-taken; err != nil {
		deploy.t.Fatalf("taking the right to check after the held pass: %v", err)
	}
	return func() {
		if _, err := holder.Exec(context.Background(), "select pg_advisory_unlock_all()"); err != nil {
			deploy.t.Fatal(err)
		}
	}
}

// serveWithChecksHeld starts a replica at listen whose first periodic check, at
// its start, has the right to check and stops before it looks for what is due,
// until release. The check can then be run at the moment a check chooses.
func (deploy *deployment) serveWithChecksHeld(listen string) (base string, release func()) {
	deploy.t.Helper()
	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	arrived, until := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(until) })
	deploy.t.Cleanup(release)
	// A pass clears expired codes before it looks for what is due.
	proxy.OnStatement(func(sent []byte) bool {
		return bytes.Contains(bytes.ToLower(sent), []byte("delete from sign_in_codes"))
	}, func() {
		close(arrived)
		<-until
	}, nil)
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		deploy.t.Fatal(err)
	}
	lines := servertest.WithSetting(deploy.t, deploy.lines, "database.host", host)
	lines = servertest.WithSetting(deploy.t, lines, "database.port", port)
	lines = servertest.WithSetting(deploy.t, lines, "listen", listen)
	_, base = servertest.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, lines))
	awaitHeld(deploy.t, "the replica's first periodic check", arrived)
	return base, release
}
