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
	// Six more of the same refusal around the moment asked for: one failure,
	// repeated, grouped on one line however often a client retried.
	for minute := 55; minute <= 60; minute++ {
		servertest.RunSQL(t, database.Name, insert, "refused", titleID, versionID, "machines-busy",
			"every worker is busy", "add conversion capacity: another worker, or more cores for one", base.Add(time.Duration(minute)*time.Minute))
	}
	// Two films whose names the catalogue folds: accents and punctuation are
	// not part of how a title is found.
	servertest.RunSQL(t, database.Name, `INSERT INTO items (id, kind, name, year, name_key, created)
		VALUES ($1, 'film', 'Amélie', 2001, 'film|amelie|2001|', 2)`, "10000000-0000-4000-8000-000000000011")
	servertest.RunSQL(t, database.Name, insert, "refused", "10000000-0000-4000-8000-000000000011", versionID, "machines-busy",
		"every worker is busy", "add conversion capacity: another worker, or more cores for one", base.Add(30*time.Minute))
	servertest.RunSQL(t, database.Name, `INSERT INTO items (id, kind, name, year, name_key, created)
		VALUES ($1, 'film', 'Mission: Impossible', 1996, 'film|mission impossible|1996|', 3)`, "10000000-0000-4000-8000-000000000012")
	servertest.RunSQL(t, database.Name, insert, "ended", "10000000-0000-4000-8000-000000000012", versionID, "film-gone",
		"the film's file can no longer be found", "put the file back, or rescan", base.Add(45*time.Minute))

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
	// The repeated refusal is one grouped line (its nearest repetition is at
	// the moment asked for), and the ended failure is still there behind it.
	if refusedAt > endedAt {
		t.Errorf("the grouped refusal at the moment asked for is not nearest:\n%s", out)
	}
	for _, want := range []string{"Trace Tide", "2004", versionID, "ended", "refused", "play-again", "retry",
		"the film's file was replaced or touched", "every worker is busy", "\t7\t",
		base.Add(55 * time.Minute).UTC().Format(time.RFC3339), base.Add(150 * time.Minute).UTC().Format(time.RFC3339)} {
		if !strings.Contains(out, want) {
			t.Errorf("the trace is missing %q:\n%s", want, out)
		}
	}

	// Titles fold as the catalogue folds them.
	for query, shown := range map[string]string{"amelie": "Amélie", "Mission Impossible": "Mission: Impossible"} {
		code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", query, "--at", at)
		if code != 0 || !strings.Contains(out, shown) {
			t.Errorf("tracing %q exited %d without %q:\n%s", query, code, shown, out)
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

	// A moment older than retention itself has nothing retained at it, but the
	// film's later failures are still available and listed; a film with none
	// left just answers unavailable.
	oldMoment := time.Now().Add(-9 * 24 * time.Hour).UTC().Format(time.RFC3339)
	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "Trace Tide", "--at", oldMoment)
	if code != 0 || !strings.Contains(out, "nothing is retained at the moment asked for") ||
		!strings.Contains(out, "Later failures of \"Trace Tide\" are available from") ||
		!strings.Contains(out, "machines-busy") {
		t.Errorf("a moment outside retention exited %d without the later failures:\n%s", code, out)
	}
	servertest.RunSQL(t, database.Name, `INSERT INTO items (id, kind, name, year, name_key, created)
		VALUES ($1, 'film', 'Empty Tide', 2004, 'film|empty tide|2004|', 4)`, "10000000-0000-4000-8000-000000000014")
	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "Empty Tide", "--at", oldMoment)
	if code != 0 || !strings.Contains(out, "Unavailable:") || strings.Contains(out, "Later failures") {
		t.Errorf("a film with no later failures exited %d without unavailable:\n%s", code, out)
	}

	// A title that is itself a flag's name parses as the title.
	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "--at", "--at", at)
	if code != 0 || !strings.Contains(out, `playback of "--at"`) {
		t.Errorf("a title of --at exited %d:\n%s", code, out)
	}

	// The read-only command never migrates: against a database one revision
	// behind it refuses and leaves the revision where it was.
	servertest.RunSQL(t, database.Name, "UPDATE jellyscale_schema SET revision = 30")
	code, out = runCommand(t, env, "playback", "trace", "--config", config, "--title", "Trace Tide", "--at", at)
	if code == 0 || !strings.Contains(out, "not set up for this release") {
		t.Errorf("a trace against an older schema exited %d:\n%s", code, out)
	}
	if got := servertest.CountRows(t, database.Name, "SELECT revision FROM jellyscale_schema"); got != 30 {
		t.Errorf("the trace migrated the database to revision %d, want it left at 30", got)
	}
}
