//go:build integration

package collection_test

// A copy of content that is being read for the first time is written by a scan
// while the reading commits. However the queue keeps what it knows of that
// content, the copy must still be taken by a check, and read by no more than
// the first copy was: a stale note of what is known never leaves a copy out.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The advisory lock the scan waits for at its commit.
const (
	holdClass  = 7001
	holdObject = 1
)

// holdCommitsOfShelf makes every transaction that writes a copy in location
// shelf wait, once everything else of it is done, until the returned release.
func (deploy *rig) holdCommitsOfShelf() (release func()) {
	deploy.t.Helper()
	ctx := context.Background()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, $2)", holdClass, holdObject); err != nil {
		deploy.t.Fatal(err)
	}
	deploy.t.Cleanup(func() { _ = conn.Close(ctx) })
	// Registered before the function it removes is made.
	deploy.t.Cleanup(func() { deploy.exec("DROP FUNCTION IF EXISTS hold_shelf_commit() CASCADE") })
	deploy.exec(`CREATE FUNCTION hold_shelf_commit() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN PERFORM pg_advisory_xact_lock(7001, 1); RETURN NULL; END'`)
	deploy.exec(`CREATE CONSTRAINT TRIGGER hold_shelf_commit AFTER INSERT ON media_sources
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.location = 'shelf') EXECUTE FUNCTION hold_shelf_commit()`)
	return func() {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1, $2)", holdClass, holdObject); err != nil {
			deploy.t.Error(err)
		}
	}
}

// readerWaitsForScan counts the sessions of the reader that a session of the
// scanner holds up.
const readerWaitsForScan = `SELECT count(*) FROM pg_stat_activity waiting
	WHERE waiting.application_name = 'racing-reader' AND waiting.datname = current_database()
	AND EXISTS (SELECT 1 FROM unnest(pg_blocking_pids(waiting.pid)) AS holder(pid)
		JOIN pg_stat_activity scanner ON scanner.pid = holder.pid AND scanner.application_name = 'racing-scanner')`

func TestACopyWrittenWhileItsContentIsFirstReadIsCheckedWithoutAFullRead(t *testing.T) {
	// Exclude background packet-count scans (ScanPeak, csv=p=1), which run once
	// per reading asynchronously on disk and are unrelated to full re-reads of
	// the second copy.
	pathSetting, log := ffprobeStandIn(t, `case " $* " in *"csv=p=1"*) ;; *) echo run >>"$log" ;; esac; exec "$real" "$@"`)
	runs := func() int {
		body, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(body), "run")
	}
	t.Setenv("PATH", strings.TrimPrefix(pathSetting, "PATH="))
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	server := startRacing(t, deploy, "films", "shelf")
	const key = "Twin (2001).mkv"
	film := smallFilm(t, ".mkv", "red")
	deploy.put("films", key, film)
	frozen := server.files.freeze(t, key)
	server.scans()
	awaitHeld(t, frozen)

	// The scan has written the second copy, which has no reading to be checked
	// against yet, but waits to commit: the first read ends meanwhile.
	release := deploy.holdCommitsOfShelf()
	deploy.put("shelf", key, film)
	finished := server.request()
	deploy.awaitNumber("the scan waiting to commit the second copy", 1, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'
		AND NOT granted AND classid = 7001 AND objid = 1 AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
	frozen.release()
	// The first read ends, or, in a queue that has the two wait for each other, it
	// waits for the scan's transaction. Either way its probes are done before the
	// scan is let go, so any probe after this belongs to the second copy.
	eventually(t, "the first read committed, or waiting for the scan", func() (bool, string) {
		committed := deploy.number("SELECT count(*) FROM readings WHERE state = 'read'") > 0
		return committed || deploy.number(readerWaitsForScan) > 0, "neither"
	})
	read := runs()
	release()
	finished()

	first := deploy.awaitRead("films", key)
	second := deploy.awaitRead("shelf", key)
	deploy.awaitReadersAtRest()
	if second.ID != first.ID || second.TrackList != first.TrackList {
		t.Errorf("the second copy is read by reading %s, tracks %s; want the first copy's, %s and %s", second.ID, second.TrackList, first.ID, first.TrackList)
	}
	if now := runs(); now != read {
		t.Errorf("%d more runs of ffprobe came after the first copy was read; want none for a copy of what it holds", now-read)
	}
}
