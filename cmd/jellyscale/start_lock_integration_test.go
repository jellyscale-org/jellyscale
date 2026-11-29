//go:build integration

package main_test

import (
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// lockHeld is how long the first replica keeps the migration lock while the second waits
// for it. It is twice the 5-second start-up bound in cmd/jellyscale/api.go: a wait for the
// lock must not end at that bound, and a shorter hold would not reach it.
const lockHeld = 10 * time.Second

// A replica that waits for the migration lock longer than the start-up bound still comes up
// once the lock is released. The design says only connecting and the first answer from
// Postgres have a time limit; waiting for another replica's migration, and running migrations,
// have none (docs/design/JS-301.md, Logs; AC7). The first replica holds the lock inside its own
// migration, so a slow migration is held the same way.
func TestJS301ReplicasWaitingForTheMigrationLockAreNotBoundedByStartUp(t *testing.T) {
	db := servertest.NewDatabase(t)
	release := servertest.HoldMarkCreation(t, db.Name)
	cfg := servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0"))
	env := servertest.Env(db.Password)

	first := servertest.Start(t, env, "api", "--config", cfg)
	first.Await(t, "the listening line", servertest.ListenedLine)
	servertest.WaitUntil(t, "the first replica waiting inside its migration", func() bool {
		return servertest.WaitingOnAdvisory(t, db.Name) > 0
	})

	second := servertest.Start(t, env, "api", "--config", cfg)
	second.Await(t, "the listening line", servertest.ListenedLine)
	second.Await(t, "the line saying it waits for the migration lock", servertest.Text(servertest.WaitingLine))
	servertest.WaitUntil(t, "the second replica waiting for the migration lock", func() bool {
		return servertest.WaitingOnAdvisory(t, db.Name) >= 2
	})

	time.Sleep(lockHeld)
	if out := second.Out().String(); strings.Contains(out, servertest.RefusedLine) {
		t.Fatalf("the second replica refused to start while it waited for the lock:\n%s", out)
	}

	release()
	first.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
	second.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
}
