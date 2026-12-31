//go:build integration

package collection_test

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// tokens are the version token the row holds and the one the copy was checked
// at, "" for an unchecked copy.
func (deploy *rig) tokens(key string) (token, checked string) {
	deploy.t.Helper()
	for _, row := range rowsOf[struct {
		Token   string `db:"object_etag"`
		Checked string `db:"checked"`
	}](deploy.t, deploy.db.Name, `SELECT object_etag, COALESCE(checked_token, '') AS checked FROM media_sources
		WHERE store_key = '`+key+`' AND state = 'present'`) {
		return row.Token, row.Checked
	}
	return "", ""
}

// awaitCheckedAnew waits until the copy is checked at another token than before.
func (deploy *rig) awaitCheckedAnew(location, key, before string) stored {
	deploy.t.Helper()
	eventually(deploy.t, "check of "+key+" at a new token", func() (bool, string) {
		token, checked := deploy.tokens(key)
		return checked != "" && checked == token && checked != before, token + " checked " + checked
	})
	return deploy.awaitReading(location, key)
}

// restamp gives a file on disk another time and leaves its content.
func restamp(t *testing.T, folder, key string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(folder, key), later, later); err != nil {
		t.Fatal(err)
	}
}

const checkedStateSQL = `SELECT string_agg(line, ';' ORDER BY line) AS state FROM (
	SELECT 'reading ' || id::text || ' ' || xmin::text AS line FROM readings
	UNION ALL SELECT 'copy ' || id::text || ' ' || concat_ws(' ', reading_id, checked_token, changes, seen_token, scan_token, attempts, retry_at) FROM media_sources
	) AS lines`

func (deploy *rig) checkedState() string {
	deploy.t.Helper()
	return rowsOf[struct {
		State string `db:"state"`
	}](deploy.t, deploy.db.Name, checkedStateSQL)[0].State
}

func TestAnUnchangedFileIsNotReadAgainAndATouchedOneKeepsItsReading(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			setting, runs := countingFFprobe(t)
			deploy := newRig(t)
			films := deploy.disk("films")
			key := "Kept (2001)" + extension
			deploy.put("films", key, markedFilm(t, extension))
			worker := deploy.startOn(setting)
			first := deploy.awaitRead("films", key)
			// Wait for eager disk peak counting to settle before snapshotting
			// readings.xmin so an unchanged rescan is not blamed for it.
			deploy.awaitReadersAtRest()
			_, checked := deploy.tokens(key)
			read, before := runs(), deploy.checkedState()

			deploy.scan(worker)
			if after := deploy.checkedState(); after != before || runs() != read {
				t.Errorf("a rescan of an unchanged file ran ffprobe %d more times and changed:\n%s\n%s", runs()-read, before, after)
			}

			restamp(t, films.folder, key)
			deploy.scan(worker)
			again := deploy.awaitCheckedAnew("films", key, checked)
			if again.ID != first.ID || again.TrackList != first.TrackList || again.TrackList == "" {
				t.Errorf("after only the time changed: reading %s track list %q; want %s %q", again.ID, again.TrackList, first.ID, first.TrackList)
			}
			if runs() != read {
				t.Errorf("the touched file was read again: %d more ffprobe runs", runs()-read)
			}
		})
	}
}

func TestAReplacedFileGetsNewTrackIdentitiesAndReturningContentFindsItsOwn(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "Replaced (2001).mkv"
	original := smallFilm(t, ".mkv", "red")
	deploy.put("films", key, original)
	worker := deploy.startOn()
	first := deploy.awaitRead("films", key)
	_, checked := deploy.tokens(key)

	deploy.put("films", key, smallFilm(t, ".mkv", "blue", "-metadata:s:a:0", "language=fre"))
	deploy.scan(worker)
	second := deploy.awaitCheckedAnew("films", key, checked)
	if second.ID == first.ID || second.TrackList == first.TrackList {
		t.Errorf("the replaced film kept reading %s, track list %s", second.ID, second.TrackList)
	}
	if deploy.number("SELECT count(*) FROM readings WHERE id::text = $1 AND track_list_id::text = $2", first.ID, first.TrackList) != 1 {
		t.Error("the old reading was not kept")
	}
	_, checked = deploy.tokens(key)

	deploy.put("films", key, original)
	deploy.scan(worker)
	returned := deploy.awaitCheckedAnew("films", key, checked)
	if returned.ID != first.ID || returned.TrackList != first.TrackList {
		t.Errorf("the returned content got reading %s, track list %s; want its own %s %s", returned.ID, returned.TrackList, first.ID, first.TrackList)
	}
}

// editedInPlace is a film, and the same film with one language changed in its
// track header, at a place no block of the content identity samples.
func editedInPlace(t *testing.T) (original, edited []byte) {
	t.Helper()
	original = madeFilm(t, ".mkv", slices.Concat(picture("640x360", "4"), tone("4"), tone("4"), []string{
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-c:a", "aac",
		"-metadata:s:a:0", "title=" + strings.Repeat("t", 90_000), "-metadata:s:a:0", "language=eng",
		"-metadata:s:a:1", "language=fre"})...)
	const sampledBlock = 32 << 10
	at := sampledBlock + bytes.Index(original[sampledBlock:], []byte("fre"))
	if at < sampledBlock || at+3 >= len(original)/4 {
		t.Fatalf("the fixture has no language between the sampled blocks: at %d of %d bytes", at, len(original))
	}
	edited = bytes.Clone(original)
	copy(edited[at:], "ger")
	return original, edited
}

// Each edit keeps the size and the content identity, so only the description
// tells the two films apart.
func TestASameSizeEditTheContentIdentityMissesGetsNewTrackIdentities(t *testing.T) {
	languagesAre := func(want ...string) func(t *testing.T, found stored) {
		return func(t *testing.T, found stored) {
			if got := languages(found.tracks(t).ofType("audio")); !slices.Equal(got, want) {
				t.Errorf("languages after the edit %v; want %v", got, want)
			}
		}
	}
	renamed := func(t *testing.T, found stored) {
		if got := chapterWords(found.chapters(t)); len(got) == 0 || got[0] != `0 "Closing"` {
			t.Errorf("chapters after the edit %q; want the first named Closing", got)
		}
	}
	for _, each := range []struct {
		name, extension string
		made            func(t *testing.T) (original, edited []byte)
		after           func(t *testing.T, found stored)
	}{
		{"a language in an MKV track header", ".mkv", editedInPlace, languagesAre("deu", "eng")},
		// Everything reported stays the same, and two positions exchange what they hold.
		{"two subtitle track numbers swapped in an MKV", ".mkv", subtitleNumbersSwapped, func(*testing.T, stored) {}},
		{"a chapter behind a second SeekHead", ".mkv", chapterBehindSecondSeekHead, renamed},
		{"a language in an MP4 index at the end", ".mp4", mp4LanguageAtEnd, languagesAre("deu", "eng")},
		{"an MP4 chapter name in its text entry only", ".mp4", mp4ChapterTextRenamed, renamed},
	} {
		t.Run(each.name, func(t *testing.T) {
			original, edited := each.made(t)
			deploy := newRig(t)
			deploy.disk("films")
			key := "Edited (2001)" + each.extension
			deploy.put("films", key, original)
			worker := deploy.startOn()
			first := deploy.awaitRead("films", key)
			identity := deploy.files()[0].Identity
			_, checked := deploy.tokens(key)

			deploy.put("films", key, edited)
			deploy.scan(worker)
			second := deploy.awaitCheckedAnew("films", key, checked)
			if now := deploy.files()[0]; len(edited) != len(original) || identity == "" || now.Identity != identity {
				t.Fatalf("the fixture does not hold its premise: sizes %d and %d, content identity %q then %q", len(original), len(edited), identity, now.Identity)
			}
			if second.State != "read" {
				t.Fatalf("the edited film is %q (%q); want read", second.State, second.Reason)
			}
			each.after(t, second)
			if second.ID == first.ID || second.TrackList == first.TrackList {
				t.Errorf("the edited film kept reading %s, track list %s: an old track ID could name another track", second.ID, second.TrackList)
			}
		})
	}
}

func TestCopiesShareAReadingUnlessTheirDescriptionsDiffer(t *testing.T) {
	original, edited := editedInPlace(t)
	witnesses := map[string][]byte{"First witness (2001).mkv": smallFilm(t, ".mkv", "white"), "Second witness (2001).mkv": smallFilm(t, ".mkv", "black")}
	readAll := func(deploy *rig) {
		for key := range witnesses {
			deploy.awaitRead("films", key)
		}
	}
	alone, aloneRuns := countingFFprobe(t)
	single := newRig(t)
	single.disk("films")
	single.put("films", "Shared (2001).mkv", original)
	for key, body := range witnesses {
		single.put("films", key, body)
	}
	single.startOn(alone)
	single.awaitRead("films", "Shared (2001).mkv")
	readAll(single)
	single.awaitReadersAtRest()

	setting, started, letGo := heldProbe(t)
	runs := func() int { return len(strings.Fields(started())) }
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	deploy.put("films", "Shared (2001).mkv", original)
	deploy.put("shelf", "Shared (2001).mkv", original)
	worker := deploy.startOn(setting)
	eventually(t, "reading probe", func() (bool, string) { return runs() > 0, "none" })
	second := deploy.workerWith(setting)
	for key, body := range witnesses {
		deploy.put("films", key, body)
	}
	if code, out := deploy.request(); code != 0 {
		t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	// A worker reads two at once. So three probes held at once mean the second
	// worker was reading while the first held its probe of the shared film.
	eventually(t, "three held probes", func() (bool, string) { return runs() >= 3, started() })
	letGo()
	first := deploy.awaitRead("films", "Shared (2001).mkv")
	other := deploy.awaitRead("shelf", "Shared (2001).mkv")
	readAll(deploy)
	deploy.awaitReadersAtRest()
	if first.ID != other.ID || runs() != aloneRuns() {
		t.Errorf("two equal copies, two workers: readings %s and %s, %d ffprobe runs; want one reading, and %d runs as with one copy", first.ID, other.ID, runs(), aloneRuns())
	}
	deploy.awaitNumber("end of every scan", 0, "SELECT count(*) FROM scans WHERE state <> 'finished'")
	second.Kill() // So that the scan below is the first worker's to finish.

	deploy.put("shelf", "Shared (2001).mkv", edited)
	deploy.scan(worker)
	eventually(t, "a second reading for the edited copy", func() (bool, string) {
		split, found := deploy.storedNow("shelf", "Shared (2001).mkv")
		return found && split.Checked && split.State == "read" && split.ID != first.ID, split.ID
	})
	if kept := deploy.awaitRead("films", "Shared (2001).mkv"); kept.ID != first.ID {
		t.Errorf("the unchanged copy moved to reading %s", kept.ID)
	}
	if titles := listed(deploy.titles()); len(titles) != 3 {
		t.Errorf("the two versions and two witnesses are %d titles; want three", len(titles))
	}
	deploy.reportSays(`Shared \(2001\)\.mkv in location \w+ and Shared \(2001\)\.mkv in location \w+ have the same content but different descriptions: they are separate versions of one title\.`)
}

func TestAFileThatCannotBeFingerprintedIsReadAgainForEachVersion(t *testing.T) {
	setting, runs := countingFFprobe(t)
	deploy := newRig(t)
	films := deploy.disk("films")
	key := "Streamed (2001).ts"
	deploy.put("films", key, smallFilm(t, ".ts", "red"))
	worker := deploy.startOn(setting)
	first := deploy.awaitRead("films", key)
	_, checked := deploy.tokens(key)
	read := runs()

	restamp(t, films.folder, key)
	deploy.scan(worker)
	eventually(t, "a fresh reading", func() (bool, string) {
		again, found := deploy.storedNow("films", key)
		_, now := deploy.tokens(key)
		return found && now != checked && again.Checked && again.State == "read" && again.ID != first.ID && again.TrackList != first.TrackList, again.ID
	})
	if runs() <= read {
		t.Error("the new version was not read in full")
	}
	deploy.reportSays(`Streamed \(2001\)\.ts in location films can't be checked cheaply: it is read again in full whenever its version changes\.`)
}

func TestAReplacedFileWhoseIdentityCannotBeReadIsUncheckedAfterThatScan(t *testing.T) {
	deploy := newRig(t)
	films := deploy.disk("films")
	key := "Locked (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn()
	deploy.awaitRead("films", key)
	if deploy.number("SELECT count(*) FROM checked_sources") != 1 {
		t.Fatal("a read copy is not among the checked ones")
	}

	deploy.put("films", key, smallFilm(t, ".mkv", "blue", "-metadata", "title=longer"))
	path := filepath.Join(films.folder, key)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	deploy.scan(worker)
	if _, checked := deploy.tokens(key); checked != "" || deploy.number("SELECT count(*) FROM checked_sources") != 0 {
		t.Errorf("after the scan the replaced copy is still checked (%q): its old tracks are still in use", checked)
	}
}

// holdScans leaves a scan running for another worker, so that a queued scan
// waits and can be looked at. Checks go on.
func (deploy *rig) holdScans() (release func()) {
	deploy.t.Helper()
	deploy.exec(`INSERT INTO scans (trigger, state, worker, started_at, lease_expires_at)
		VALUES ('request', 'running', 'held', now(), now() + interval '1 hour')`)
	return func() { deploy.exec("DELETE FROM scans WHERE worker = 'held'") }
}

// uncheck is what a read of a film or side file that fails because the file
// changed does to its row.
func (deploy *rig) uncheck(table string) {
	deploy.t.Helper()
	deploy.exec("UPDATE " + table + " SET checked_token = NULL, changes = changes + 1, attempts = 0, retry_at = NULL")
}

// attemptEnded waits until the rows of table have had at least attempts, and none
// is still claimed.
func (deploy *rig) attemptEnded(table string, attempts int) {
	deploy.t.Helper()
	deploy.awaitNumber("ended attempt on "+table, 1, "SELECT (count(*) > 0)::int FROM "+table+
		" WHERE attempts >= $1 AND (lease_expires_at IS NULL OR lease_expires_at < now())", attempts)
}

const waitingCheckScans = "SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'check'"

// noScanWaits checks that nothing queued a scan.
func (deploy *rig) noScanWaits() {
	deploy.t.Helper()
	if queued := deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting'"); queued != 0 {
		deploy.t.Errorf("a store fault queued %d scans; want none", queued)
	}
}

// queuesNoMore removes the queued scan and has the check tried again twice: the
// same sighting queues nothing more.
func (deploy *rig) queuesNoMore(table string) {
	deploy.t.Helper()
	deploy.exec("DELETE FROM scans WHERE state = 'waiting'")
	for range 2 {
		attempts := deploy.number("SELECT max(attempts) FROM " + table)
		deploy.exec("UPDATE " + table + " SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL")
		deploy.attemptEnded(table, attempts+1)
	}
	if queued := deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting'"); queued != 0 {
		deploy.t.Errorf("trying the same check again queued %d more scans; want none", queued)
	}
}

// busyReaders counts what the readers still have to do or are doing.
// $1 is the test rig's disk locations (eligible for eager peak scans).
const busyReaders = `SELECT
	(SELECT count(*) FROM media_sources WHERE state = 'present'
		AND (checked_token IS DISTINCT FROM object_etag OR worker IS NOT NULL)) +
	(SELECT count(*) FROM readings WHERE state = 'waiting' OR worker IS NOT NULL) +
	(SELECT count(*) FROM peak_scans s JOIN readings r ON r.id = s.id
		WHERE (s.reason IS NULL OR s.reason = 'eager-retry') AND r.state = 'read' AND r.peak_exact = false) +
	(SELECT count(*) FROM readings r
		WHERE r.state = 'read' AND r.worker IS NULL AND r.peak_exact = false AND r.peak_bps IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM peak_scans s WHERE s.id = r.id)
			AND EXISTS (SELECT 1 FROM media_sources m WHERE m.reading_id = r.id AND m.location = ANY($1)
				AND m.state = 'present' AND NOT m.unchecked
				AND (m.retry_at IS NULL OR m.retry_at <= clock_timestamp())))`

// awaitReadersAtRest waits until the readers have nothing left to do. They work
// behind the scans, so until then they may still write rows, or find a file gone.
func (deploy *rig) awaitReadersAtRest() {
	deploy.t.Helper()
	var disk []string
	for name, placed := range deploy.places {
		if placed.folder != "" {
			disk = append(disk, name)
		}
	}
	deploy.awaitNumber("the readers with nothing left to do", 0, busyReaders, disk)
}

// replacedUnseen is a rig whose one film was replaced without a scan seeing it,
// with scans held back.
func replacedUnseen(t *testing.T) (deploy *rig, worker *servertest.Process, release func(), first stored) {
	t.Helper()
	deploy = newRig(t)
	deploy.disk("films")
	deploy.put("films", "Unseen (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Held (2001).mkv", content("held-film", 4096))
	deploy.put("films", "Stays (2001).mkv", content("stays-film", 4096))
	deploy.put("films", "Gone (2001).mkv", content("gone-film", 4096))
	worker = deploy.startOn()
	first = deploy.awaitRead("films", "Unseen (2001).mkv")
	deploy.awaitReadersAtRest()
	// Three of four are lost, so they are held until the operator says they are gone.
	deploy.remove("films", "Held (2001).mkv")
	deploy.remove("films", "Gone (2001).mkv")
	deploy.remove("films", "Stays (2001).mkv")
	deploy.scan(worker)
	release = deploy.holdScans()
	deploy.put("films", "Unseen (2001).mkv", smallFilm(t, ".mkv", "blue", "-metadata", "title=longer"))
	return deploy, worker, release, first
}

func TestACheckThatFindsAReplacedFileQueuesOneScanForWhatItSaw(t *testing.T) {
	deploy, worker, release, first := replacedUnseen(t)
	deploy.uncheck("media_sources")
	deploy.awaitNumber("queued scan", 1, waitingCheckScans)
	if _, checked := deploy.tokens("Unseen (2001).mkv"); checked != "" {
		t.Error("a replaced copy was checked before a scan matched it")
	}
	if deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting' AND cardinality(gone) = 0") != 1 {
		t.Error("the queued scan confirms files gone")
	}
	deploy.queuesNoMore("media_sources")

	deploy.put("films", "Unseen (2001).mkv", smallFilm(t, ".mkv", "green", "-metadata", "title=longer still"))
	deploy.uncheck("media_sources")
	deploy.awaitNumber("queued scan for the newly seen version", 1, waitingCheckScans)
	release()
	eventually(t, "the new content to be checked and read", func() (bool, string) {
		now, found := deploy.storedNow("films", "Unseen (2001).mkv")
		return found && now.Checked && now.State == "read" && now.ID != first.ID, now.ID + " " + now.State
	})
	worker.Await(t, "the line saying why the scan started", servertest.Text("started: after a check found a changed file."))
	if deploy.number("SELECT count(*) FROM media_sources WHERE state = 'held'") != 3 {
		t.Errorf("the scan a check queued changed what is held: %+v", deploy.files())
	}
}

func TestAScanQueuedByACheckLeavesAWaitingConfirmationAsItWas(t *testing.T) {
	deploy, _, _, _ := replacedUnseen(t)
	if code, out := deploy.request("films"); code != 0 {
		t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	deploy.uncheck("media_sources")
	deploy.awaitNumber("queued scan for the replaced file", 1,
		"SELECT count(*) FROM media_sources WHERE store_key = 'Unseen (2001).mkv' AND scan_token IS NOT NULL")
	if deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'request' AND gone = '{films}'") != 1 {
		t.Error("the operator's waiting scan lost its confirmation or its trigger")
	}
}

var sideCue = []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")

// withSideFiles is a rig with one read film and the files beside it, all
// checked, with scans held back.
func withSideFiles(t *testing.T, sides map[string][]byte) (deploy *rig, folder string, release func()) {
	t.Helper()
	deploy = newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "sides/Sided (2001).mkv", smallFilm(t, ".mkv", "red"))
	for name, body := range sides {
		deploy.put("films", "sides/"+name, body)
	}
	deploy.startOn()
	deploy.awaitRead("films", "sides/Sided (2001).mkv")
	deploy.sidesChecked(1)
	return deploy, films.folder, deploy.holdScans()
}

func (deploy *rig) sidesChecked(want int) {
	deploy.t.Helper()
	deploy.awaitNumber("checked side file", want, `SELECT count(*) FROM side_files s JOIN readings r ON r.id = s.reading_id
		WHERE s.checked_token IS NOT NULL AND r.state <> 'waiting'`)
}

func textSide() map[string][]byte { return map[string][]byte{"Sided (2001).en.srt": sideCue} }

func pairSide() map[string][]byte {
	index, pictures := testenv.VobSub(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	return map[string][]byte{"Sided (2001).idx": index, "Sided (2001).sub": pictures}
}

func TestAMissingFileBesideAFilmQueuesOneScan(t *testing.T) {
	removing := func(name string) func(deploy *rig) {
		return func(deploy *rig) { deploy.remove("films", "sides/"+name) }
	}
	for _, each := range []struct {
		name  string
		sides map[string][]byte
		lose  func(deploy *rig)
	}{
		{"removed", textSide(), removing("Sided (2001).en.srt")},
		{"moved", textSide(), func(deploy *rig) {
			deploy.rename("films", "sides/Sided (2001).en.srt", "sides/Sided (2001).fr.srt")
		}},
		{"the index of a pair", pairSide(), removing("Sided (2001).idx")},
		{"the pictures of a pair", pairSide(), removing("Sided (2001).sub")},
	} {
		t.Run(each.name, func(t *testing.T) {
			deploy, _, _ := withSideFiles(t, each.sides)
			each.lose(deploy)
			deploy.uncheck("side_files")
			deploy.awaitNumber("queued scan", 1, waitingCheckScans)
			if deploy.number("SELECT count(*) FROM scans WHERE state = 'waiting' AND cardinality(gone) = 0") != 1 {
				t.Error("the queued scan confirms files gone")
			}
			deploy.sidesChecked(0)
			if deploy.number("SELECT count(*) FROM checked_sources") != 1 {
				t.Error("the film stopped being checked for the sake of a file beside it")
			}
			deploy.queuesNoMore("side_files")
		})
	}
}

func TestAFileSeenAgainThatGoesAgainQueuesAnotherScan(t *testing.T) {
	deploy, folder, _ := withSideFiles(t, textSide())
	deploy.remove("films", "sides/Sided (2001).en.srt")
	deploy.uncheck("side_files")
	deploy.awaitNumber("queued scan", 1, waitingCheckScans)
	deploy.exec("DELETE FROM scans WHERE state = 'waiting'")

	deploy.put("films", "sides/Sided (2001).en.srt", sideCue)
	restamp(t, folder, "sides/Sided (2001).en.srt")
	deploy.exec("UPDATE side_files SET retry_at = NULL")
	deploy.sidesChecked(1)
	deploy.remove("films", "sides/Sided (2001).en.srt")
	deploy.uncheck("side_files")
	deploy.awaitNumber("queued scan for the second loss", 1, waitingCheckScans)
}

func TestAStoreFaultOnAFileBesideAFilmQueuesNoScanAndIsRetried(t *testing.T) {
	deploy, folder, _ := withSideFiles(t, textSide())
	sides := filepath.Join(folder, "sides")
	if err := os.Chmod(sides, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sides, 0o755) })
	deploy.uncheck("side_files")
	deploy.attemptEnded("side_files", 1)
	deploy.noScanWaits()
	deploy.queuesNoMore("side_files")

	if err := os.Chmod(sides, 0o755); err != nil {
		t.Fatal(err)
	}
	deploy.exec("UPDATE side_files SET retry_at = now() - interval '1 second'")
	deploy.sidesChecked(1)
}

func TestAnUncheckedFileBesideAFilmComesBackWithoutAScan(t *testing.T) {
	deploy, folder, _ := withSideFiles(t, textSide())
	trackList := func() string {
		return rowsOf[struct {
			List string `db:"list"`
		}](t, deploy.db.Name, "SELECT r.track_list_id::text AS list FROM side_files s JOIN readings r ON r.id = s.reading_id")[0].List
	}
	first := trackList()
	deploy.uncheck("side_files")
	deploy.sidesChecked(1)
	if same := trackList(); same != first {
		t.Errorf("an unchanged side file got track list %s; want %s", same, first)
	}

	deploy.put("films", "sides/Sided (2001).en.srt", append(slices.Clone(sideCue), '\n'))
	restamp(t, folder, "sides/Sided (2001).en.srt")
	deploy.uncheck("side_files")
	eventually(t, "new track identities for the changed side file", func() (bool, string) {
		checked := deploy.number("SELECT count(*) FROM side_files WHERE checked_token IS NOT NULL")
		now := trackList()
		return checked == 1 && now != first, now
	})
	if queued := deploy.number(waitingCheckScans); queued != 0 {
		t.Errorf("a side file that is there queued %d scans; want none", queued)
	}
}

// heldProbe is a worker's ffprobe that notes its process and waits to be let
// go, excluding background packet-count scans (ScanPeak, csv=p=1) that run
// asynchronously per Matroska reading on disk.
func heldProbe(t *testing.T) (setting string, started func() string, letGo func()) {
	t.Helper()
	setting, log := ffprobeStandIn(t, `case " $* " in *"csv=p=1"*) exec "$real" "$@" ;; esac; echo $$ >>"$log"; while [ ! -e "$log.go" ]; do sleep 0.05; done; exec "$real" "$@"`)
	started = func() string {
		body, _ := os.ReadFile(log)
		return strings.TrimSpace(string(body))
	}
	letGo = func() {
		if err := os.WriteFile(log+".go", nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(letGo)
	return setting, started, letGo
}

const liveClaims = `SELECT (SELECT count(*) FROM media_sources WHERE lease_expires_at > now()) +
	(SELECT count(*) FROM readings WHERE lease_expires_at > now())`

func TestAReadThatAnotherTokenOvertookCommitsNothing(t *testing.T) {
	setting, started, letGo := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Overtaken (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	eventually(t, "reading probe", func() (bool, string) { return started() != "", "none" })

	// Another token was seen: the count moves and nothing else of the row does.
	// The next attempt is put off, so that only the held one can commit.
	deploy.exec("UPDATE media_sources SET changes = changes + 1, retry_at = now() + interval '1 hour'")
	deploy.exec("UPDATE readings SET retry_at = now() + interval '1 hour'")
	letGo()
	deploy.awaitNumber("end of the held attempt", 0, liveClaims)
	if deploy.number("SELECT count(*) FROM media_sources WHERE checked_token IS NOT NULL") != 0 ||
		deploy.number("SELECT count(*) FROM readings WHERE state = 'read'") != 0 {
		t.Error("the overtaken attempt committed what it read")
	}
}

func TestAKilledReaderLeavesNoToolAndAnotherWorkerTakesOver(t *testing.T) {
	setting, started, _ := heldProbe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Orphaned (2001).mkv", smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	eventually(t, "reading probe", func() (bool, string) { return started() != "", "none" })
	tool, err := strconv.Atoi(strings.Fields(started())[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range deploy.report() {
		if strings.HasPrefix(line, "Could not read what ") {
			t.Errorf("a read in progress is reported as failed: %s", line)
		}
	}
	worker.Kill()
	testenv.GoneWithin(t, 10*time.Second, tool)

	deploy.workerWith()
	// The lapsed claim backs off: make it due instead of waiting a minute.
	eventually(t, "the film read by the second worker", func() (bool, string) {
		deploy.exec(`UPDATE media_sources SET retry_at = now() - interval '1 second' WHERE checked_token IS NULL AND (lease_expires_at IS NULL OR lease_expires_at < now())`)
		deploy.exec(`UPDATE readings SET retry_at = now() - interval '1 second' WHERE state <> 'read' AND (lease_expires_at IS NULL OR lease_expires_at < now())`)
		now, found := deploy.storedNow("films", "Orphaned (2001).mkv")
		return found && now.State == "read", now.State + " " + now.Reason
	})
}

// asOlderReader leaves a reading as a build with an earlier reader would have,
// which makes it due to be read again. It returns the current reader.
func (deploy *rig) asOlderReader(reading string) (current string) {
	deploy.t.Helper()
	current = rowsOf[struct {
		Reader string `db:"reader"`
	}](deploy.t, deploy.db.Name, "SELECT reader::text AS reader FROM readings WHERE id::text = '"+reading+"'")[0].Reader
	deploy.exec("UPDATE readings SET reader = reader - 1, attempts = 0, retry_at = NULL WHERE id::text = $1", reading)
	return current
}

// awaitReread waits until the current reader has read the reading again.
func (deploy *rig) awaitReread(reading, current string) {
	deploy.t.Helper()
	deploy.awaitNumber("reread", 1, `SELECT count(*) FROM readings WHERE id::text = $1 AND reader::text = $2
		AND (lease_expires_at IS NULL OR lease_expires_at < now())`, reading, current)
}

func TestARereadNeverKeepsTrackIdentitiesForADifferentList(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken")
	setting, log := ffprobeStandIn(t, `[ -e '`+broken+`' ] && { echo ran >>"$log"; echo "something unexpected" >&2; exit 1; }; exec "$real" "$@"`)
	deploy := newRig(t)
	deploy.disk("films")
	key := "Reread (2001).mkv"
	// Two sound tracks that differ in nothing but their place in the file.
	deploy.put("films", key, madeFilm(t, ".mkv", slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), []string{
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=eng"})...))
	deploy.startOn(setting)
	first := deploy.awaitRead("films", key)

	deploy.awaitReread(first.ID, deploy.asOlderReader(first.ID))
	unchanged := deploy.awaitRead("films", key)
	if unchanged.TrackList != first.TrackList || first.TrackList == "" {
		t.Errorf("an identical reread got track list %q; want %q kept", unchanged.TrackList, first.TrackList)
	}

	// As though the earlier reader had listed the two the other way round.
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(jsonb_set(tracks, '{tracks,0}', tracks->'tracks'->1), '{tracks,1}', tracks->'tracks'->0)
		WHERE id::text = $1`, first.ID)
	// Under another stored key the update would empty the list, and prove nothing.
	if swapped := deploy.number(`SELECT count(*) FROM readings WHERE id::text = $1
		AND jsonb_array_length(tracks->'tracks') = 2`, first.ID); swapped != 1 {
		t.Fatalf("the stored tracks were not the two under the key tracks after the swap")
	}
	deploy.awaitReread(first.ID, deploy.asOlderReader(first.ID))
	reordered := deploy.awaitRead("films", key)
	if reordered.TrackList == first.TrackList || !slices.EqualFunc(reordered.tracks(t).Tracks, first.tracks(t).Tracks, sameTrack) {
		t.Errorf("a reread that lists the tracks in another order kept track list %q, or did not restore the file's order: %s", reordered.TrackList, reordered.TracksJSON)
	}

	if err := os.WriteFile(broken, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deploy.asOlderReader(first.ID)
	eventually(t, "a reread attempt with a failing probe", func() (bool, string) {
		body, _ := os.ReadFile(log)
		return len(body) > 0 && deploy.number(liveClaims) == 0, string(body)
	})
	kept := deploy.awaitRead("films", key)
	if kept.TrackList != reordered.TrackList || kept.TracksJSON != reordered.TracksJSON || kept.ChaptersJSON != reordered.ChaptersJSON {
		t.Errorf("a failed reread changed the facts or their identities: %q %s; want %q %s", kept.TrackList, kept.TracksJSON, reordered.TrackList, reordered.TracksJSON)
	}
}

func sameTrack(first, second trackFact) bool { return reflect.DeepEqual(first, second) }
