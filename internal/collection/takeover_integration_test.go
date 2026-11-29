//go:build integration

package collection_test

import (
	"context"
	"regexp"
	"syscall"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// leaseBound bounds a wait for a lease to lapse, and for a takeover that waits for
// it: ten times the 30-second lease.
const leaseBound = 5 * time.Minute

// takeoverLine is the worker's line for a scan another worker took over.
var takeoverLine = regexp.MustCompile(`(?m)^Scan \S+ taken over after its worker stopped\.$`)

// The advisory locks the triggers below wait for. Only these checks take them.
const (
	holdInsertKey = 730303
	holdCommitKey = 730304
)

// holdInsertSQL makes an insert of a file row wait once the table holds 600 rows.
// The scan's second batch of a thousand films is then inside its transaction, with
// the batch's scan row lock taken and its first hundred rows uncommitted.
const holdInsertSQL = `
CREATE FUNCTION hold_batch_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT count(*) FROM media_sources) >= 600 THEN
    PERFORM pg_advisory_lock(730303);
    PERFORM pg_advisory_unlock(730303);
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER hold_batch_insert BEFORE INSERT ON media_sources FOR EACH ROW EXECUTE FUNCTION hold_batch_insert();`

const dropHoldInsertSQL = `
DROP TRIGGER IF EXISTS hold_batch_insert ON media_sources;
DROP FUNCTION IF EXISTS hold_batch_insert();`

// holdCommitSQL makes the commit of the first batch wait. A deferred trigger runs at
// commit, while the batch's scan row lock is still held and the table holds exactly
// the first batch's 500 rows.
const holdCommitSQL = `
CREATE FUNCTION hold_batch_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT count(*) FROM media_sources) = 500 THEN
    PERFORM pg_advisory_lock(730304);
    PERFORM pg_advisory_unlock(730304);
  END IF;
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER hold_batch_commit AFTER INSERT ON media_sources
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION hold_batch_commit();`

const dropHoldCommitSQL = `
DROP TRIGGER IF EXISTS hold_batch_commit ON media_sources;
DROP FUNCTION IF EXISTS hold_batch_commit();`

// addTrigger makes what create adds on the database, and removes it with drop when the check ends.
func addTrigger(t *testing.T, database, create, drop string) {
	t.Helper()
	t.Cleanup(func() { servertest.RunSQL(t, database, drop) })
	servertest.RunSQL(t, database, create)
}

// holdAdvisory takes an advisory lock that a trigger waits for, until the returned release runs.
func holdAdvisory(t *testing.T, database string, key int64) (release func()) {
	t.Helper()
	holder := servertest.Connect(t, database)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_lock($1)", key); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", key); err != nil {
			t.Fatal(err)
		}
	}
}

// awaitLine waits, within bound, until the worker's output matches pattern.
func awaitLine(t *testing.T, process *servertest.Process, pattern *regexp.Regexp, bound time.Duration) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !pattern.MatchString(process.Out().String()) {
		if time.Now().After(deadline) {
			t.Fatalf("no line matching %s within %v; the worker's output:\n%s", pattern, bound, process.Out().String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// putFilmSet puts count films, named prefix 0001 to prefix count, into the location called name.
func putFilmSet(deploy *rig, name, prefix string, count int) {
	for index := 1; index <= count; index++ {
		key := filmKey(prefix, index)
		deploy.put(name, key, content(key, 2048))
	}
}

// assertEveryFileOnce checks that count films are listed, and each has one present row.
func assertEveryFileOnce(t *testing.T, deploy *rig, count int) {
	t.Helper()
	present := filesIn(deploy, "present")
	if len(present) != count {
		t.Errorf("%d present rows; want %d", len(present), count)
	}
	seen := map[string]bool{}
	for _, file := range present {
		if seen[file.Key] {
			t.Errorf("two present rows for %s", file.Key)
		}
		seen[file.Key] = true
	}
	films := 0
	for _, row := range listed(deploy.titles()) {
		if row.Kind == "film" {
			films++
		}
	}
	if films != count {
		t.Errorf("%d films listed; want %d", films, count)
	}
}

// TestAKilledWorkersBatchIsRolledBackAndAnotherTakesTheScanAfterItsLease stops a
// worker inside its second batch, with that batch's first rows uncommitted, and
// kills it. The batch rolls back, and another worker takes the scan over once the
// lease has really lapsed (thirty seconds), so every film is listed once.
func TestAKilledWorkersBatchIsRolledBackAndAnotherTakesTheScanAfterItsLease(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	putFilmSet(deploy, "films", "Tk", 1000)
	deploy.migrate()
	database := deploy.db.Name
	addTrigger(t, database, holdInsertSQL, dropHoldInsertSQL)
	release := holdAdvisory(t, database, holdInsertKey)
	first := deploy.worker()
	servertest.WaitUntil(t, "the first worker held inside its second batch", func() bool {
		return servertest.WaitingOnAdvisory(t, database) == 1
	})
	first.Kill()
	release()

	second := deploy.worker()
	awaitLine(t, second, takeoverLine, leaseBound)
	deploy.awaitFinished(second, 1)
	assertEveryFileOnce(t, deploy, 1000)
}

// TestAStalledWorkerPastItsLeaseCommitsNothingOnceAnotherHasTheScan stops a worker
// with its first batch's commit held, so its lease lapses while it is stopped. A
// second worker takes the scan over and finishes it, then is killed. The first,
// resumed, is asked for a scan that it must finish itself. The table then holds
// one row per film and no more, in whatever state the rows are.
func TestAStalledWorkerPastItsLeaseCommitsNothingOnceAnotherHasTheScan(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	putFilmSet(deploy, "films", "Tk", 1000)
	deploy.migrate()
	database := deploy.db.Name
	addTrigger(t, database, holdCommitSQL, dropHoldCommitSQL)
	release := holdAdvisory(t, database, holdCommitKey)
	first := deploy.worker()
	servertest.WaitUntil(t, "the first worker held at the commit of its first batch", func() bool {
		return servertest.WaitingOnAdvisory(t, database) == 1
	})
	if err := first.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	second := deploy.worker()
	release()
	awaitLine(t, second, takeoverLine, leaseBound)
	deploy.awaitFinished(second, 1)
	second.Kill()
	if err := first.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	deploy.scan(first)
	assertEveryFileOnce(t, deploy, 1000)
	if rows := servertest.CountRows(t, database, "SELECT count(*) FROM media_sources"); rows != 1000 {
		t.Errorf("%d file rows in any state; want 1000", rows)
	}
}
