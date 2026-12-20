//go:build integration

package playback_test

import (
	"net/http"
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
}
