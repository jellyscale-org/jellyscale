//go:build integration

package playback_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// A machine that is gone for a while does not end a playback. What no machine
// can make now is answered unavailable, as a player's ask for a segment still
// being made is, again and again as it asks; the playback lives, and its report
// says where the viewer is; and the segment is made once a machine returns.
// Seam: the hold is 1 s, a job waits 200 ms for a machine and the budget is two
// minutes, which bound only the wait.
func TestASegmentNoMachineMakesYetIsWaitedOutAndMadeWhenAMachineReturns(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)},
		withOptions(rigOptions{segmentHold: time.Second, queueTimeout: 200 * time.Millisecond, recovery: 2 * time.Minute}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	deploy.worker.Kill()
	last := names[len(names)-1]
	for range 2 {
		refused := fetch(t, deploy.base, playing.in(last), nil)
		wantRefused(t, "a segment no machine makes now", refused, http.StatusServiceUnavailable, "unavailable", "retry")
		if refused.header.Get("Retry-After") != "1" {
			t.Errorf("Retry-After %q, want 1", refused.header.Get("Retry-After"))
		}
	}
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Errorf("the report of a playback waiting for a machine: %d %s", got.status, got.body)
	}
	// However often the player asked, it is one incident, which the log tells once.
	logs := deploy.logs()
	if got := strings.Count(logs, `"event":"started"`); got != 1 || strings.Contains(logs, `"event":"exhausted"`) {
		t.Errorf("the log tells %d incidents started and some ended, want 1 started and none ended:\n%s", got, logs)
	}
	deploy.anotherWorker()
	if got := deploy.segment(playing, last); got.status != http.StatusOK {
		t.Errorf("the segment once a machine returned: %d %s", got.status, got.body)
	}
}

// What a playback has spent of its recovery budget is on its row, so the
// replica that finds the budget spent ends it wherever the earlier refusals were
// answered. The end keeps the viewer's place, and says what to do.
func TestAPlaybackWhoseRecoveryBudgetIsSpentEndsAtTheNextRefusalAndKeepsItsPlace(t *testing.T) {
	const budget = 5 * time.Second
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)},
		withOptions(rigOptions{segmentHold: time.Second, queueTimeout: 200 * time.Millisecond, recovery: budget}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 30_000); got.status != http.StatusNoContent {
		t.Fatalf("the report: %d %s", got.status, got.body)
	}
	deploy.worker.Kill()
	deploy.sql(`UPDATE playbacks SET incident_used_ms = $2, incident_at = clock_timestamp() WHERE id = $1::uuid`,
		playing.ID, budget.Milliseconds())
	last := names[len(names)-1]
	wantRefused(t, "a segment no machine makes, the budget spent", deploy.segment(playing, last), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 30_000), http.StatusGone, "conversion-stopped", "play-again")
	if kept := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NOT NULL AND position_ms = 30000`, playing.ID); kept != 1 {
		t.Errorf("the playback did not end at the viewer's place")
	}
	if logs := deploy.logs(); strings.Count(logs, `"event":"exhausted"`) != 1 || !strings.Contains(logs, `"cause":"no worker took its job"`) {
		t.Errorf("the log does not tell once that the budget was spent for no worker taking the job:\n%s", logs)
	}
}

// A playback that played on for a whole recovery window at real time is forgiven
// what its incidents spent, and nothing else is: a stretch short of the window,
// a pause, a seek, or a resume from a pause earns no credit and ends the stretch.
// The stretch is moved back in the row, as if its reports had been made over
// that time.
func TestAPlaybackThatPlayedOnForAWholeWindowIsForgivenItsIncidentsAndNoOtherIs(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	// seed leaves the playback's last report 10 s ago at 20 s, and an incident that
	// spent 14 s, whose healthy stretch has lasted healthyFor.
	seed := func(wasPaused bool, healthyFor time.Duration) {
		t.Helper()
		deploy.sql(`UPDATE playbacks SET paused = $2, reported_at = clock_timestamp() - interval '10 seconds', reported_position_ms = 20000,
			incident_used_ms = 14000, healthy_since = clock_timestamp() - $3::bigint * interval '1 millisecond',
			incident_at = clock_timestamp() - $3::bigint * interval '1 millisecond' - interval '1 second'
			WHERE id = $1::uuid`, playing.ID, wasPaused, healthyFor.Milliseconds())
	}
	kept := func() int {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL AND incident_used_ms = 14000 AND incident_at IS NOT NULL`, playing.ID)
	}
	healthy := func() int {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND healthy_since IS NOT NULL`, playing.ID)
	}
	for _, each := range []struct {
		name       string
		wasPaused  bool
		healthyFor time.Duration
		report     func() answer
		stretch    bool // The stretch goes on after the report.
	}{
		{"a stretch short of the window goes on", false, 30 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 30_000) }, true},
		{"a pause earns no credit", false, 41 * time.Second, func() answer { return deploy.reportPaused(deploy.credential, playing.ID, 20_000, true) }, false},
		{"a resume from a pause earns none", true, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 30_000) }, false},
		{"a seek earns none", false, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 90_000) }, false},
		{"a report from a player that stood still earns none", false, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 20_000) }, false},
	} {
		seed(each.wasPaused, each.healthyFor)
		if got := each.report(); got.status != http.StatusNoContent {
			t.Fatalf("%s: the report: %d %s", each.name, got.status, got.body)
		}
		if kept() != 1 || (healthy() == 1) != each.stretch {
			t.Errorf("%s: the incident was not kept, or its stretch not left as it should be (goes on: %v)", each.name, each.stretch)
		}
	}
	if strings.Contains(deploy.logs(), `"event":"reset"`) {
		t.Errorf("an incident was forgiven without a whole window played on")
	}

	seed(false, 41*time.Second)
	if got := deploy.report(deploy.credential, playing.ID, 30_000); got.status != http.StatusNoContent {
		t.Fatalf("the report that played on over the window: %d %s", got.status, got.body)
	}
	if forgiven := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
		AND incident_used_ms IS NULL AND incident_at IS NULL AND healthy_since IS NULL`, playing.ID); forgiven != 1 {
		t.Errorf("a playback that played on over a whole window kept its incident")
	}
	if logs := deploy.logs(); strings.Count(logs, `"event":"reset"`) != 1 {
		t.Errorf("the log does not tell once that the incident was forgiven:\n%s", logs)
	}
}

// A conversion that stops making film while its playback is waiting out an
// incident is not ended as fallen behind: the budget decides how long it waits.
// The span it is judged over begins afresh, so a machine that returns is judged
// from its return, as a viewer who paused is.
func TestAReEncodeFallingBehindWhileItsPlaybackWaitsOutAnIncidentIsNotEnded(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Waiting Tide (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Waiting Tide"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 3_000)

	// The report that finds the film spent warns and arms the end, which the next report
	// a piece of time later would carry out, as it does for a playback that waits for nothing.
	deploy.stillLive(playing.ID, position)
	deploy.ageSpan(playing.ID)
	deploy.sql(`UPDATE playbacks SET incident_used_ms = 8000, incident_at = clock_timestamp() WHERE id = $1::uuid`, playing.ID)

	if got := deploy.report(deploy.credential, playing.ID, position); got.status != http.StatusNoContent || endsSoon(got) != "" {
		t.Fatalf("the report of a playback waiting out an incident: %d %q %s, want 204 with no notice", got.status, endsSoon(got), got.body)
	}
	if live := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL AND spent_at IS NULL`, playing.ID); live != 1 {
		t.Errorf("the playback ended, or kept the checkpoint of its spent film, while it waited out an incident")
	}
}

// A job whose ffmpeg stands still for its worker's stall limit is ended for no fault of the film's, and the viewer who
// waited is given a fresh job that makes the piece: the player is told to ask again while it waits, its reports are
// taken, and the playback lives at its place. The film is copied, so nothing says the stall is the film's, and no
// fall behind judges the wait; a re-encode that stalls is the job layer's to prove, where the evidence is its own.
// Seam: ffmpeg is stopped with a signal, as a hung machine's is, once it has made a piece, and is paced at real time
// so that no more is made before it is; the stall limit is the worker's own.
func TestAPlaybackWhoseJobStoodStillOnceIsGivenThePieceByAFreshJob(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)},
		withOptions(rigOptions{workerCores: 2, maxProcs: 4, ffmpegRate: "1"}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	deploy.waitForSegments(playing, names, 1) // The init segment and the first piece; the second is seconds off at real time.
	deploy.stillLive(playing.ID, 0)
	deploy.stopMaking()

	// The player asks for the piece after the last it was given, and asks again as it is told to. Each ask is held,
	// and its viewer reports as a player does while it waits.
	var got answer
	for deadline := time.Now().Add(hangBound); ; {
		got = fetch(t, deploy.base, playing.in(names[2]), nil)
		if got.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			break
		}
		deploy.stillLive(playing.ID, 0)
	}
	if got.status != http.StatusOK {
		t.Fatalf("the piece after a job stood still: %d %s, want it made by a fresh job", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, playing.ID, 4000); got.status != http.StatusNoContent {
		t.Errorf("the report after the piece was made: %d %s", got.status, got.body)
	}
	if kept := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL AND position_ms = 4000`, playing.ID); kept != 1 {
		t.Errorf("the playback ended, or lost its place, while its job stood still")
	}
	if ended := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault = 'worker' AND again`); ended != 1 {
		t.Errorf("%d jobs ended for the worker's fault, want the one that stood still", ended)
	}
}
