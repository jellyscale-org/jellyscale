//go:build integration

package main_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

// The operator traces a viewer's failed playback by film name and approximate
// time: the nearest failures within retention come first, with the film,
// version, cause, moment and the viewer's next action. A film with no
// retained failure answers unavailable, and a moment that is not a time is
// refused.
func TestPlaybackTraceFindsFailuresByTitleAndApproximateTime(t *testing.T) {
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User, Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	titleID := "10000000-0000-4000-8000-000000000007"
	versionID := "10000000-0000-4000-8000-000000000009"
	servertest.RunSQL(t, database.Name, `INSERT INTO items (id, kind, name, year, name_key, created)
		VALUES ($1, 'film', 'Trace Tide', 2004, 'film|trace tide|2004|', 1)`, titleID)
	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	insert := `INSERT INTO playback_failures (kind, title_id, version_id, reason, cause, fix, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`
	servertest.RunSQL(t, database.Name, insert, "ended", titleID, versionID, "film-changed",
		"the film's file was replaced or touched", "", base.Add(50*time.Minute))
	servertest.RunSQL(t, database.Name, insert, "refused", titleID, versionID, "machines-busy",
		"every worker is busy", "add conversion capacity: another worker, or more cores for one", base.Add(150*time.Minute))

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	at := base.Add(time.Hour).Format(time.RFC3339)
	code, out := runCommand(t, env, "playback", "trace", "--config", config, "--title", "trace tide", "--at", at)
	if code != 0 {
		t.Fatalf("the trace exited %d:\n%s", code, out)
	}
	endedAt, refusedAt := strings.Index(out, "film-changed"), strings.Index(out, "machines-busy")
	if endedAt < 0 || refusedAt < 0 {
		t.Fatalf("the trace missed a failure:\n%s", out)
	}
	if endedAt > refusedAt {
		t.Errorf("the failure 10 minutes away is not nearest:\n%s", out)
	}
	for _, want := range []string{"Trace Tide", "2004", versionID, "ended", "refused", "play-again", "retry",
		"the film's file was replaced or touched", "every worker is busy"} {
		if !strings.Contains(out, want) {
			t.Errorf("the trace is missing %q:\n%s", want, out)
		}
	}

	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "No Such Film", "--at", at)
	if code != 0 || !strings.Contains(out, "Unavailable:") {
		t.Errorf("an unknown film exited %d without unavailable:\n%s", code, out)
	}
	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "Trace Tide", "--at", "ten past three")
	if code == 0 || !strings.Contains(out, "Not done:") {
		t.Errorf("a moment that is not a time exited %d:\n%s", code, out)
	}
}
