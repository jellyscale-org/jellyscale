//go:build integration

package playback_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A playback's record is deleted seven days after it ended, or after it fell
// silent if its end was never recorded; a live one, and one that ended or fell
// silent less than seven days ago, are kept. The link and the reports of a
// deleted playback stay refused as any ended one is.
//
// The check moves its playbacks' times back, so the seven days are the
// production value. The seams make the deletion run every second, in place of
// hourly, and the silence one hour, so that the silent playback kept is an hour
// inside the seven days rather than two minutes. What that hides: that the
// deletion runs hourly in production, which reviewers read.
func TestAPlaybackRecordIsDeletedSevenDaysAfterItEnded(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)},
		withSeams("JELLYSCALE_TEST_PLAYBACK_DELETE_EVERY=1s", "JELLYSCALE_TEST_PLAYBACK_SILENCE=1h"))
	play := map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()}
	backdated := func(times string) playback {
		t.Helper()
		started := deploy.played(deploy.credential, play)
		servertest.RunSQL(t, deploy.db.Name, "UPDATE playbacks SET started_at = now() - interval '8 days', "+times+" WHERE id = $1", started.ID)
		return started
	}
	endedLongAgo := backdated("reported_at = now() - interval '7 days 2 hours', ended_at = now() - interval '7 days 1 hour', ended_because = 'ended'")
	endedLately := backdated("reported_at = now() - interval '7 days 2 hours', ended_at = now() - interval '6 days 23 hours', ended_because = 'ended'")
	// Silent with no end recorded: it ended an hour, the silence, after its last report.
	silentLongAgo := backdated("reported_at = now() - interval '7 days 2 hours'")
	silentLately := backdated("reported_at = now() - interval '7 days 30 minutes'")
	live := deploy.played(deploy.credential, play)

	kept := func(started playback) bool {
		return deploy.count("SELECT count(*) FROM playbacks WHERE id = $1", started.ID) == 1
	}
	servertest.WaitUntil(t, "deletion of the playbacks that ended over seven days ago", func() bool {
		return !kept(endedLongAgo) && !kept(silentLongAgo)
	})
	for what, started := range map[string]playback{
		"a playback that ended 6 days 23 hours ago":       endedLately,
		"a playback that fell silent 6 days 23 hours ago": silentLately,
		"a live playback": live,
	} {
		if !kept(started) {
			t.Errorf("%s was deleted", what)
		}
	}
	for what, started := range map[string]playback{"ended": endedLongAgo, "silent": silentLongAgo} {
		wantRefused(t, "the link of a deleted "+what+" playback", fetch(t, deploy.base, started.Link, nil),
			http.StatusGone, "playback-ended", "play-again")
		wantRefused(t, "a report on a deleted "+what+" playback", deploy.report(deploy.credential, started.ID, 500),
			http.StatusGone, "playback-ended", "play-again")
	}
}
