//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// replicaCount is how many replicas start together: one holds the migration, the
// others wait for the lock it holds.
const replicaCount = 4

// A set-up stopped before the mark is made leaves the database as it was, and the
// next start finishes it. It is not mistaken for someone else's data.
func TestJS301StoppedSetUpIsFinishedByTheNextStart(t *testing.T) {
	db := servertest.NewDatabase(t)
	cfg := servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0"))
	env := servertest.Env(db.Password)

	remove := servertest.FailMarkCreation(t, db.Name)
	stopped := servertest.Start(t, env, "api", "--config", cfg)
	if code := stopped.ExitCode(t); code == 0 {
		t.Errorf("a set-up stopped in its migration exited 0")
	}
	if out := stopped.Out().String(); !strings.Contains(out, servertest.RefusedLine) || !strings.Contains(out, "while migrating the database") {
		t.Errorf("the output does not say the migration stopped:\n%s", out)
	}
	if strings.Contains(stopped.Out().String(), "js301:") {
		t.Errorf("the output shows Postgres's own error text:\n%s", stopped.Out().String())
	}
	if got := servertest.TablesIn(t, db.Name); len(got) != 0 {
		t.Errorf("the stopped migration left tables %v; it must leave the database as it was", got)
	}

	remove()
	_, base := servertest.Serve(t, env, cfg)
	if res := servertest.Get(t, base, "/api"); res.Status != http.StatusOK {
		t.Errorf("GET /api after the next start: status %d, want 200: %s", res.Status, res.Body)
	}
}

// A database jellyscale cannot run on is refused, and kept as it is: its data is
// not touched and no mark is made.
func TestJS301ADatabaseItCannotRunOnIsRefusedAndKeptAsItIs(t *testing.T) {
	t.Run("one holding tables jellyscale did not set up", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		servertest.RunSQL(t, db.Name, "CREATE TABLE someone_elses (id integer); INSERT INTO someone_elses VALUES (1)")
		refusedAt(t, db, "holds data jellyscale did not set up")
		if got := servertest.CountRows(t, db.Name, "SELECT count(*) FROM someone_elses"); got != 1 {
			t.Errorf("someone_elses holds %d rows, want the 1 it had", got)
		}
		if servertest.MarkExists(t, db.Name) {
			t.Errorf("a mark was made in a database jellyscale did not set up")
		}
	})
	t.Run("a database a newer release migrated starts here", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		migrateOnce(t, db)
		servertest.RunSQL(t, db.Name, "UPDATE jellyscale_schema SET revision = 1000000")
		_, base := servertest.Serve(t, servertest.Env(db.Password), servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
		if res := servertest.Get(t, base, "/api"); res.Status != http.StatusOK {
			t.Errorf("GET /api: status %d, want 200: %s", res.Status, res.Body)
		}
	})
	t.Run("a database whose mark asks for a newer release is refused and kept as it is", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		migrateOnce(t, db)
		servertest.RunSQL(t, db.Name, "UPDATE jellyscale_schema SET minimum_revision = 1000000")
		revision, minimum := servertest.Mark(t, db.Name)
		refusedAt(t, db, "needs schema revision 1000000 or newer")
		if gotRevision, gotMinimum := servertest.Mark(t, db.Name); gotRevision != revision || gotMinimum != minimum {
			t.Errorf("the mark changed from revision %d, minimum %d to %d, %d", revision, minimum, gotRevision, gotMinimum)
		}
	})
}

// migrateOnce starts a server on db until it is ready, then stops it: the database
// now holds a finished set-up, as a release that ran before would have left it.
func migrateOnce(t *testing.T, db servertest.Database) {
	t.Helper()
	p, _ := servertest.StartServing(t, db)
	p.Terminate()
	p.ExitCode(t)
}

// refusedAt starts the server on db and checks that it refuses to start, and names
// each fragment of its message.
func refusedAt(t *testing.T, db servertest.Database, fragments ...string) {
	t.Helper()
	p := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
	if code := p.ExitCode(t); code == 0 {
		t.Fatalf("the server started on database %s", db.Name)
	}
	out := p.Out().String()
	if !strings.Contains(out, servertest.RefusedLine) {
		t.Errorf("the output does not say it did not start:\n%s", out)
	}
	for _, fragment := range fragments {
		if !strings.Contains(out, fragment) {
			t.Errorf("the output does not name %q:\n%s", fragment, out)
		}
	}
	if strings.Contains(out, servertest.ReadyLine) {
		t.Errorf("the server reported ready:\n%s", out)
	}
}

// Replicas started together on an empty database all come up and agree. The first
// holds the migration, so the others find the lock taken and wait. Until the release
// every one of them is refused as starting up. The release lets them go at once.
func TestJS301ReplicasStartedTogetherAllComeUpAndAgree(t *testing.T) {
	db := servertest.NewDatabase(t)
	release := servertest.HoldMarkCreation(t, db.Name)
	cfg := servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0"))
	env := servertest.Env(db.Password)

	first := servertest.Start(t, env, "api", "--config", cfg)
	bases := []string{"http://" + first.Await(t, "the listening line", servertest.ListenedLine)[1]}
	servertest.WaitUntil(t, "the first replica waiting inside its migration", func() bool {
		return servertest.WaitingOnAdvisory(t, db.Name) > 0
	})
	replicas := []*servertest.Process{first}
	for range replicaCount - 1 {
		replica := servertest.Start(t, env, "api", "--config", cfg)
		replicas = append(replicas, replica)
		bases = append(bases, "http://"+replica.Await(t, "the listening line", servertest.ListenedLine)[1])
		replica.Await(t, "the line saying it waits for the migration lock", servertest.Text(servertest.WaitingLine))
	}
	for _, base := range bases {
		assertStartingUp(t, base)
	}

	release()
	for _, replica := range replicas {
		replica.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
	}

	identityAnswer := servertest.Get(t, bases[0], "/api")
	contractAnswer := servertest.Get(t, bases[0], "/api/v1/contract")
	for _, base := range bases {
		servertest.SameAnswer(t, base+"/api", servertest.Get(t, base, "/api"), identityAnswer)
		servertest.SameAnswer(t, base+"/api/v1/contract", servertest.Get(t, base, "/api/v1/contract"), contractAnswer)
	}
	if got := servertest.MarkRows(t, db.Name); got != 1 {
		t.Errorf("the database holds %d marks, want 1", got)
	}
	for _, replica := range replicas {
		if out := replica.Out().String(); strings.Contains(out, servertest.RefusedLine) {
			t.Errorf("a replica did not start:\n%s", out)
		}
	}
}

// assertStartingUp checks that a replica not yet ready refuses identity and the
// contract as unavailable, with the action to retry.
func assertStartingUp(t *testing.T, base string) {
	t.Helper()
	for _, path := range []string{"/api", "/api/v1/contract"} {
		res := servertest.Get(t, base, path)
		doc := res.Document(t)
		if res.Status != http.StatusServiceUnavailable || doc["reason"] != "unavailable" || doc["action"] != "retry" {
			t.Errorf("GET %s before ready: status %d, answer %v; want 503, reason unavailable, action retry", path, res.Status, doc)
		}
	}
}
