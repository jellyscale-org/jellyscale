//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
)

// A copy whose job fails for the film's own reason ends a playback that picked
// it, which its report says, and the next Play tries once more. When that fails too, Play
// refuses the film as one the device can't play, until an hour has passed since
// or the file changes.
func TestACopyThatFailsTwiceForItsFilmIsRefusedUntilAnHourPassesOrTheFileChanges(t *testing.T) {
	loud := surround(t, ".mkv", "maroon", 6)
	deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": loud})
	titleID := deploy.filmID("Loud Tide")
	request := deploy.pickedCopy(titleID)
	// What Play says of the film when nothing is picked.
	unpicked := map[string]any{"titleId": titleID, "device": mp4Browser()}
	// The reading says the picture runs 5 s past where the file's does, so the
	// copy's last segment ends early: a failure of the film.
	deploy.sql(`UPDATE readings SET video_end = video_end + 50000000`)
	failsForItsFilm := func(attempt string) {
		t.Helper()
		playing := deploy.playedConverted(request)
		names := deploy.segmentNames(playing)
		last := deploy.segment(playing, names[len(names)-1])
		wantRefused(t, attempt+": the segment that can't be made", last, http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, attempt+": the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	}
	failsForItsFilm("the first attempt")
	failsForItsFilm("the second attempt")
	wantRefused(t, "Play after two attempts", deploy.play(deploy.credential, unpicked), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	if logs := deploy.logs(); !strings.Contains(logs, `"fault":"the film`) || strings.Contains(logs, "this worker, not the film") {
		t.Errorf("the worker's log does not say the film, and not the worker, was at fault")
	}

	// An hour on, the film is tried again as if it had never failed.
	deploy.sql(`UPDATE copy_failures SET failed_at = failed_at - interval '1 hour'`)
	failsForItsFilm("the first attempt an hour on")
	failsForItsFilm("the second attempt an hour on")
	wantRefused(t, "Play after two more attempts", deploy.play(deploy.credential, unpicked), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	deploy.put("Loud Tide (2004).mkv", surround(t, ".mkv", "maroon", 7))
	deploy.rescan()
	deploy.playedConverted(unpicked)
}

// What is made for a playback is what its stored playback says: a name or a
// number the plan doesn't hold is not offered, an ended playback's link sends
// nothing, a picked rendition's plan of an older output asks for that output and ends when no
// machine makes it, and an index rewritten under a playback ends it.
func TestWhatIsMadeIsDecidedByTheStoredPlaybackNeverByTheRequest(t *testing.T) {
	deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)})
	request := deploy.pickedCopy(deploy.filmID("Loud Tide"))
	playing := deploy.playedConverted(request)
	names := deploy.segmentNames(playing)
	for _, name := range []string{"q/index.m3u8", "q/0.mp4", "v/99.mp4", "v/-1.mp4", "v/one.mp4", "v/0.ts"} {
		wantRefused(t, name, fetch(t, deploy.base, playing.in(name), nil), http.StatusNotFound, "not-offered", "ask-operator")
	}
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	if got := deploy.end(deploy.credential, playing.ID); got.status != http.StatusNoContent {
		t.Fatalf("the end: %d %s", got.status, got.body)
	}
	wantRefused(t, "an ended playback's segment", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusGone, "playback-ended", "play-again")

	older := deploy.playedConverted(request)
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{streams,v,outputVersion}', '1') WHERE id = $1::uuid`, older.ID)
	// The pieces the ended playback left are of another generation, so this one must be made.
	deploy.sql(`INSERT INTO spec_generations (spec_hash, generation)
		SELECT plan->'streams'->'v'->>'hash', 1 FROM playbacks WHERE id = $1::uuid
		ON CONFLICT (spec_hash) DO UPDATE SET generation = spec_generations.generation + 1`, older.ID)
	wantRefused(t, "a segment of an output no machine makes", deploy.segment(older, names[2]), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "its report", deploy.report(deploy.credential, older.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	if jobs := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND output_version = $2 AND state IN ('running', 'done')`, older.ID, spec.OutputVersion); jobs != 0 {
		t.Error("the older-output plan ran on a worker of the current output version")
	}
	servertest.WaitUntil(t, "older output version mismatch recorded", func() bool {
		return deploy.count(`SELECT count(*) FROM playback_failures WHERE kind = 'ended' AND reason = 'conversion-stopped' AND cause = $1`,
			"the explicitly chosen rendition could not be sustained and automatic downgrades are locked") == 1
	})
	if logs := deploy.logs(); !strings.Contains(logs, `"job_output_version":1`) || !strings.Contains(logs, `"cause":"the explicitly chosen rendition could not be sustained and automatic downgrades are locked"`) {
		t.Errorf("logs did not identify the older output version mismatch:\n%s", logs)
	}

	moved := deploy.playedConverted(request)
	deploy.sql(`UPDATE readings SET keyframes = array_append(keyframes, keyframes[cardinality(keyframes)] + 1)`)
	wantRefused(t, "a segment after the index changed", deploy.segment(moved, names[2]), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "its report", deploy.report(deploy.credential, moved.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	deploy.playedConverted(request)
}

// A conversion is offered only when a machine can start it, and says why not:
// no machine fast enough with a version that plays as it is given instead, no
// machine of this release's output, and none at all. A job goes to the machine
// with room.
func TestAConversionIsOfferedOnlyWhenAMachineCanStartIt(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Tide (2004)/Twin Tide (2004) - 720p.mkv": surround(t, ".mkv", "teal", 4),
		"Twin Tide (2004)/Twin Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
	}, withOptions(rigOptions{workerCores: 0.01}))
	titleID := deploy.filmID("Twin Tide")
	cut := deploy.versionOfHeight(titleID, 180)
	plain := deploy.versionOfHeight(titleID, 480)
	request := map[string]any{"titleId": titleID, "versionId": cut, "device": mp4Browser()}

	var gaveWay struct {
		VersionID string `json:"versionId"`
		Chosen    any    `json:"chosen"`
	}
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &gaveWay)
	if gaveWay.VersionID != plain {
		t.Errorf("no machine fast enough: played %s, want %s", gaveWay.VersionID, plain)
	}
	same(t, "no machine fast enough: chosen", gaveWay.Chosen, `{"asked":"`+cut+`","because":"machines-too-slow"}`)
	alone := map[string]any{"titleId": titleID, "versionId": cut,
		"device": with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": plain, "trackId": nil}})}
	tooSlow := deploy.play(deploy.credential, alone)
	wantRefused(t, "no machine fast enough, nothing else plays", tooSlow, http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	roomy := deploy.anotherWorker(workerOptions{cores: 2})
	playing := deploy.playedConverted(alone)
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("a segment: %d %s", got.status, got.body)
	}
	if on := deploy.count(`SELECT count(*) FROM transcode_jobs j JOIN transcode_nodes n ON n.id = j.worker WHERE n.cores >= 1`); on == 0 {
		t.Error("the job did not run on the machine with room")
	}

	// A live job is joined whatever its worker's output version, so the earlier
	// playback's job must have ended before only machines of another output are left.
	servertest.WaitUntil(t, "the earlier playback's job to finish", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})
	deploy.sql(`UPDATE transcode_nodes SET output_version = 1`)
	wantRefused(t, "only machines of another output", deploy.play(deploy.credential, alone), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	deploy.worker.Terminate()
	roomy.Terminate()
	deploy.waitForNoWorker()
	wantRefused(t, "no machine", deploy.play(deploy.credential, alone), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
}

// The only machine stopped mid-film and none returned: the stream's requests are
// answered, the playback ends once its budget is spent and its report says so,
// and Play says no machine can convert. Seam: the hold is 1 s, a job waits 200 ms
// for a machine and the budget is 2 s, which hide nothing but the length of the wait.
func TestAFilmWhoseOnlyMachineStopsEndsItsPlaybackAndPlaySaysWhy(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)},
		withOptions(rigOptions{segmentHold: time.Second, queueTimeout: 200 * time.Millisecond, recovery: 2 * time.Second}))
	request := map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()}
	playing := deploy.playedConverted(request)
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	deploy.worker.Kill()
	wantRefused(t, "a segment no machine makes", deploy.segment(playing, names[len(names)-1]), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
	wantRefused(t, "Play again", deploy.play(deploy.credential, request), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
}

// A wait that will pass is answered unavailable, and the player's next request
// gets the segment. Seam: the hold is 300 ms, and a copy reads its film at five
// times its speed, so the first 4 s segment of a new stream takes 800 ms at
// least; it hides nothing of what a wait within the hold gets.
func TestASegmentStillBeingMadeIsAnsweredUnavailableAndAskedForAgain(t *testing.T) {
	deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)},
		withOptions(rigOptions{segmentHold: 300 * time.Millisecond}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Loud Tide"), "device": mp4Browser()})
	name := deploy.segmentNames(playing)[1]
	first := fetch(t, deploy.base, playing.in(name), nil)
	wantRefused(t, "the first request", first, http.StatusServiceUnavailable, "unavailable", "retry")
	if first.header.Get("Retry-After") != "1" {
		t.Errorf("Retry-After %q, want 1", first.header.Get("Retry-After"))
	}
	if got := deploy.segment(playing, name); got.status != http.StatusOK {
		t.Errorf("asked again: %d %s", got.status, got.body)
	}
}

// A place made films are kept that refuses every read is waited out for a
// while, then ends the playback, which its report says. Seam: the hold is 1 s and
// the while 2 s, not 7 s and 20 s; they hide nothing but the length of the wait.
func TestAMadeLocationThatKeepsFailingEndsThePlayback(t *testing.T) {
	deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)},
		withOptions(rigOptions{segmentHold: time.Second, recovery: 2 * time.Second}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Loud Tide"), "device": mp4Browser()})
	name := deploy.segmentNames(playing)[1]
	if got := deploy.segment(playing, name); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	segments := filepath.Join(deploy.madePath(), "segments")
	if err := os.Chmod(segments, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(segments, 0o755) })
	if got := fetch(t, deploy.base, playing.in(name), nil); got.status != http.StatusServiceUnavailable {
		t.Errorf("a read the store refused: %d %s, want 503", got.status, got.body)
	}
	wantRefused(t, "reads refused past the while", deploy.segment(playing, name), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
}
