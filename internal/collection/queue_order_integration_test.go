//go:build integration

package collection_test

// What the queue takes next, and what a reader that was away may still write.

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// letOne lets the one held probe with this process go.
func (hold probeHold) letOne(tool string) { hold.touch(".go." + tool) }

func (hold probeHold) held() []string {
	body, _ := os.ReadFile(hold.log)
	return strings.Fields(string(body))
}

func TestANewFilmIsReadBeforeAnyIsReadAgain(t *testing.T) {
	// Only the first probe of each read is held, so that one let go ends its read.
	setting, log := ffprobeStandIn(t, `case "$*" in *-show_format*) if [ -e "$log.hold" ]; then echo $$ >>"$log"
		while [ ! -e "$log.go" ] && [ ! -e "$log.go.$$" ]; do sleep 0.05; done; fi;; esac; exec "$real" "$@"`)
	held := heldRuns(t, log)
	deploy := newRig(t)
	deploy.disk("films")
	const known = "Known (2001).mkv"
	deploy.put("films", known, smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	reading := deploy.awaitRead("films", known)

	held.start()
	deploy.put("films", "Slow One (2001).mkv", smallFilm(t, ".mkv", "blue"))
	deploy.put("films", "Slow Two (2001).mkv", smallFilm(t, ".mkv", "green"))
	deploy.scan(worker)
	held.await(2)
	// While both readers are busy, a film is due to be read again and a new one
	// arrives.
	deploy.asOlderReader(reading.ID)
	deploy.put("films", "Newest (2001).mkv", smallFilm(t, ".mkv", "white"))
	deploy.scan(worker)

	held.letOne(held.held()[0])
	held.await(3)
	if leased := deploy.number(`SELECT count(*) FROM readings r JOIN media_sources m ON m.id = r.media_source_id
		WHERE m.store_key = 'Newest (2001).mkv' AND r.worker IS NOT NULL`); leased != 1 {
		t.Error("the reader that came free did not take the new film")
	}
	if deploy.number("SELECT count(*) FROM readings WHERE id::text = $1 AND worker IS NULL AND attempts = 0", reading.ID) != 1 {
		t.Error("a film was read again while a new one waited")
	}
}

// While every film, and a subtitle beside one, is due to be read again and the
// rereads hold every reader, a film added to storage is read by the first reader
// that comes free, and no other reread starts before it, of a film or of a file
// beside one.
func TestWhileFilmsAreReadAgainANewFilmIsReadBeforeAnyFurtherReread(t *testing.T) {
	setting, log := ffprobeStandIn(t, `case "$*" in *-show_format*) if [ -e "$log.hold" ]; then echo $$ >>"$log"
		while [ ! -e "$log.go" ] && [ ! -e "$log.go.$$" ]; do sleep 0.05; done; fi;; esac; exec "$real" "$@"`)
	held := heldRuns(t, log)
	deploy := newRig(t)
	deploy.disk("films")
	worker := deploy.startOn(setting)
	colors := []string{"red", "blue", "green", "yellow", "purple", "orange"}
	for number, color := range colors {
		deploy.put("films", fmt.Sprintf("Known %d (2001).mkv", number), smallFilm(t, ".mkv", color))
	}
	deploy.put("films", "Known 0 (2001).en.srt", []byte("1\n00:00:00,100 --> 00:00:01,500\nbeside\n"))
	deploy.scan(worker)
	for number := range colors {
		deploy.awaitRead("films", fmt.Sprintf("Known %d (2001).mkv", number))
	}
	const besideRead = "SELECT count(*) FROM readings WHERE kind <> 'video' AND state = 'read' AND attempts = 0 AND worker IS NULL AND reader = $1"
	current := deploy.number("SELECT max(reader) FROM readings")
	deploy.awaitNumber("the subtitle beside a film read", 1,
		"SELECT count(*) FROM readings WHERE kind <> 'video' AND state = 'read' AND worker IS NULL AND reader = $1", current)

	held.start()
	deploy.exec("UPDATE readings SET reader = reader - 1, attempts = 0, retry_at = NULL")
	held.await(2)
	const newest = "Newest (2001).mkv"
	deploy.put("films", newest, smallFilm(t, ".mkv", "white"))
	deploy.scan(worker)

	held.letOne(held.held()[0])
	held.await(3)
	if leased := deploy.number(`SELECT count(*) FROM readings r JOIN media_sources m ON m.id = r.media_source_id
		WHERE m.store_key = $1 AND r.worker IS NOT NULL`, newest); leased != 1 {
		t.Error("the reader that came free did not take the new film")
	}
	if begun := deploy.number(`SELECT count(*) FROM readings r JOIN media_sources m ON m.reading_id = r.id
		WHERE m.store_key LIKE 'Known %' AND r.attempts > 0`); begun != 2 {
		t.Errorf("%d films were read again or are being read again before the new film; want the 2 that held the readers", begun)
	}
	if deploy.number(besideRead, current-1) != 1 {
		t.Error("the subtitle beside a film was read again before the new film")
	}
	held.letOne(held.held()[2])
	deploy.awaitRead("films", newest)
}

// claimTurn is the advisory lock every claim of a check takes, so that claims
// take turns.
const claimTurn int64 = 0x6A735F636865636B

// A worker frozen between taking the claims' turn and committing must not keep
// every other worker from checking. Forced: the test has the turn until a claim
// of the first worker waits for it, stops that worker and lets the turn go.
func TestAWorkerFrozenInsideAClaimHoldsNoOtherWorkerUpAndTakesNothingWhenResumed(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	frozen := deploy.startOn()
	holder := servertest.Connect(t, deploy.db.Name)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	turn := func(statement string) {
		if _, err := holder.Exec(context.Background(), statement, claimTurn); err != nil {
			t.Fatal(err)
		}
	}
	turn("SELECT pg_advisory_lock($1)")
	const key = "Frozen (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	deploy.scan(frozen)
	eventually(t, "a claim of the first worker waiting for its turn", func() (bool, string) {
		waiting := deploy.number(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
		return waiting > 0, "no claim waiting"
	})
	if err := frozen.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = frozen.Signal(syscall.SIGCONT) })
	turn("SELECT pg_advisory_unlock($1)")

	other := deploy.workerWith()
	deploy.awaitRead("films", key)
	deploy.awaitReadersAtRest()
	other.Terminate()
	other.ExitCode(t)
	before := deploy.rowVersions()

	if err := frozen.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	frozen.Await(t, "the failed claim and its reason", regexp.MustCompile(
		`"level":"WARN","msg":"taking work on a film from the queue failed","error":"[^"]+`))
	const later = "Later (2002).mkv"
	deploy.put("films", later, smallFilm(t, ".mkv", "blue"))
	deploy.scan(frozen)
	deploy.awaitRead("films", later)
	for _, line := range strings.Split(before, ";") {
		if !strings.Contains(deploy.rowVersions(), line) {
			t.Errorf("the resumed worker wrote the film another had read: %s is gone", line)
		}
	}
}

// rowVersions is every reading and copy with the transaction that last wrote it.
func (deploy *rig) rowVersions() string {
	deploy.t.Helper()
	const written = `SELECT string_agg(line, ';' ORDER BY line) AS state FROM (
		SELECT 'reading ' || id::text || ' ' || xmin::text AS line FROM readings
		UNION ALL SELECT 'copy ' || id::text || ' ' || xmin::text FROM media_sources) AS lines`
	return rowsOf[struct {
		State string `db:"state"`
	}](deploy.t, deploy.db.Name, written)[0].State
}

func TestAReaderResumedAfterAnotherTookItsFilmWritesNothing(t *testing.T) {
	setting, started, letGo := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	const key = "Stalled (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	stalled := deploy.startOn(setting)
	tool := toolOf(t, started)
	if err := stalled.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stalled.Signal(syscall.SIGCONT) })
	deploy.exec("UPDATE readings SET lease_expires_at = now() - interval '1 second'")

	deploy.workerWith()
	eventually(t, "the film read by the second worker", func() (bool, string) {
		deploy.exec(`UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL AND worker IS NULL`)
		deploy.exec(`UPDATE readings SET retry_at = now() - interval '1 second' WHERE state <> 'read' AND worker IS NULL`)
		now, found := deploy.storedNow("films", key)
		return found && now.State == "read", now.State + " " + now.Reason
	})
	// The second worker counts the film's packets too, and writes its reading again.
	deploy.awaitNumber("the scans with nothing left to do", 0, busyScans)
	const written = `SELECT string_agg(line, ';' ORDER BY line) AS state FROM (
		SELECT 'reading ' || id::text || ' ' || xmin::text AS line FROM readings
		UNION ALL SELECT 'copy ' || id::text || ' ' || xmin::text FROM media_sources) AS lines`
	state := func() string {
		return rowsOf[struct {
			State string `db:"state"`
		}](t, deploy.db.Name, written)[0].State
	}
	before := state()
	letGo()
	if err := stalled.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	testenv.GoneWithin(t, readBound, tool)
	// A stopping worker ends only once each of its attempts has.
	stalled.Terminate()
	stalled.ExitCode(t)
	if after := state(); after != before {
		t.Errorf("the stalled reader wrote after another had taken over:\n%s\n%s", before, after)
	}
}
