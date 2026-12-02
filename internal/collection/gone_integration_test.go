//go:build integration

package collection_test

// What a check does with a film that is no longer there: only a scan can say
// whether it moved or went, so one is queued, and it confirms nothing gone.

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

const waitingMissingScans = "SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'missing'"

// goneLine is the report's line for a film a check found no longer there.
func goneLine(key string) string {
	return "(?m)^" + regexp.QuoteMeta(key+" in location films is no longer there: a scan is queued. It confirms nothing gone.") + "$"
}

// retriedAgainTwice has every unchecked copy checked twice more.
func (deploy *rig) retriedAgainTwice(copies int) {
	deploy.t.Helper()
	for range 2 {
		attempts := deploy.number("SELECT min(attempts) FROM media_sources WHERE checked_token IS NULL")
		deploy.exec("UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
		deploy.awaitNumber("another attempt at every copy", copies, `SELECT count(*) FROM media_sources
			WHERE checked_token IS NULL AND attempts > $1 AND (lease_expires_at IS NULL OR lease_expires_at < now())
				AND retry_at > now()`, attempts)
	}
}

func TestManyFilmsVanishingAtOnceQueueOneScanThatConfirmsNothingGone(t *testing.T) {
	const films = 12
	deploy := newRig(t)
	deploy.disk("films")
	var keys []string
	for film := range films {
		keys = append(keys, fmt.Sprintf("Vanishing %c (2001).mkv", 'A'+film))
		deploy.put("films", keys[film], content(keys[film], 4096))
	}
	worker := deploy.startOn()
	deploy.awaitNumber("every film checked", films, "SELECT count(*) FROM checked_sources WHERE reading_state = 'failed'")
	release := deploy.holdScans()
	for _, key := range keys {
		deploy.remove("films", key)
	}
	deploy.exec("UPDATE media_sources SET checked_token = NULL, changes = changes + 1, attempts = 0, retry_at = NULL")

	deploy.awaitNumber("every loss recorded", films, "SELECT count(*) FROM media_sources WHERE missing")
	if deploy.number(waitingMissingScans+" AND cardinality(gone) = 0") != 1 {
		t.Error("want one scan waiting, which confirms nothing gone, beside the running one")
	}
	for _, key := range keys {
		deploy.reportSays(goneLine(key))
	}
	// The same sightings queue nothing more, however often they are tried.
	deploy.exec("DELETE FROM scans WHERE state = 'waiting'")
	deploy.retriedAgainTwice(films)
	if queued := deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting'"); queued != 0 {
		t.Errorf("trying the same checks again queued %d more scans; want none", queued)
	}

	deploy.exec("INSERT INTO scans (trigger) VALUES ('missing')")
	release()
	worker.Await(t, "the line saying why the scan started", servertest.Text("started: after a check found a file no longer there."))
	deploy.awaitNumber("the scan's end", 0, "SELECT count(*) FROM scans WHERE state <> 'finished' AND state <> 'stopped'")
	// A location that lost everything has its films held, not confirmed gone.
	if held := deploy.number("SELECT count(*) FROM media_sources WHERE state = 'held'"); held != films {
		t.Errorf("%d films are held after the scan; want all %d", held, films)
	}
}

func TestAFilmFoundAgainThatVanishesAgainQueuesAnotherScan(t *testing.T) {
	deploy, _, _, _ := replacedUnseen(t)
	const key = "Unseen (2001).mkv"
	if code, out := deploy.request("films"); code != 0 {
		t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	// The confirmation waiting is the operator's own.
	film := smallFilm(t, ".mkv", "yellow")
	deploy.remove("films", key)
	deploy.uncheck("media_sources")
	deploy.awaitNumber("the loss", 1, "SELECT count(*) FROM media_sources WHERE missing")
	if deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'request' AND gone = '{films}'") != 1 {
		t.Error("the operator's waiting scan lost its confirmation or its trigger")
	}
	deploy.exec("DELETE FROM scans WHERE state = 'waiting'")

	// A check that finds a file there, here another one, ends the sighting.
	deploy.put("films", key, film)
	deploy.exec("UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
	deploy.awaitNumber("the file found again", 0, "SELECT count(*) FROM media_sources WHERE missing")
	deploy.exec("DELETE FROM scans WHERE state = 'waiting'")
	deploy.remove("films", key)
	deploy.exec("UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
	deploy.awaitNumber("a scan for the second loss", 1, waitingMissingScans)
}

func TestAStoreFaultInACheckOfAFilmQueuesNoScan(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	const key = "Guarded (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	deploy.startOn()
	deploy.awaitRead("films", key)
	deploy.holdScans()
	if err := os.Chmod(films.folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(films.folder, 0o755) })
	deploy.uncheck("media_sources")
	deploy.attemptEnded("media_sources", 1)
	deploy.retriedAgainTwice(1)
	deploy.noScanWaits()
	if deploy.number("SELECT count(*) FROM media_sources WHERE missing") != 0 {
		t.Error("a refusing store was taken for a file no longer there")
	}
}

// The film goes while its first read has a tool at work on it.
func TestAFilmThatVanishesPartWayThroughItsFirstReadIsNotCountedAgainstIt(t *testing.T) {
	setting, started, letGo := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	const key = "Leaving (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	eventually(t, "reading probe", func() (bool, string) { return started() != "", "none" })
	deploy.holdScans()
	deploy.remove("films", key)
	letGo()

	deploy.awaitNumber("a queued scan", 1, waitingMissingScans)
	deploy.reportSays(goneLine(key))
	if counted := deploy.number("SELECT max(attempts) FROM readings"); counted != 0 {
		t.Errorf("the read of a film that vanished counted %d attempts against it; want none", counted)
	}
	if deploy.number("SELECT count(*) FROM readings WHERE state <> 'waiting' OR reason IS NOT NULL") != 0 {
		t.Error("something was recorded against the film")
	}
}
