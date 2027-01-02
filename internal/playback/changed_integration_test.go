//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// A film whose file is replaced while it plays, or removed, is not sent: its
// link is refused as any ended one is, and the app's report says why, without
// claiming more than that the file changed or is gone. The operator's counters
// name the kind of app the ends and refusals were for.
func TestAFilmReplacedOrRemovedWhilePlayingEndsItsPlaybackAndTheReportSaysWhy(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Swap Tide (2004).mkv": clip(t, ".mkv", "red", 180),
		"Gone Tide (2004).mkv": clip(t, ".mkv", "green", 180),
	}, withMetrics())
	swapped := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Swap Tide"), "device": phone()})
	removed := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Gone Tide"), "device": phone()})

	// A look that finds a film changed or gone queues a scan, and only a worker runs it. A scan that got in before
	// the second Play would hide the removed film: not found, and so no refusal to count.
	deploy.worker.Terminate()
	deploy.put("Swap Tide (2004).mkv", clip(t, ".mkv", "blue", 360))
	if err := os.Remove(filepath.Join(deploy.films, "Gone Tide (2004).mkv")); err != nil {
		t.Fatal(err)
	}
	for _, each := range []struct {
		name     string
		playback playback
		reason   string
		action   string
	}{
		{"a replaced film", swapped, "film-changed", "play-again"},
		{"a removed film", removed, "film-gone", "reload"},
	} {
		wantRefused(t, each.name+": its link", fetch(t, deploy.base, each.playback.Link, nil), http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, each.name+": its report", deploy.report(deploy.credential, each.playback.ID, 500), http.StatusGone, each.reason, each.action)
	}
	if again := deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Gone Tide"), "device": phone()}); again.status == http.StatusCreated {
		t.Fatalf("a removed film was played again: %s", again.body)
	}
	for name, body := range map[string]string{
		`jellyscale_playback_ended_total{app="android-mobile",cause="film_gone",reason="film-gone"}`: deploy.streamMetrics(),
		`jellyscale_play_refusals_total{app="android-mobile",cause="film_gone",reason="film-gone"}`:  deploy.apiMetrics(),
	} {
		if got := series(t, body, name); got != 1 {
			t.Errorf("%s = %v, want 1", name, got)
		}
	}
}
