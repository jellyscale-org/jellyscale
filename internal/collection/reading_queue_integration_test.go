//go:build integration

package collection_test

// When a reading is tried again, and what an attempt that is cut short leaves.

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// makeEveryRetryDue sets the clock forward past every retry that is scheduled.
func (deploy *rig) makeEveryRetryDue() {
	deploy.t.Helper()
	deploy.exec("UPDATE readings SET retry_at = now() - interval '1 second' WHERE retry_at IS NOT NULL")
}

func TestAFileThatIsNotAVideoIsNotReadAgainUntilItChanges(t *testing.T) {
	// Each probe that ends in failure is noted, so a second read of the damaged
	// file shows even though it would end as the first did.
	setting, log := ffprobeStandIn(t, `"$real" "$@" 2>"$log.$$"; status=$?; cat "$log.$$" >&2
[ $status -eq 0 ] || echo refused >>"$log"; exit $status`)
	refusals := func() int { return strings.Count(string(fileBytes(t, log)), "refused") }
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "Damaged (2001).mkv", content("damaged", 200_000))
	worker := deploy.startOn(setting)
	deploy.expectFailed("Damaged (2001).mkv", "not-a-video")

	// A rename keeps the file's version, so it is not a reason to read it again.
	if err := os.Rename(filepath.Join(films.folder, "Damaged (2001).mkv"), filepath.Join(films.folder, "Renamed (2001).mkv")); err != nil {
		t.Fatal(err)
	}
	deploy.scan(worker)
	deploy.makeEveryRetryDue()
	// A reader takes this film only after any older one that is due.
	deploy.put("films", "After (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.scan(worker)
	deploy.awaitRead("films", "After (2001).mkv")
	deploy.awaitNumber("end of every read", 0, liveClaims)

	deploy.expectFailed("Renamed (2001).mkv", "not-a-video")
	if read := refusals(); read != 1 {
		t.Errorf("the damaged file was read %d times; want once, as it did not change", read)
	}
	if due := deploy.number("SELECT count(*) FROM readings WHERE reason = 'not-a-video' AND retry_at IS NOT NULL"); due != 0 {
		t.Error("the damaged file is due to be read again")
	}
}

// A reading probe that fails for no known reason, after the film's description
// was read, must not leave a film stored as having no keyframes.
func TestAReadThatFailsPartWayStoresNothingAndIsTriedAgain(t *testing.T) {
	working := filepath.Join(t.TempDir(), "working")
	setting, _ := ffprobeStandIn(t, `case "$*" in *packet=pts_time*) [ -e '`+working+`' ] || { echo "something unexpected" >&2; exit 1; };; esac; exec "$real" "$@"`)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Halfway (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	deploy.expectFailed("Halfway (2001).mkv", "read-failed")

	if err := os.WriteFile(working, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deploy.makeEveryRetryDue()
	var read stored
	eventually(t, "the film read once the fault cleared", func() (bool, string) {
		read, _ = deploy.storedNow("films", "Halfway (2001).mkv")
		return read.State == "read", read.State + " " + read.Reason
	})
	if len(read.Keyframes) == 0 {
		t.Error("the film was read without its keyframes")
	}
}

func toolOf(t *testing.T, started func() string) int {
	t.Helper()
	eventually(t, "reading probe", func() (bool, string) { return started() != "", "none" })
	tool, err := strconv.Atoi(strings.Fields(started())[0])
	if err != nil {
		t.Fatal(err)
	}
	return tool
}

func TestAReadCutOffByAStoppingWorkerIsNotCountedAndStaysDue(t *testing.T) {
	setting, started, _ := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Interrupted (2001).mkv", smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	toolOf(t, started)
	worker.Terminate()
	worker.ExitCode(t)

	left := deploy.number(`SELECT count(*) FROM readings WHERE state = 'waiting' AND attempts = 0
		AND worker IS NULL AND retry_at <= now() AND reason IS NULL`)
	if left != 1 {
		t.Error("the cut-off attempt was counted, or its reading was not left due")
	}
	deploy.workerWith()
	deploy.awaitRead("films", "Interrupted (2001).mkv")
}

func TestAReadWhoseWorkerDiedIsReportedAsFailedAndBacksOff(t *testing.T) {
	setting, started, _ := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Deadly (2001).mkv", smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	tool := toolOf(t, started)
	worker.Kill()
	testenv.GoneWithin(t, time.Minute, tool)
	deploy.exec("UPDATE readings SET lease_expires_at = now() - interval '1 second'")

	deploy.workerWith()
	deploy.reportSays(couldNot("Deadly (2001).mkv", readingFailed, triedAgain))
	if waits := deploy.number("SELECT count(*) FROM readings WHERE state = 'failed' AND attempts = 1 AND retry_at > now()"); waits != 1 {
		t.Error("the film that took its worker down was taken again without waiting")
	}
}

// A worker that can't renew its lease must stop reading before another worker
// may take the film.
func TestAReadWhoseLeaseCannotBeRenewedEndsBeforeTheLeaseLapses(t *testing.T) {
	setting, started, _ := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Cut off (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	tool := toolOf(t, started)
	t.Cleanup(func() {
		deploy.exec("DROP TRIGGER IF EXISTS refuse_renewal ON readings")
		deploy.exec("DROP FUNCTION IF EXISTS refuse_renewal")
	})
	deploy.exec(`CREATE FUNCTION refuse_renewal() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'renewal refused'; END $$`)
	deploy.exec(`CREATE TRIGGER refuse_renewal BEFORE UPDATE ON readings FOR EACH ROW
		WHEN (OLD.worker = NEW.worker AND OLD.attempts = NEW.attempts AND OLD.lease_expires_at < NEW.lease_expires_at)
		EXECUTE FUNCTION refuse_renewal()`)

	testenv.GoneWithin(t, 5*time.Minute, tool) // Only ends a wait that never comes.
	if live := deploy.number("SELECT count(*) FROM readings WHERE lease_expires_at > now()"); live != 1 {
		t.Error("the tool was still reading when the lease had lapsed")
	}
}

// crashingStore breaks while one film is read, as a defect in our own parsing
// would.
type crashingStore struct{ collection.Files }

func (films crashingStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	if strings.HasPrefix(key, "Crashing") {
		panic("synthetic crash")
	}
	return films.Files.ReadRange(ctx, key, from, length, version)
}

// readHere runs a reader in this process on the films a stopped worker listed.
func (deploy *rig) readHere(files collection.Files, disagree func() bool) {
	deploy.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	reader := &collection.Reader{
		Pool: deploy.pool("", ""), Worker: servertest.RandomHex(deploy.t, 8),
		Locations: []collection.Location{{Name: "films", Files: files}},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return disagree(), nil },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		reader.Run(ctx)
	}()
	deploy.t.Cleanup(func() {
		stop()
		<-done
	})
}

// onDisk is a disk location as a reader declares it.
func onDisk(films place) collection.Files { return store.NewPosix(films.folder) }

// listed has a worker list the films without reading any: its readers find no
// tool that ends.
func (deploy *rig) listedUnread() {
	deploy.t.Helper()
	setting, _, _ := heldProbe(deploy.t)
	worker := deploy.startOn(setting)
	worker.Terminate()
	worker.ExitCode(deploy.t)
}

func TestACrashWhileOneFilmIsReadFailsThatReadAndNotTheWorker(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "Crashing (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Sound (2001).mkv", smallFilm(t, ".mkv", "blue"))
	deploy.listedUnread()
	deploy.readHere(crashingStore{onDisk(films)}, func() bool { return false })
	deploy.expectFailed("Crashing (2001).mkv", "read-failed")
	deploy.awaitRead("films", "Sound (2001).mkv")
}

func TestNoFilmIsTakenToBeReadWhileWorkersDisagreeOnTheLocations(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "Waiting (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.listedUnread()
	var asked atomic.Int64
	var agreed atomic.Bool
	deploy.readHere(onDisk(films), func() bool {
		asked.Add(1)
		return !agreed.Load()
	})
	eventually(t, "two rounds of readers told of the disagreement", func() (bool, string) { return asked.Load() >= 4, "fewer" })
	if taken := deploy.number("SELECT count(*) FROM readings WHERE state <> 'waiting' OR worker IS NOT NULL OR attempts > 0"); taken != 0 {
		t.Error("a film was taken while the workers disagreed")
	}
	agreed.Store(true)
	deploy.awaitRead("films", "Waiting (2001).mkv")
}

func TestTheReportSaysWhatWasReadOnce(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Once (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn()
	deploy.awaitRead("films", "Once (2001).mkv")
	release := deploy.holdScans()
	defer release()
	deploy.exec("INSERT INTO scans (trigger, state) VALUES ('request', 'waiting')")
	report := strings.Join(deploy.report(), "\n")
	if scans := strings.Count(report, "Scan "); scans < 2 {
		t.Fatalf("the report showed %d scans; want at least two to prove reading totals are printed once:\n%s", scans, report)
	}
	if count := strings.Count(report, "Reading: "); count != 1 {
		t.Errorf("the report says what was read %d times; want once:\n%s", count, report)
	}
}

// longIndex is an MKV whose keyframe index lists count points.
func longIndex(t *testing.T, count int) []byte {
	t.Helper()
	body := smallFilm(t, ".mkv", "red")
	layout := layoutOf(t, body)
	// A cue point at time 0 on track 1, in ten bytes.
	point := []byte{0xBB, 0x88, 0xB3, 0x81, 0x00, 0xB7, 0x83, 0xF7, 0x81, 0x01}
	const cuesID = 0x1C53BB6B
	_, header, size := elementAt(body, layout.seekHead)
	var entries []byte
	for at := layout.seekHead + header; at < layout.seekHead+header+size; {
		_, entryHeader, entrySize := elementAt(body, at)
		entry := body[at : at+entryHeader+entrySize]
		if !strings.Contains(string(entry), "\x1c\x53\xbb\x6b") {
			entries = append(entries, entry...)
		}
		at += len(entry)
	}
	entries = append(entries, seekEntry(cuesID, len(body)-layout.start)...)
	seekHead := element(seekHeadID, entries)
	spare := layout.paddingEnd - layout.seekHead - len(seekHead)
	if spare < 9 {
		t.Fatalf("the fixture's padding has no room: %d bytes", spare)
	}
	out := append(body[:len(body):len(body)], element(cuesID, []byte(strings.Repeat(string(point), count)))...)
	copy(out[layout.seekHead:], append(seekHead, void(spare, "spare")...))
	binary.BigEndian.PutUint64(out[layout.start-8:], 1<<56|uint64(len(out)-layout.start))
	return out
}

func TestAKeyframeIndexPastTheLimitIsReportedAndTheRestOfTheFilmIsRead(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Indexed (2001).mkv", longIndex(t, 2_000_001))
	deploy.startOn()
	found := deploy.awaitRead("films", "Indexed (2001).mkv")
	if found.KeyframeState != "over-limit" || len(found.Keyframes) != 0 || len(found.tracks(t).Tracks) != 1 {
		t.Errorf("index %q with %d keyframes and tracks %s; want over-limit, none kept, and the film's one track",
			found.KeyframeState, len(found.Keyframes), found.TracksJSON)
	}
	deploy.reportSays(`Read Indexed \(2001\)\.mkv in location films, but its keyframe index passes jellyscale's limit on keyframes; this does not mean the file is damaged\. Devices that can't play the original may get a re-encoded picture\.`)
}
