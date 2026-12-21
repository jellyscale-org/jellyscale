//go:build integration

package playback_test

import (
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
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
// answered. A refusal whose hold the budget cannot pay ends the playback at once,
// as the viewer's place it keeps, and says what to do.
// Seam: the budget is 5 s and the hold 1 s, and the incident has spent half a hold less than the budget.
func TestAPlaybackWhoseRecoveryBudgetCannotPayTheNextHoldEndsAtOnceAndKeepsItsPlace(t *testing.T) {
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
		playing.ID, (budget - time.Second/2).Milliseconds())
	last := names[len(names)-1]
	wantRefused(t, "a segment no machine makes, the budget unable to pay the hold", fetch(t, deploy.base, playing.in(last), nil), http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 30_000), http.StatusGone, "conversion-stopped", "play-again")
	if kept := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NOT NULL AND position_ms = 30000`, playing.ID); kept != 1 {
		t.Errorf("the playback did not end at the viewer's place")
	}
	if logs := deploy.logs(); strings.Count(logs, `"event":"exhausted"`) != 1 || !strings.Contains(logs, `"cause":"no worker took its job"`) {
		t.Errorf("the log does not tell once that the budget was spent for no worker taking the job:\n%s", logs)
	}
}

// A made location that fails at once keeps a viewer waiting for the whole hold, and
// that wait is what the playback is charged however soon the refusal came: stalls
// a report interval apart or more, which a playback may have between its healthy
// windows, add up to what the viewer waited, and the ask whose hold the budget
// cannot pay ends the playback at its place.
// Seam: the made location answers 403 once everything is made, which the object
// store's client does not retry, so every refusal comes at once; the hold is 1 s and
// the budget 5 s; an earlier incident is moved back in the row.
func TestAMadeLocationThatFailsAtOnceChargesTheWholeHoldAndEndsWhereNoBudgetIsLeft(t *testing.T) {
	var failing atomic.Bool
	deploy := started(t, map[string][]byte{"Long Tide (2004).mp4": sdr360(t, "navy", 40)},
		withMadeS3Handler(t, func(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy) {
			if failing.Load() {
				http.Error(w, "made location refuses", http.StatusForbidden)
				return
			}
			proxy.ServeHTTP(w, r)
		}),
		withOptions(rigOptions{segmentHold: time.Second, recovery: 5 * time.Second}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	deploy.whole(playing)
	servertest.WaitUntil(t, "every job done, so none is left to fail with the location", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued', 'running')`) == 0
	})
	if got := deploy.report(deploy.credential, playing.ID, 8_000); got.status != http.StatusNoContent {
		t.Fatalf("the report: %d %s", got.status, got.body)
	}
	failing.Store(true)

	// An incident that spent 3.5 s long ago is over: this refusal begins another, and is charged the 1 s it held the viewer.
	deploy.sql(`UPDATE playbacks SET incident_used_ms = 3500, incident_at = clock_timestamp() - interval '30 seconds' WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "a segment the made location fails at once", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusServiceUnavailable, "unavailable", "retry")
	if charged := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL AND incident_used_ms = 4500`, playing.ID); charged != 1 {
		t.Errorf("the refusal was not charged its whole hold: 3.5 s and 1 s make 4.5 s")
	}

	// The incident just charged is open, and the next hold of 1 s is more than the budget has left.
	deploy.sql(`UPDATE playbacks SET incident_used_ms = 4500, incident_at = clock_timestamp() WHERE id = $1::uuid`, playing.ID)
	wantRefused(t, "a segment the made location keeps failing", fetch(t, deploy.base, playing.in(names[1]), nil), http.StatusGone, "playback-ended", "play-again")
	if kept := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NOT NULL AND ended_because = 'conversion-stopped' AND position_ms = 8000`, playing.ID); kept != 1 {
		t.Errorf("the playback did not end at the viewer's place for the conversion having stopped")
	}
	if logs := deploy.logs(); strings.Count(logs, `"event":"started"`) != 1 || strings.Count(logs, `"event":"exhausted"`) != 1 || !strings.Contains(logs, `"cause":"the made location kept failing"`) {
		t.Errorf("the log does not tell once that an incident began and once that the budget was spent for the made location failing:\n%s", logs)
	}
}

// A playback that played on for a whole recovery window at real time is forgiven
// what its incidents spent, and nothing else is: a stretch short of the window,
// a pause, a seek, a resume from a pause, a player that stood still or one that
// fell behind the clock over the stretch earns no credit and ends the stretch,
// or begins it again. The stretch is moved back in the row, as if its reports had
// been made over that time.
func TestAPlaybackThatPlayedOnForAWholeWindowIsForgivenItsIncidentsAndNoOtherIs(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)})
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	// seed leaves the playback's last report 10 s ago at 60 s, and an incident that
	// spent 14 s, whose healthy stretch has lasted healthyFor, over which the
	// position moved by playedFor, to the 70 s the reports that follow find.
	seed := func(wasPaused bool, healthyFor, playedFor time.Duration) {
		t.Helper()
		deploy.sql(`UPDATE playbacks SET paused = $2, reported_at = clock_timestamp() - interval '10 seconds', reported_position_ms = 60000,
			incident_used_ms = 14000, healthy_since = clock_timestamp() - $3::bigint * interval '1 millisecond', healthy_from_ms = 70000 - $4::bigint,
			incident_at = clock_timestamp() - $3::bigint * interval '1 millisecond' - interval '1 second'
			WHERE id = $1::uuid`, playing.ID, wasPaused, healthyFor.Milliseconds(), playedFor.Milliseconds())
	}
	kept := func() int {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL AND incident_used_ms = 14000 AND incident_at IS NOT NULL`, playing.ID)
	}
	// stretch is where the healthy stretch began, -1 for none: its two columns are set together.
	stretch := func() int {
		return deploy.count(`SELECT CASE WHEN num_nonnulls(healthy_since, healthy_from_ms) = 2 THEN healthy_from_ms
			WHEN num_nonnulls(healthy_since, healthy_from_ms) = 0 THEN -1 ELSE -2 END FROM playbacks WHERE id = $1::uuid`, playing.ID)
	}
	for _, each := range []struct {
		name       string
		wasPaused  bool
		healthyFor time.Duration
		playedFor  time.Duration
		report     func() answer
		stretch    int // Where the stretch begins after the report.
	}{
		{"a stretch short of the window goes on", false, 30 * time.Second, 30 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 70_000) }, 40_000},
		{"a pause earns no credit", false, 41 * time.Second, 41 * time.Second, func() answer { return deploy.reportPaused(deploy.credential, playing.ID, 60_000, true) }, -1},
		{"a resume from a pause earns none", true, 41 * time.Second, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 70_000) }, -1},
		{"a seek earns none", false, 41 * time.Second, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 130_000) }, -1},
		{"a report from a player that stood still earns none", false, 41 * time.Second, 41 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 60_000) }, -1},
		{"a player that fell behind the clock over the stretch begins it again", false, 41 * time.Second, 30 * time.Second, func() answer { return deploy.report(deploy.credential, playing.ID, 70_000) }, 70_000},
	} {
		seed(each.wasPaused, each.healthyFor, each.playedFor)
		if got := each.report(); got.status != http.StatusNoContent {
			t.Fatalf("%s: the report: %d %s", each.name, got.status, got.body)
		}
		if kept() != 1 || stretch() != each.stretch {
			t.Errorf("%s: the incident was not kept, or its stretch begins at %d, want %d", each.name, stretch(), each.stretch)
		}
	}
	if strings.Contains(deploy.logs(), `"event":"reset"`) {
		t.Errorf("an incident was forgiven without a whole window played on")
	}

	seed(false, 41*time.Second, 41*time.Second)
	if got := deploy.report(deploy.credential, playing.ID, 70_000); got.status != http.StatusNoContent {
		t.Fatalf("the report that played on over the window: %d %s", got.status, got.body)
	}
	if forgiven := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL
		AND num_nonnulls(incident_used_ms, incident_at, healthy_since, healthy_from_ms) = 0`, playing.ID); forgiven != 1 {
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

// A playback that a report ends as fallen behind is over, and that report forgives
// nothing: the incident stays on its row as it was and no recovery is logged as
// forgiven, though the same report found a whole window played on at real time.
func TestAReEncodeFallingBehindEndsItsPlaybackWithoutForgivingItsIncident(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Waiting Tide (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Waiting Tide"), "device": mp4Browser()})
	position := deploy.stoppedWithAhead(playing, 3_000)

	// The report that finds the film spent warns and arms the end, which the next report carries out.
	deploy.stillLive(playing.ID, position)
	deploy.ageSpan(playing.ID)
	// The incident is over and the viewer played on at real time for a window and a second since it, so
	// a report that did not end the playback would forgive it.
	deploy.sql(`UPDATE playbacks SET reported_at = clock_timestamp() - interval '10 seconds', reported_position_ms = $2::bigint - 10000,
		incident_used_ms = 8000, incident_at = clock_timestamp() - interval '45 seconds',
		healthy_since = clock_timestamp() - interval '41 seconds', healthy_from_ms = $2::bigint - 41000
		WHERE id = $1::uuid`, playing.ID, position)

	wantRefused(t, "the report that ends a conversion fallen behind", deploy.report(deploy.credential, playing.ID, position), http.StatusGone, "conversion-stopped", "play-again")
	if kept := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_because = 'conversion-stopped' AND incident_used_ms = 8000
		AND incident_at IS NOT NULL AND healthy_since IS NOT NULL AND healthy_from_ms IS NOT NULL`, playing.ID); kept != 1 {
		t.Error("the playback that fell behind was not ended with its incident left as it was")
	}
	if strings.Contains(deploy.logs(), `"event":"reset"`) {
		t.Error("the incident of a playback the report ended was logged as forgiven")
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
