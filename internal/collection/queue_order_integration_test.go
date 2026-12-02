//go:build integration

package collection_test

// What the queue takes next, and what a reader that was away may still write.

import (
	"os"
	"strings"
	"syscall"
	"testing"

	"jellyscale/internal/testenv"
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
