//go:build integration

package playback_test

import (
	"net/http"
	"testing"
)

// A viewer keeps watching when another viewer starts, seeks and stops: after each, the first viewer's report is
// answered as playing (never conversion-stopped), its next pieces arrive in order with no gap, none of its jobs is
// cancelled, and no conversion is logged as fallen behind. The second viewer's play fits beside the first's on two
// workers, so it is admitted and plays.
func TestAnotherViewerStartingSeekingAndStoppingNeverEndsMyPlayback(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"First Film (2004).mp4":  sdr360(t, "navy", 80),
		"Second Film (2004).mp4": sdr360(t, "olive", 80),
	}, withOptions(rigOptions{workerCores: 4}))
	deploy.anotherWorker(workerOptions{cores: 4})

	first := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("First Film"), "device": mp4Browser()})
	firstNames := deploy.segmentNames(first)
	deploy.waitForSegments(first, firstNames, 2)
	// Every job so far is the first viewer's.
	mine := `spec_hash IN (SELECT spec_hash FROM transcode_jobs WHERE id = (SELECT min(id) FROM transcode_jobs))`
	fellBehind := deploy.countLog("fell behind real time")
	next, position := 3, int64(0)
	stillWatching := func(step string) {
		t.Helper()
		if ans := deploy.report(deploy.credential, first.ID, position); ans.status != http.StatusNoContent {
			t.Fatalf("after the other viewer's %s the first viewer's report answered %d %s", step, ans.status, ans.body)
		}
		for end := next + 2; next < end; next++ {
			if got := deploy.segment(first, firstNames[next]); got.status != http.StatusOK {
				t.Fatalf("after the other viewer's %s the first viewer's piece %d: %d %s", step, next, got.status, got.body)
			}
		}
		position += 8000
		if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'cancelled' AND ` + mine); n != 0 {
			t.Errorf("after the other viewer's %s %d of the first viewer's jobs were cancelled", step, n)
		}
		if got := deploy.countLog("fell behind real time"); got != fellBehind {
			t.Errorf("after the other viewer's %s a conversion was logged as fallen behind", step)
		}
	}

	other := deploy.signInSecondPerson()
	second := deploy.playedConvertedAs(other, map[string]any{"titleId": deploy.filmID("Second Film"), "device": mp4Browser()})
	secondNames := deploy.segmentNames(second)
	if got := deploy.segment(second, secondNames[1]); got.status != http.StatusOK {
		t.Fatalf("the other viewer's first piece: %d %s", got.status, got.body)
	}
	stillWatching("start")

	if got := deploy.segment(second, secondNames[15]); got.status != http.StatusOK {
		t.Fatalf("the other viewer's piece after its seek: %d %s", got.status, got.body)
	}
	stillWatching("seek")

	if got := deploy.end(other, second.ID); got.status != http.StatusNoContent {
		t.Fatalf("the other viewer's stop: %d %s", got.status, got.body)
	}
	stillWatching("stop")
}
