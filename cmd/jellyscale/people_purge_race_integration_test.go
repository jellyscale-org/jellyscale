//go:build integration

package main_test

import (
	"context"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A purge judges a playback as it deletes it, not before: a playback that turns
// live while the purge waits to delete it refuses the purge like any live one,
// and nothing of the person is deleted, not even their playbacks that were not
// live. The check holds a silent playback and makes it live while the purge
// waits, as a replica that predates the rule that no report revives a playback
// could.
func TestOperatorPurgeRefusesAPlaybackThatTurnsLiveWhileItWaitsToDeleteIt(t *testing.T) {
	ctx := context.Background()
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	removedPeopleFixture(t, pool)
	before := keptOf(t, pool, guestID)
	silent := "e1000000-0000-4000-8000-000000000002"

	conn := servertest.Connect(t, database.Name)
	defer conn.Close(ctx)
	holding, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holding.Rollback(ctx) //nolint:errcheck // Rolls back only a transaction that did not commit.
	if _, err := holding.Exec(ctx, `SELECT 1 FROM playbacks WHERE id = $1::uuid FOR UPDATE`, silent); err != nil {
		t.Fatal(err)
	}

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	purge := servertest.Start(t, env, "people", "purge", "--config", config, "--profile", guestID)
	servertest.WaitUntil(t, "purge waiting for the playback the check holds", func() bool {
		return deployRow(t, pool, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%DELETE FROM playbacks%'`) == "1"
	})
	// The clock's time now, not the transaction's: it began before the purge did.
	if _, err := holding.Exec(ctx, `UPDATE playbacks SET reported_at = clock_timestamp() WHERE id = $1::uuid`, silent); err != nil {
		t.Fatal(err)
	}
	if err := holding.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if code, out := purge.ExitCode(t), purge.Out().String(); code != 1 || out != livePlaying {
		t.Fatalf("the purge that found a playback live as it deleted it: exit %d, output %q; want exit 1 and %q", code, out, livePlaying)
	}
	wantKept(t, "after the purge that found a playback live as it deleted it", pool, guestID, before)
}
