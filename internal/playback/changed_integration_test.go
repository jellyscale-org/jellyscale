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
// claiming more than that the file changed or is gone.
func TestAFilmReplacedOrRemovedWhilePlayingEndsItsPlaybackAndTheReportSaysWhy(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Swap Tide (2004).mkv": clip(t, ".mkv", "red", 180),
		"Gone Tide (2004).mkv": clip(t, ".mkv", "green", 180),
	})
	swapped := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Swap Tide"), "device": phone()})
	removed := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Gone Tide"), "device": phone()})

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
}
