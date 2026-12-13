//go:build integration

package playback_test

import (
	"net/http"
	"testing"
	"time"
)

// Criterion 4. An app learns from its report that its playback has ended and
// why: ended by the app, replaced by a ninth on the device, or its device signed
// out. A report on another device's playback opens nothing and ends nothing.
func TestAReportSaysThatThePlaybackEndedAndWhy(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)})
	play := map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()}
	wantLive := func(what string, credential, playbackID string) {
		t.Helper()
		if got := deploy.report(credential, playbackID, 500); got.status != http.StatusNoContent {
			t.Errorf("%s: a report answered %d %s, want 204", what, got.status, got.body)
		}
	}
	wantEnded := func(what string, credential, playbackID string) {
		t.Helper()
		wantRefused(t, what, deploy.report(credential, playbackID, 500), http.StatusGone, "playback-ended", "play-again")
	}

	stopped := deploy.played(deploy.credential, play)
	wantLive("a playback just started", deploy.credential, stopped.ID)
	for range 2 {
		if got := deploy.end(deploy.credential, stopped.ID); got.status != http.StatusNoContent {
			t.Errorf("endPlayback: %d %s, want 204 each time", got.status, got.body)
		}
	}
	wantEnded("a playback the app ended", deploy.credential, stopped.ID)

	oldest := deploy.played(deploy.credential, play)
	other := deploy.signIn()
	wantEnded("another device's playback", other, oldest.ID)
	wantLive("a playback another device reported on", deploy.credential, oldest.ID)

	var newer []playback
	for range 8 {
		newer = append(newer, deploy.played(deploy.credential, play))
	}
	wantEnded("the oldest of nine on a device", deploy.credential, oldest.ID)
	wantLive("the second oldest of nine", deploy.credential, newer[0].ID)

	deploy.signOut(deploy.credential)
	wantRefused(t, "a report from a signed-out device", deploy.report(deploy.credential, newer[0].ID, 500),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
}

// At the cap, a ninth Play ends the playback whose last report is oldest, not
// the one that started first: a long film with a recent report survives a newer
// playback that has gone quiet. Report times are set directly, so no check
// depends on how long the runner takes between Plays.
func TestANinthPlayEndsTheLeastRecentlyReportedPlayback(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)})
	play := map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()}
	longRunning := deploy.played(deploy.credential, play)
	silent := deploy.played(deploy.credential, play)
	deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '10 seconds' WHERE id = $1::uuid`, silent.ID)
	if got := deploy.report(deploy.credential, longRunning.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("keeping the long-running playback live: %d %s", got.status, got.body)
	}
	var others []playback
	for range 6 {
		others = append(others, deploy.played(deploy.credential, play))
	}
	ninth := deploy.played(deploy.credential, play)

	wantRefused(t, "the silent playback", deploy.report(deploy.credential, silent.ID, 0),
		http.StatusGone, "playback-ended", "play-again")
	wantLive := func(what string, id string) {
		t.Helper()
		if got := deploy.report(deploy.credential, id, 0); got.status != http.StatusNoContent {
			t.Errorf("%s after the ninth Play: %d %s", what, got.status, got.body)
		}
	}
	wantLive("the long-running playback", longRunning.ID)
	for _, one := range others {
		wantLive("a playback that was still reporting", one.ID)
	}
	wantLive("the ninth playback", ninth.ID)
}

// Criterion 3 and 4. A playback lives while its app reports, through a long
// pause with no request for the film and a seek after it. Once the app falls
// silent long enough it has ended for good: its link and its reports are
// refused, a later report revives nothing, and Play starts again where the app
// asks, on the same version, with no error.
//
// The seam makes the silence that ends a playback 3 s, in place of 2 minutes.
// What that hides: nothing of the rule; how soon an end reaches a replica is
// proven at production timing by the check of an end. The 30-minute pause
// itself is tried on the players.
func TestASilentPlaybackEndsForGoodAndPlayStartsAgainWhereAsked(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)},
		withOptions(rigOptions{silence: 3 * time.Second}))
	titleID := deploy.filmID("Short Tide")
	started := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	if got := fetch(t, deploy.base, started.Link, map[string]string{"Range": "bytes=0-999"}); got.status != http.StatusPartialContent {
		t.Fatalf("the link: status %d", got.status)
	}

	// Paused for four times the silence, reporting each second and asking for nothing.
	for range 12 {
		if got := deploy.report(deploy.credential, started.ID, 1500); got.status != http.StatusNoContent {
			t.Fatalf("a report while paused: %d %s", got.status, got.body)
		}
		time.Sleep(time.Second)
	}
	if got := fetch(t, deploy.base, started.Link, map[string]string{"Range": "bytes=1000-1999"}); got.status != http.StatusPartialContent {
		t.Errorf("a seek after the pause: status %d, want 206", got.status)
	}

	waitForRefusal(t, deploy.base, started.Link)
	wantRefused(t, "a report after the silence", deploy.report(deploy.credential, started.ID, 1500),
		http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the link after a report came too late", fetch(t, deploy.base, started.Link, nil),
		http.StatusGone, "playback-ended", "play-again")

	var again struct {
		VersionID string `json:"versionId"`
		StartMs   int64  `json:"startMs"`
		Chosen    any    `json:"chosen"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": started.VersionID, "startMs": 1500, "device": phone()}),
		http.StatusCreated, &again)
	if again.VersionID != started.VersionID || again.StartMs != 1500 || again.Chosen != nil {
		t.Errorf("Play again: version %s from %d, chosen %v; want version %s from 1500, as asked", again.VersionID, again.StartMs, again.Chosen, started.VersionID)
	}
}
