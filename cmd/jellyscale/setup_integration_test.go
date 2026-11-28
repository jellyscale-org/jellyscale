//go:build integration

package main_test

import (
	"net/http"
	"strings"
	"testing"
)

// replicaCount is how many replicas start together: one holds the migration, the
// others wait for the lock it holds.
const replicaCount = 4

// A set-up stopped before the mark is made leaves the database as it was, and the
// next start finishes it. It is not mistaken for someone else's data.
func TestJS301StoppedSetUpIsFinishedByTheNextStart(t *testing.T) {
	db := newDatabase(t)
	cfg := configFile(t, settings(t, db, "127.0.0.1:0"))
	env := serverEnv(db.password)

	remove := failMarkCreation(t, db.name)
	stopped := start(t, env, "api", "--config", cfg)
	if code := stopped.exitCode(t); code == 0 {
		t.Errorf("a set-up stopped in its migration exited 0")
	}
	if out := stopped.out.String(); !strings.Contains(out, refusedLine) || !strings.Contains(out, "while migrating the database") {
		t.Errorf("the output does not say the migration stopped:\n%s", out)
	}
	if strings.Contains(stopped.out.String(), "js301:") {
		t.Errorf("the output shows Postgres's own error text:\n%s", stopped.out.String())
	}
	if got := tablesIn(t, db.name); len(got) != 0 {
		t.Errorf("the stopped migration left tables %v; it must leave the database as it was", got)
	}

	remove()
	_, base := serve(t, env, cfg)
	if res := get(t, base, "/api"); res.status != http.StatusOK {
		t.Errorf("GET /api after the next start: status %d, want 200: %s", res.status, res.body)
	}
}

// A database jellyscale cannot run on is refused, and kept as it is: its data is
// not touched and no mark is made.
func TestJS301ADatabaseItCannotRunOnIsRefusedAndKeptAsItIs(t *testing.T) {
	t.Run("one holding tables jellyscale did not set up", func(t *testing.T) {
		db := newDatabase(t)
		runSQL(t, db.name, "CREATE TABLE someone_elses (id integer); INSERT INTO someone_elses VALUES (1)")
		refusedAt(t, db, "holds data jellyscale did not set up")
		if got := countRows(t, db.name, "SELECT count(*) FROM someone_elses"); got != 1 {
			t.Errorf("someone_elses holds %d rows, want the 1 it had", got)
		}
		if markExists(t, db.name) {
			t.Errorf("a mark was made in a database jellyscale did not set up")
		}
	})
	t.Run("a database a newer release migrated starts here", func(t *testing.T) {
		db := newDatabase(t)
		migrateOnce(t, db)
		runSQL(t, db.name, "UPDATE jellyscale_schema SET revision = 1000000")
		_, base := serve(t, serverEnv(db.password), configFile(t, settings(t, db, "127.0.0.1:0")))
		if res := get(t, base, "/api"); res.status != http.StatusOK {
			t.Errorf("GET /api: status %d, want 200: %s", res.status, res.body)
		}
	})
	t.Run("a database whose mark asks for a newer release is refused and kept as it is", func(t *testing.T) {
		db := newDatabase(t)
		migrateOnce(t, db)
		runSQL(t, db.name, "UPDATE jellyscale_schema SET minimum_revision = 1000000")
		revision, minimum := mark(t, db.name)
		refusedAt(t, db, "needs schema revision 1000000 or newer")
		if gotRevision, gotMinimum := mark(t, db.name); gotRevision != revision || gotMinimum != minimum {
			t.Errorf("the mark changed from revision %d, minimum %d to %d, %d", revision, minimum, gotRevision, gotMinimum)
		}
	})
}

// migrateOnce starts a server on db until it is ready, then stops it: the database
// now holds a finished set-up, as a release that ran before would have left it.
func migrateOnce(t *testing.T, db testDatabase) {
	t.Helper()
	p, _ := startServing(t, db)
	p.terminate()
	p.exitCode(t)
}

// refusedAt starts the server on db and checks that it refuses to start, and names
// each fragment of its message.
func refusedAt(t *testing.T, db testDatabase, fragments ...string) {
	t.Helper()
	p := start(t, serverEnv(db.password), "api", "--config", configFile(t, settings(t, db, "127.0.0.1:0")))
	if code := p.exitCode(t); code == 0 {
		t.Fatalf("the server started on database %s", db.name)
	}
	out := p.out.String()
	if !strings.Contains(out, refusedLine) {
		t.Errorf("the output does not say it did not start:\n%s", out)
	}
	for _, fragment := range fragments {
		if !strings.Contains(out, fragment) {
			t.Errorf("the output does not name %q:\n%s", fragment, out)
		}
	}
	if strings.Contains(out, readyLine) {
		t.Errorf("the server reported ready:\n%s", out)
	}
}

// Replicas started together on an empty database all come up and agree. The first
// holds the migration, so the others find the lock taken and wait. Until the release
// every one of them is refused as starting up. The release lets them go at once.
func TestJS301ReplicasStartedTogetherAllComeUpAndAgree(t *testing.T) {
	db := newDatabase(t)
	release := holdMarkCreation(t, db.name)
	cfg := configFile(t, settings(t, db, "127.0.0.1:0"))
	env := serverEnv(db.password)

	first := start(t, env, "api", "--config", cfg)
	bases := []string{"http://" + first.await(t, "the listening line", listenedLine)[1]}
	waitUntil(t, "the first replica waiting inside its migration", func() bool {
		return waitingOnAdvisory(t, db.name) > 0
	})
	replicas := []*process{first}
	for range replicaCount - 1 {
		replica := start(t, env, "api", "--config", cfg)
		replicas = append(replicas, replica)
		bases = append(bases, "http://"+replica.await(t, "the listening line", listenedLine)[1])
		replica.await(t, "the line saying it waits for the migration lock", text(waitingLine))
	}
	for _, base := range bases {
		assertStartingUp(t, base)
	}

	release()
	for _, replica := range replicas {
		replica.await(t, "the ready line", text(readyLine))
	}

	identityAnswer := get(t, bases[0], "/api")
	contractAnswer := get(t, bases[0], "/api/v1/contract")
	for _, base := range bases {
		sameAnswer(t, base+"/api", get(t, base, "/api"), identityAnswer)
		sameAnswer(t, base+"/api/v1/contract", get(t, base, "/api/v1/contract"), contractAnswer)
	}
	if got := markRows(t, db.name); got != 1 {
		t.Errorf("the database holds %d marks, want 1", got)
	}
	for _, replica := range replicas {
		if out := replica.out.String(); strings.Contains(out, refusedLine) {
			t.Errorf("a replica did not start:\n%s", out)
		}
	}
}

// assertStartingUp checks that a replica not yet ready refuses identity and the
// contract as unavailable, with the action to retry.
func assertStartingUp(t *testing.T, base string) {
	t.Helper()
	for _, path := range []string{"/api", "/api/v1/contract"} {
		res := get(t, base, path)
		doc := res.document(t)
		if res.status != http.StatusServiceUnavailable || doc["reason"] != "unavailable" || doc["action"] != "retry" {
			t.Errorf("GET %s before ready: status %d, answer %v; want 503, reason unavailable, action retry", path, res.status, doc)
		}
	}
}
