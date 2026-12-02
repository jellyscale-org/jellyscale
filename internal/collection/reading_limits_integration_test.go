//go:build integration

package collection_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"jellyscale/internal/testenv"
)

// couldNot is the report's line for a file that could not be read for words.
func couldNot(key, words, then string) string {
	return `Could not read what ` + regexp.QuoteMeta(key) + ` in location films holds: ` + regexp.QuoteMeta(words) + `\.\s+` + regexp.QuoteMeta(then)
}

func limitWords(what string) string {
	return "reading it passes jellyscale's limit on " + what + "; this does not mean the file is damaged"
}

const (
	notAVideo      = "it is not a video that can be read"
	untilChanged   = "It is not read again until the file changes."
	untilRaised    = "It is read again when the limit is raised."
	triedAgain     = "It is tried again."
	readingFailed  = "reading it failed"
	hasNoPicture   = "it has no picture"
	invalidDataSay = "Invalid data found when processing input"
)

// expectFailed checks that the file failed for reason and stored no facts.
func (deploy *rig) expectFailed(key, reason string) {
	deploy.t.Helper()
	found := deploy.awaitReading("films", key)
	if found.State != "failed" || found.Reason != reason {
		deploy.t.Errorf("%s is %q (%q); want failed (%q)", key, found.State, found.Reason, reason)
	}
	if found.TracksJSON != "" && found.TracksJSON != "{}" || found.ChaptersJSON != "" {
		deploy.t.Errorf("%s failed and still stores facts: tracks %q, chapters %q", key, found.TracksJSON, found.ChaptersJSON)
	}
}

func TestAFileThatCannotBeReadIsReportedAndTheOthersAreRead(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Damaged (2001).mkv", content("damaged", 200_000))
	deploy.put("films", "Silent (2001).mkv", madeFilm(t, ".mkv", append(tone("1"), "-c:a", "aac")...))
	deploy.put("films", "First good (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Second good (2001).mp4", smallFilm(t, ".mp4", "blue"))
	deploy.startOn()
	deploy.awaitRead("films", "First good (2001).mkv")
	deploy.awaitRead("films", "Second good (2001).mp4")
	deploy.expectFailed("Damaged (2001).mkv", "not-a-video")
	deploy.expectFailed("Silent (2001).mkv", "no-picture")
	deploy.reportSays(couldNot("Damaged (2001).mkv", notAVideo, untilChanged))
	deploy.reportSays(couldNot("Silent (2001).mkv", hasNoPicture, untilChanged))
	deploy.reportSays(`(?m)^Reading: 2 files read, 2 could not be read, 0 of a kind that can't be read yet\.$`)
}

// Each stand-in fails the way a real tool can. Only the tool saying the data is
// invalid, with exit status 1, is the file's doing.
func TestOnlyTheToolCallingTheDataInvalidIsBlamedOnTheFile(t *testing.T) {
	for _, each := range []struct{ name, script, reason, words, then string }{
		{"invalid data", `echo "input: ` + invalidDataSay + `" >&2; exit 1`, "not-a-video", notAVideo, untilChanged},
		{"invalid data and another exit status", `echo "input: ` + invalidDataSay + `" >&2; exit 187`, "read-failed", readingFailed, triedAgain},
		{"another error", `echo "something unexpected" >&2; exit 1`, "read-failed", readingFailed, triedAgain},
		{"killed", `kill -KILL $$`, "read-failed", readingFailed, triedAgain},
		{"floods its output and exits 0", `head -c 9000000 /dev/zero | tr '\0' ' '; exit 0`, "over-limit", limitWords("tool output"), ""},
		{"floods its errors", `head -c 9000000 /dev/zero | tr '\0' 'x' >&2; echo "` + invalidDataSay + `" >&2; exit 1`, "over-limit", limitWords("tool output"), ""},
		{"cannot allocate", `echo "[h264] Cannot allocate memory" >&2; echo "input: ` + invalidDataSay + `" >&2; exit 1`, "over-limit", limitWords("memory"), ""},
		{"cannot load a library", `echo "ffprobe: error while loading shared libraries: libavcodec.so: failed to map segment from shared object" >&2; exit 127`, "over-limit", limitWords("memory"), ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			setting, _ := ffprobeStandIn(t, each.script)
			deploy := newRig(t)
			deploy.disk("films")
			deploy.put("films", "Stood in (2001).mkv", smallFilm(t, ".mkv", "red"))
			deploy.startOn(setting)
			deploy.expectFailed("Stood in (2001).mkv", each.reason)
			deploy.reportSays(couldNot("Stood in (2001).mkv", each.words, each.then))
		})
	}
}

// At the address space a build gives a probe, the frame read can exit 0 with no
// frame. That is never "the film has no HDR10+".
func TestAFrameReadWithNoFrameIsOurLimitAndNeverNoHDR10Plus(t *testing.T) {
	setting, _ := ffprobeStandIn(t, `case "$*" in *-show_frames*) echo '{"frames":[]}'; echo "thread_get_buffer() failed" >&2; exit 0;; esac; exec "$real" "$@"`)
	path := t.TempDir() + "/film.mp4"
	if err := testenv.MakeHDRFilm(path, testenv.HDRFilm{Base: "pq", HDR10Plus: true}); err != nil {
		t.Fatal(err)
	}
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Frameless (2001).mp4", fileBytes(t, path))
	deploy.startOn(setting)
	deploy.expectFailed("Frameless (2001).mp4", "over-limit")
	deploy.reportSays(couldNot("Frameless (2001).mp4", limitWords("memory"), ""))
}

func TestReadingProbesRunAtTheLowestPriorityWithTwoGiBOfAddressSpace(t *testing.T) {
	// The limit may be set on the tool once it has started, so the stand-in waits
	// for it. The bound of 20 s only ends a wait for a limit that never comes.
	setting, log := ffprobeStandIn(t, `tries=0
while :; do
  while read -r first second third soft rest; do [ "$first $second $third" = "Max address space" ] && space=$soft; done </proc/$$/limits
  [ "$space" != unlimited ] || [ $tries -ge 400 ] && break
  tries=$((tries + 1)); sleep 0.05
done
echo "nice=$(nice) space=$space" >>"$log"; exec "$real" "$@"`)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Bounded (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	deploy.awaitRead("films", "Bounded (2001).mkv")
	for _, line := range strings.Split(strings.TrimSpace(string(fileBytes(t, log))), "\n") {
		if line != "nice=19 space=2147483648" {
			t.Errorf("a reading probe ran with %q; want nice=19 space=2147483648", line)
		}
	}
}

// This runs at the production timing of 60 s without progress.
func TestAReadingToolThatHangsIsEndedAndReportedAsOurTimeLimit(t *testing.T) {
	setting, log := ffprobeStandIn(t, `echo $$ >>"$log"; exec sleep 100000`)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Hanging (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.startOn(setting)
	hung := time.Now().Add(10 * time.Minute) // Only ends a wait that never comes.
	for {
		found, ok := deploy.storedNow("films", "Hanging (2001).mkv")
		if ok && found.State == "failed" {
			break
		}
		if time.Now().After(hung) {
			t.Fatalf("the hanging tool was never ended: %+v", found)
		}
		time.Sleep(time.Second)
	}
	deploy.expectFailed("Hanging (2001).mkv", "over-limit")
	deploy.reportSays(couldNot("Hanging (2001).mkv", limitWords("time"), ""))
	pids := strings.Fields(string(fileBytes(t, log)))
	if len(pids) == 0 {
		t.Fatal("the stand-in tool recorded no process ID")
	}
	for _, raw := range pids {
		pid, err := strconv.Atoi(raw)
		if err != nil {
			t.Fatalf("bad process ID %q: %v", raw, err)
		}
		eventually(t, "hanging tool "+raw+" ended", func() (bool, string) {
			return syscall.Kill(pid, 0) == syscall.ESRCH, "still alive"
		})
	}
}

func manyChapters(count int) string {
	text := ";FFMETADATA1\n"
	for index := range count {
		text += fmt.Sprintf("[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=part %d\n", index, index+1, index)
	}
	return text
}

func TestMoreChaptersThanTheLimitAreOurLimitNotDamage(t *testing.T) {
	chapters := madeText(t, "chapters.txt", manyChapters(2001))
	crowded := madeFilm(t, ".mkv", slices.Concat(picture("64x64", "3"),
		[]string{"-f", "ffmetadata", "-i", chapters, "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast"})...)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Chapters (2001).mkv", crowded)
	deploy.startOn()
	deploy.expectFailed("Chapters (2001).mkv", "over-limit")
	deploy.reportSays(couldNot("Chapters (2001).mkv", limitWords("chapters"), untilRaised))
}

func TestANameOverOneKiBIsCutAndTheCutIsReported(t *testing.T) {
	long := strings.Repeat("é", 1500)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Long (2001).mkv", smallFilm(t, ".mkv", "red", "-metadata:s:a:0", "title="+long))
	deploy.startOn()
	sound := deploy.awaitRead("films", "Long (2001).mkv").tracks(t).ofType("Audio")
	if len(sound) != 1 || len(sound[0].Title) < 1000 || len(sound[0].Title) > 1024 || !utf8.ValidString(sound[0].Title) || !strings.HasPrefix(long, sound[0].Title) {
		t.Errorf("the stored title is not the first KiB of it, as valid text: %+v", sound)
	}
	deploy.reportSays(`Read Long \(2001\)\.mkv in location films: .+ passes jellyscale's limit, so .+ was (cut|not used)\.`)
}

// retryIn is how many seconds from now the one failed reading is tried again.
// It waits until a retry lies ahead, which a claim sets.
func (deploy *rig) retryIn() int {
	deploy.t.Helper()
	const ahead = `SELECT COALESCE(max(ceil(extract(epoch FROM retry_at - now()))), 0)::int FROM readings
		WHERE state = 'failed' AND retry_at > now() AND (lease_expires_at IS NULL OR lease_expires_at < now())`
	var seconds int
	eventually(deploy.t, "retry ahead", func() (bool, string) {
		seconds = deploy.number(ahead)
		return seconds > 0, "none"
	})
	return seconds
}

// The clock is set, never waited for: each retry is made due by hand.
func TestAFailedReadBacksOffFromOneMinuteToADayAndANewVersionIsDueAtOnce(t *testing.T) {
	working := filepath.Join(t.TempDir(), "working")
	setting, _ := ffprobeStandIn(t, `[ -e '`+working+`' ] && exec "$real" "$@"; echo "something unexpected" >&2; exit 1`)
	deploy := newRig(t)
	films := deploy.disk("films")
	deploy.put("films", "Retried (2001).mkv", smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn(setting)
	deploy.expectFailed("Retried (2001).mkv", "read-failed")

	if first := deploy.retryIn(); first < 20 || first > 61 {
		t.Errorf("the first retry is %d s ahead; want about a minute", first)
	}
	deploy.exec("UPDATE readings SET retry_at = now() - interval '1 second'")
	if second := deploy.retryIn(); second < 62 || second > 121 {
		t.Errorf("the second retry is %d s ahead; want about two minutes", second)
	}
	deploy.exec("UPDATE readings SET attempts = 30, retry_at = now() - interval '1 second'")
	if late := deploy.retryIn(); late < 12*3600 || late > 24*3600+1 {
		t.Errorf("after many attempts the retry is %d s ahead; want a day at most, and not far short of it", late)
	}

	if err := os.WriteFile(working, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(films.folder, "Retried (2001).mkv"), later, later); err != nil {
		t.Fatal(err)
	}
	deploy.scan(worker)
	deploy.awaitRead("films", "Retried (2001).mkv")
}

// canaryFile says whether anything opened path after it was made.
func canaryFile(t *testing.T) (path string, opened func() bool) {
	t.Helper()
	path = madeText(t, "canary", "synthetic canary")
	watch, err := syscall.InotifyInit1(syscall.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(watch) })
	if _, err := syscall.InotifyAddWatch(watch, path, syscall.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	return path, func() bool {
		events := make([]byte, 4096)
		read, err := syscall.Read(watch, events)
		return err == nil && read > 0
	}
}

func manifest(base string) []byte {
	return []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S" profiles="urn:mpeg:dash:profile:isoff-main:2011"><Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1"><BaseURL>` +
		base + `</BaseURL></Representation></AdaptationSet></Period></MPD>`)
}

// An unrestricted ffprobe fetches what a DASH manifest names, whatever the file
// is called.
func TestReadingOpensNothingButTheFileItWasGiven(t *testing.T) {
	var asked atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		asked.Add(1)
		http.NotFound(writer, request)
	}))
	t.Cleanup(elsewhere.Close)
	local, opened := canaryFile(t)
	disguised := map[string][]byte{
		"Manifest to an address (2001).mkv": manifest(elsewhere.URL + "/dash.mp4"),
		"Manifest to a file (2001).mp4":     manifest("file://" + local),
		"Playlist (2001).mkv":               []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n" + elsewhere.URL + "/hls.ts\n#EXTINF:2,\nfile://" + local + "\n#EXT-X-ENDLIST\n"),
		"List (2001).avi":                   []byte("ffconcat version 1.0\nfile '" + elsewhere.URL + "/list.ts'\nfile '" + local + "'\n"),
	}
	deploy := newRig(t)
	deploy.disk("films")
	for key, body := range disguised {
		deploy.put("films", key, body)
	}
	deploy.put("films", "Honest (2001).mkv", smallFilm(t, ".mkv", "red"))
	deploy.put("films", "Honest (2001).mka", manifest(elsewhere.URL+"/side.mp4"))
	deploy.startOn()
	deploy.awaitRead("films", "Honest (2001).mkv")
	for key := range disguised {
		found := deploy.awaitReading("films", key)
		if found.State != "failed" || found.TracksJSON != "" && found.TracksJSON != "{}" {
			t.Errorf("%s is %q with tracks %q; want failed with none", key, found.State, found.TracksJSON)
		}
	}
	deploy.awaitNumber("failed reading of the sound file", 1, "SELECT count(*) FROM readings WHERE kind = 'audio' AND state = 'failed'")
	if asked.Load() != 0 {
		t.Errorf("reading asked another address %d times; want never", asked.Load())
	}
	if opened() {
		t.Error("reading opened another local file")
	}
}

// statedSQL is what is stated of a file: its reading's end, or why the last
// attempt on its copy came to nothing.
const statedSQL = `SELECT count(*) FROM media_sources m LEFT JOIN readings r ON r.id = m.reading_id
	WHERE m.store_key = $1 AND (r.state = 'read' OR r.state = 'failed' AND r.reason <> '' OR m.reason <> '')`

// A claim of a size the file can't hold must not take the worker down with it.
func TestHostileSizeClaimsEndInAStatedStateAndTheWorkerGoesOn(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	hostile := map[string][]byte{"Endless element (2001).mkv": endlessMKV(t), "Endless table (2001).mp4": endlessMP4Table(t)}
	for key, body := range hostile {
		deploy.put("films", key, body)
	}
	deploy.put("films", "Beside them (2001).mkv", smallFilm(t, ".mkv", "red"))
	worker := deploy.startOn()
	deploy.awaitRead("films", "Beside them (2001).mkv")
	for key := range hostile {
		deploy.awaitNumber("stated end of "+key, 1, statedSQL, key)
	}
	// Only the same worker, still running, can finish this scan and read the film.
	deploy.put("films", "After them (2001).mkv", smallFilm(t, ".mkv", "blue"))
	deploy.scan(worker)
	deploy.awaitRead("films", "After them (2001).mkv")
}
