//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// patient waits for every look, so what a Play answers never turns on how fast
// the host is.
func patient() rigOption { return withOptions(rigOptions{lookBound: time.Minute}) }

// three is a title with a file at three heights, beside a film that stays, so
// the films folder is never empty.
func three(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"Best Tide (2004)/Best Tide (2004) - 720p.mkv": clip(t, ".mkv", "red", 720),
		"Best Tide (2004)/Best Tide (2004) - 480p.mkv": clip(t, ".mkv", "blue", 480),
		"Best Tide (2004)/Best Tide (2004) - 360p.mkv": clip(t, ".mkv", "white", 360),
		"Other Tide (2004).mkv":                        clip(t, ".mkv", "green", 180),
	}
}

func heightFile(height string) string {
	return "Best Tide (2004)/Best Tide (2004) - " + height + ".mkv"
}

const recordedGone = "SELECT count(*) FROM media_sources WHERE missing AND checked_token IS NULL"

// stopWorker ends the worker, so that no scan sees what happens to a file next.
// The next scan starts one again.
func (deploy *rig) stopWorker() {
	deploy.t.Helper()
	deploy.worker.Terminate()
	deploy.worker.(*servertest.Process).ExitCode(deploy.t)
	deploy.worker = nil
}

type chosenPlay struct {
	VersionID string `json:"versionId"`
	Chosen    any    `json:"chosen"`
	Link      string `json:"link"`
}

func (deploy *rig) playsVersion(titleID string, asked ...string) chosenPlay {
	deploy.t.Helper()
	request := map[string]any{"titleId": titleID, "device": phone()}
	if len(asked) > 0 {
		request["versionId"] = asked[0]
	}
	var got chosenPlay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	return got
}

// The binaries as they run: api asks a stream replica to look. Whether or not
// the answer reaches the first Play within its bound, the record is made, and
// from it on the deleted version is not chosen.
func TestAPlayHasAStreamReplicaRecordAFileDeletedSinceTheLastScan(t *testing.T) {
	deploy := started(t, three(t))
	title := deploy.filmID("Best Tide")
	best, next := deploy.versionOfHeight(title, 720), deploy.versionOfHeight(title, 480)
	deploy.stopWorker()
	deploy.remove(heightFile("720p"))

	deploy.played(deploy.credential, map[string]any{"titleId": title, "device": phone()})
	servertest.WaitUntil(t, "the record of the deleted file", func() bool { return deploy.count(recordedGone) == 1 })
	if got := deploy.playsVersion(title); got.VersionID != next {
		t.Fatalf("played %s, want the next version, %s", got.VersionID, next)
	}
	got := deploy.playsVersion(title, best)
	same(t, "chosen", got.Chosen, `{"asked":"`+best+`","because":"film-gone"}`)
	if got := deploy.count("SELECT count(*) FROM scans WHERE state = 'waiting'"); got != 1 {
		t.Fatalf("%d scans wait, want the 1 the record queues", got)
	}
}

// With no scan since, one Play passes over every deleted version to the one
// whose file is there, and says why an asked one did not play.
func TestAPlayPassesOverEveryVersionDeletedSinceTheLastScan(t *testing.T) {
	deploy := started(t, three(t), patient())
	title := deploy.filmID("Best Tide")
	best, left := deploy.versionOfHeight(title, 720), deploy.versionOfHeight(title, 360)
	deploy.stopWorker()
	deploy.remove(heightFile("720p"))
	deploy.remove(heightFile("480p"))

	got := deploy.playsVersion(title)
	if got.VersionID != left {
		t.Fatalf("played %s, want the version whose file is there, %s", got.VersionID, left)
	}
	if answer := fetch(t, deploy.base, got.Link, map[string]string{"Range": "bytes=0-99"}); answer.status != http.StatusPartialContent {
		t.Fatalf("the link answered %d, want 206", answer.status)
	}
	if got := deploy.count(recordedGone); got != 2 {
		t.Fatalf("%d files are recorded gone, want the 2 deleted", got)
	}
	got = deploy.playsVersion(title, best)
	if got.VersionID != left {
		t.Errorf("asked for a deleted version, played %s, want %s", got.VersionID, left)
	}
	same(t, "chosen", got.Chosen, `{"asked":"`+best+`","because":"film-gone"}`)
}

func TestAPlayOfATitleWithEveryFileDeletedIsFilmGoneAtOnce(t *testing.T) {
	deploy := started(t, three(t), patient())
	title := deploy.filmID("Best Tide")
	deploy.stopWorker()
	for _, height := range []string{"720p", "480p", "360p"} {
		deploy.remove(heightFile(height))
	}

	for _, when := range []string{"the Play that finds out", "the Play after it"} {
		wantRefused(t, when, deploy.play(deploy.credential, map[string]any{"titleId": title, "device": phone()}),
			http.StatusGone, "film-gone", "reload")
	}
	if got := deploy.count("SELECT count(*) FROM playbacks"); got != 0 {
		t.Fatalf("%d playbacks were started, want none", got)
	}
	if got := deploy.count(recordedGone); got != 3 {
		t.Fatalf("%d files are recorded gone, want 3", got)
	}
}

// A location that does not answer, or a mount point whose disk is not there,
// says nothing about a file: Play answers as it did and nothing is recorded.
func TestAPlayWhileTheFilmsStorageIsAwayRecordsNothing(t *testing.T) {
	deploy := started(t, three(t), patient())
	title := deploy.filmID("Best Tide")
	best := deploy.versionOfHeight(title, 720)
	deploy.stopWorker()
	away := filepath.Join(t.TempDir(), "away")

	for _, each := range []struct {
		name  string
		leave func() error
	}{
		{"a films folder that is not there", func() error { return nil }},
		{"an empty mount point", func() error { return os.Mkdir(deploy.films, 0o755) }},
	} {
		if err := os.Rename(deploy.films, away); err != nil {
			t.Fatal(err)
		}
		if err := each.leave(); err != nil {
			t.Fatal(err)
		}
		got := deploy.playsVersion(title)
		if got.VersionID != best {
			t.Errorf("%s: played %s, want the best version as before, %s", each.name, got.VersionID, best)
		}
		if answer := fetch(t, deploy.base, got.Link, nil); answer.status < http.StatusBadRequest {
			t.Errorf("%s: the link answered %d with no films to send", each.name, answer.status)
		}
		if got := deploy.count("SELECT count(*) FROM media_sources WHERE missing OR checked_token IS NULL"); got != 0 {
			t.Errorf("%s: %d files are recorded as missing or unchecked, want none", each.name, got)
		}
		if err := os.RemoveAll(deploy.films); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(away, deploy.films); err != nil {
			t.Fatal(err)
		}
	}
}

// A file that goes while it plays is recorded by the playback that finds out,
// with no Play and no scan since.
func TestAPlaybackThatFindsItsFileGoneRecordsIt(t *testing.T) {
	deploy := started(t, three(t))
	title := deploy.filmID("Best Tide")
	next := deploy.versionOfHeight(title, 480)
	watching := deploy.playsVersion(title)
	deploy.stopWorker()
	deploy.remove(heightFile("720p"))

	wantRefused(t, "the link of a deleted file", fetch(t, deploy.base, watching.Link, nil), http.StatusGone, "playback-ended", "play-again")
	if got := deploy.count(recordedGone); got != 1 {
		t.Fatalf("%d files are recorded gone after the link, want 1", got)
	}
	if got := deploy.playsVersion(title); got.VersionID != next {
		t.Fatalf("played %s, want the next version, %s", got.VersionID, next)
	}
}

// A converted playback finds out from its failed job: it ends as a stopped
// conversion, as before, and the file is recorded.
func TestAConvertedPlaybackThatFindsItsFileGoneRecordsIt(t *testing.T) {
	const key = "Loud Tide (2004).mkv"
	// With no watching, no scan gets to the deleted file before the job does.
	unwatched := func(deploy *rig) { deploy.lines = append(deploy.lines, "location.films.watch = off") }
	deploy := started(t, map[string][]byte{
		key:                     surround(t, ".mkv", "maroon", 6),
		"Other Tide (2004).mkv": clip(t, ".mkv", "green", 180),
	}, patient(), unwatched)
	playing := deploy.playedConverted(deploy.pickedCopy(deploy.filmID("Loud Tide")))
	deploy.remove(key)

	wantRefused(t, "a segment of a deleted file", deploy.segment(playing, "p/init.mp4"), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	if got := deploy.count(recordedGone); got != 1 {
		t.Fatalf("%d files are recorded gone, want 1", got)
	}
}

// A replica that answers no look, as one of an older release, costs a Play its
// bound and nothing else; the playback that then finds the file gone records it.
func TestAPlayNoReplicaAnswersGoesOnAsBefore(t *testing.T) {
	deploy := started(t, three(t), withOptions(rigOptions{lookBound: 100 * time.Millisecond, deaf: true}))
	title := deploy.filmID("Best Tide")
	best, next := deploy.versionOfHeight(title, 720), deploy.versionOfHeight(title, 480)
	deploy.stopWorker()
	deploy.remove(heightFile("720p"))

	got := deploy.playsVersion(title)
	if got.VersionID != best {
		t.Fatalf("played %s, want the version chosen with no look, %s", got.VersionID, best)
	}
	fetch(t, deploy.base, got.Link, nil)
	if got := deploy.playsVersion(title); got.VersionID != next {
		t.Fatalf("after the playback found its file gone, played %s, want %s", got.VersionID, next)
	}
}

// A file recorded gone is not chosen for being back: only once a scan and a
// check have seen it again, and then at once, whatever the checker's wait.
func TestAFileThatComesBackIsChosenAfterItIsCheckedAgain(t *testing.T) {
	deploy := started(t, three(t), patient())
	title := deploy.filmID("Best Tide")
	best, next := deploy.versionOfHeight(title, 720), deploy.versionOfHeight(title, 480)
	deploy.stopWorker()
	file, away := filepath.Join(deploy.films, heightFile("720p")), filepath.Join(t.TempDir(), "away")
	// Renamed, so it comes back as the very file it was.
	if err := os.Rename(file, away); err != nil {
		t.Fatal(err)
	}
	deploy.playsVersion(title)
	deploy.sql(`UPDATE media_sources SET retry_at = now() + interval '1 day' WHERE missing`)
	if err := os.Rename(away, file); err != nil {
		t.Fatal(err)
	}
	if got := deploy.playsVersion(title); got.VersionID != next {
		t.Fatalf("before any scan, played %s, want %s", got.VersionID, next)
	}

	deploy.scan()
	deploy.awaitReading()
	if got := deploy.playsVersion(title); got.VersionID != best {
		t.Fatalf("after a scan and check, played %s, want %s", got.VersionID, best)
	}
}

// film-gone says no version has a file, so a version that is there and cannot
// play says why itself.
func TestAPlayWithAVersionStillThereIsNotFilmGone(t *testing.T) {
	deploy := started(t, map[string][]byte{
		heightFile("720p"):      clip(t, ".mkv", "red", 720),
		heightFile("480p"):      []byte("not a film"),
		"Other Tide (2004).mkv": clip(t, ".mkv", "green", 180),
	}, patient())
	title := deploy.filmID("Best Tide")
	deploy.stopWorker()
	deploy.remove(heightFile("720p"))

	wantRefused(t, "the Play", deploy.play(deploy.credential, map[string]any{"titleId": title, "device": phone()}),
		http.StatusUnprocessableEntity, "film-unreadable", "ask-operator")
}

const (
	frenchTide = "Twin Tide (2004)/Twin Tide (2004) - 180p.mkv"
	bothTide   = "Twin Tide (2004)/Twin Tide (2004) - 120p.mkv"
)

// playingFrench is a converted playback of a larger version with French sound,
// where the smaller one has English first and French second.
func playingFrench(t *testing.T) (*rig, converted, string) {
	t.Helper()
	deploy, title := twinTides(t)
	larger, smaller := deploy.versionOfHeight(title, 180), deploy.versionOfHeight(title, 120)
	playing := deploy.playedConverted(map[string]any{"titleId": title, "device": mp4Browser()})
	if playing.VersionID != larger {
		t.Fatalf("Play started on version %s, want %s", playing.VersionID, larger)
	}
	return deploy, playing, smaller
}

// twinTides is a title whose larger version speaks French alone, and whose
// smaller one English first, then French.
func twinTides(t *testing.T) (*rig, string) {
	t.Helper()
	picture := func(size string, sound ...string) []byte {
		args := []string{"-f", "lavfi", "-i", "color=c=navy:size=" + size + ":rate=24:duration=6"}
		for range sound {
			args = append(args, "-f", "lavfi", "-i", "sine=duration=6")
		}
		args = append(args, "-map", "0:v")
		for index, language := range sound {
			args = append(args, "-map", strconv.Itoa(index+1)+":a", "-metadata:s:a:"+strconv.Itoa(index), "language="+language)
		}
		return made(t, ".mkv", append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
			"-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac")...)
	}
	// With no watching, no scan gets to the deleted file before the job does.
	unwatched := func(deploy *rig) { deploy.lines = append(deploy.lines, "location.films.watch = off") }
	deploy := started(t, map[string][]byte{frenchTide: picture("320x180", "fre"), bothTide: picture("214x120", "eng", "fre")},
		patient(), unwatched)
	return deploy, deploy.filmID("Twin Tide")
}

// movedToSecondSound is the playback's next segment asks: it is told to reload, and
// plays the smaller version's second sound.
func movedToSecondSound(t *testing.T, deploy *rig, playing converted, smaller string) {
	t.Helper()
	wantRefused(t, "the first version's segment", deploy.segment(playing, "p/init.mp4"), http.StatusConflict, "stream-moved", "reload-playlist")
	if got := deploy.segment(playing, "p1/init.mp4"); got.status != http.StatusOK {
		t.Fatalf("a segment of the other version: %d %s", got.status, got.body)
	}
	if delivery, _ := fetchDeliveryJSON(t, deploy, playing.ID); delivery.VersionID != smaller {
		t.Fatalf("moved to version %s, want %s", delivery.VersionID, smaller)
	}
	// The picture is stream 0, English 1 and French 2.
	if got := readStoredPlan(t, openRigPool(t, deploy), playing.ID).Streams["p1"].Spec.AudioIndex; got != 2 {
		t.Errorf("the move plays sound stream %d, want the second one, 2", got)
	}
}

// A failed conversion moves before its file is looked at, while what was playing
// can still be read from the copy.
func TestAMoveOffADeletedFileKeepsTheLanguagePlaying(t *testing.T) {
	deploy, playing, smaller := playingFrench(t)
	deploy.remove(frenchTide)

	movedToSecondSound(t, deploy, playing, smaller)
	if got := deploy.count(recordedGone); got != 1 {
		t.Fatalf("%d files are recorded gone, want 1", got)
	}
}

// Picture and sound can fail at once, and one Play can look while a playback
// fails: a conversion that fails after the file was recorded gone still moves.
func TestAConversionFailingAfterItsFileWasRecordedGoneStillMoves(t *testing.T) {
	deploy, playing, _ := playingFrench(t)
	deploy.remove(frenchTide)
	// As a look records it, without the scan it would queue.
	deploy.sql(`UPDATE media_sources SET checked_token = NULL, missing = true, retry_at = now() + interval '1 hour' WHERE store_key = $1`, frenchTide)

	wantRefused(t, "the segment of a file recorded gone", deploy.segment(playing, "p/init.mp4"), http.StatusConflict, "stream-moved", "reload-playlist")
}

// A kept sound is recorded for no one version, so a move off a deleted file
// still leaves it.
func TestAMoveOffADeletedFileKeepsTheKeptSoundsLanguage(t *testing.T) {
	deploy, title := twinTides(t)
	larger, smaller := deploy.versionOfHeight(title, 180), deploy.versionOfHeight(title, 120)
	var french string
	for _, each := range deploy.versions(title) {
		if each.ID == larger {
			french = each.Tracks[0].ID
		}
	}
	deploy.keeps(title, map[string]any{"audioTrackId": french})
	playing := deploy.playedConverted(map[string]any{"titleId": title, "device": mp4Browser()})
	if playing.VersionID != larger {
		t.Fatalf("Play started on version %s, want %s", playing.VersionID, larger)
	}
	deploy.remove(frenchTide)

	movedToSecondSound(t, deploy, playing, smaller)
}
