//go:build integration

package playback_test

import (
	"net/http"
	"os/exec"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// placedFilms are a 6 s film whose clock starts at 2 s, 360 tall, and a 4 s film whose clock
// starts at zero, 180 tall: two versions of one title. With them, where each
// version's own clock starts.
func placedFilms(t *testing.T) (films map[string][]byte, lateStart, earlyStart int64) {
	t.Helper()
	late := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=olive:size=640x360:rate=24:duration=6",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-output_ts_offset", "2")
	early := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=navy:size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	films = map[string][]byte{
		"Held Tide (2004)/Held Tide (2004) - 360p.mkv": late,
		"Held Tide (2004)/Held Tide (2004) - 180p.mkv": early,
		"Other Tide (2004).mkv":                        clip(t, ".mkv", "red", 180),
	}
	return films, startOf(t, late), startOf(t, early)
}

// wantStart plays with no start given and fails unless it starts at want. An
// empty versionID leaves the server to choose.
func (deploy *rig) wantStart(what, credential, titleID, versionID string, want int64) {
	deploy.t.Helper()
	request := map[string]any{"titleId": titleID, "device": phone()}
	if versionID != "" {
		request["versionId"] = versionID
	}
	if got := deploy.played(credential, request); got.StartMs != want {
		deploy.t.Errorf("%s: startMs %d, want %d", what, got.StartMs, want)
	}
}

// reached reports a position on a live playback and fails unless it is taken.
func (deploy *rig) reached(credential, playbackID string, positionMs int64) {
	deploy.t.Helper()
	if got := deploy.report(credential, playbackID, positionMs); got.status != http.StatusNoContent {
		deploy.t.Fatalf("a report of %d: %d %s, want 204", positionMs, got.status, got.body)
	}
}

// signInSecondPerson lets a second person in and signs a phone of theirs in.
func (deploy *rig) signInSecondPerson() string {
	deploy.t.Helper()
	second := deploy.provider.CreateUser("second", "second@example.test")
	deploy.provider.SetGroupMembers(deploy.group, deploy.person, second)
	first := deploy.person
	deploy.person = second
	defer func() { deploy.person = first }()
	return deploy.signIn()
}

// One place per person and title: what a report says,
// counted from where that version's clock starts, is where Play with no start
// begins on any version of the title and on any of the person's devices. The
// latest report counts, a rewind included. A start asked for wins and is not a
// report. Another title and another person are unmoved.
func TestPlayWithNoStartStartsAtTheViewersPlaceOnWhicheverVersionPlays(t *testing.T) {
	films, late, early := placedFilms(t)
	deploy := started(t, films)
	titleID := deploy.filmID("Held Tide")
	tall, short := deploy.versionOfHeight(titleID, 360), deploy.versionOfHeight(titleID, 180)
	mine := deploy.credential

	watching := deploy.played(mine, map[string]any{"titleId": titleID, "versionId": tall, "device": phone()})
	deploy.reached(mine, watching.ID, late+3500)
	if got := deploy.send(http.MethodPost, "/api/v1/playbacks/"+watching.ID+"/reports", mine,
		map[string]any{"positionMs": late + 2000, "paused": true}); got.status != http.StatusNoContent {
		t.Fatalf("a report after rewinding, paused: %d %s", got.status, got.body)
	}

	deploy.wantStart("the version watched", mine, titleID, tall, late+2000)
	deploy.wantStart("the other version", mine, titleID, short, early+2000)
	deploy.wantStart("no version named", mine, titleID, "", late+2000)

	asked := deploy.played(mine, map[string]any{"titleId": titleID, "versionId": short, "startMs": early, "device": phone()})
	if asked.StartMs != early {
		t.Errorf("asked to start from the beginning: startMs %d, want %d", asked.StartMs, early)
	}
	deploy.wantStart("after a start nobody reported", mine, titleID, short, early+2000)

	deploy.wantStart("the same person's other device", deploy.signIn(), titleID, short, early+2000)
	deploy.wantStart("another title", mine, deploy.filmID("Other Tide"), "", startOf(t, films["Other Tide (2004).mkv"]))
	deploy.wantStart("another person", deploy.signInSecondPerson(), titleID, short, early)

	deploy.reached(mine, asked.ID, early+1500)
	deploy.wantStart("watched on the other version", mine, titleID, tall, late+1500)

	// A position past the shorter version's end is taken as its end.
	length := int64(0)
	for _, version := range deploy.versions(titleID) {
		if version.ID == short {
			length = version.LengthMs
		}
	}
	longer := deploy.played(mine, map[string]any{"titleId": titleID, "versionId": tall, "device": phone()})
	deploy.reached(mine, longer.ID, late+5500)
	deploy.wantStart("a place past this version's end", mine, titleID, short, early+length)

	// A position before the version's clock starts is the start, never before it.
	deploy.reached(mine, longer.ID, 0)
	deploy.wantStart("a position before the clock starts", mine, titleID, short, early)
}

// A playback that stopped reporting leaves its last
// position as the place. A report that arrives after a playback ended, by
// silence or by the app, is still refused and still moves the place, unless the
// device is signed out. A report on another device's playback moves nothing.
//
// The seam makes the silence that ends a playback 3 s, in place of 2 minutes.
// What that hides: nothing of the rule.
func TestAReportJustAfterThePlaybackEndedStillMovesThePlaceUnlessSignedOut(t *testing.T) {
	films, _, early := placedFilms(t)
	deploy := started(t, films, withOptions(rigOptions{silence: 3 * time.Second}))
	titleID := deploy.filmID("Held Tide")
	short := deploy.versionOfHeight(titleID, 180)
	play := map[string]any{"titleId": titleID, "versionId": short, "device": phone()}
	mine, other := deploy.credential, deploy.signIn()
	late := func(what, playbackID string, positionMs int64) {
		t.Helper()
		wantRefused(t, what, deploy.report(mine, playbackID, positionMs), http.StatusGone, "playback-ended", "play-again")
	}

	silent := deploy.played(mine, play)
	deploy.reached(mine, silent.ID, early+1500)
	waitForRefusal(t, deploy.base, silent.Link)
	deploy.wantStart("after a playback that stopped reporting", other, titleID, short, early+1500)
	late("a report after the silence", silent.ID, early+3000)
	deploy.wantStart("after a report that followed the silence", other, titleID, short, early+3000)

	stopped := deploy.played(mine, play)
	if got := deploy.end(mine, stopped.ID); got.status != http.StatusNoContent {
		t.Fatalf("endPlayback: %d %s", got.status, got.body)
	}
	late("a report after the app ended it", stopped.ID, early+1500)
	deploy.wantStart("after a report that followed the end", other, titleID, short, early+1500)

	wantRefused(t, "another device's report", deploy.report(other, stopped.ID, early+500),
		http.StatusGone, "playback-ended", "play-again")
	deploy.wantStart("after another device's report", other, titleID, short, early+1500)

	deploy.signOut(mine)
	wantRefused(t, "a report from a signed-out device", deploy.report(mine, stopped.ID, early+500),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
	deploy.wantStart("after a signed-out device's report", other, titleID, short, early+1500)
}

// A film whose length can't be read, as a Matroska written to a pipe, has no
// known end to hold a start to: the start asked for and the viewer's place are
// kept as they are.
func TestAFilmOfUnknownLengthKeepsTheStartAskedForAndThePlace(t *testing.T) {
	piped, err := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=4", "-f", "lavfi", "-i", "sine=duration=4",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-f", "matroska", "-").Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	deploy := started(t, map[string][]byte{"Open Tide (2004).mkv": piped})
	titleID := deploy.filmID("Open Tide")
	if length := deploy.onlyVersion(titleID).LengthMs; length != 0 {
		t.Fatalf("the film reads a length of %d ms, and this check needs one with none", length)
	}
	asked := startOf(t, piped) + 2000

	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "startMs": asked, "device": phone()})
	if watching.StartMs != asked {
		t.Errorf("asked to start at %d: startMs %d", asked, watching.StartMs)
	}
	deploy.reached(deploy.credential, watching.ID, asked+1500)
	deploy.wantStart("a place in a film of unknown length", deploy.credential, titleID, "", asked+1500)
}

// The viewer's place is kept when the record of the playback that reported it is
// deleted.
//
// The check moves the playback's times back, so the seven days are the
// production value. The seam makes the deletion run every second, in place of
// hourly.
func TestThePlaceOutlivesTheRecordOfItsPlayback(t *testing.T) {
	films, _, early := placedFilms(t)
	deploy := started(t, films, withOptions(rigOptions{deleteEvery: time.Second}))
	titleID := deploy.filmID("Held Tide")
	short := deploy.versionOfHeight(titleID, 180)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "versionId": short, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, early+1500)

	servertest.RunSQL(t, deploy.db.Name, `UPDATE playbacks SET started_at = now() - interval '8 days',
		reported_at = now() - interval '8 days', ended_at = now() - interval '8 days', ended_because = 'ended' WHERE id = $1`, watching.ID)
	servertest.WaitUntil(t, "deletion of the playback's record", func() bool {
		return deploy.count("SELECT count(*) FROM playbacks WHERE id = $1", watching.ID) == 0
	})
	deploy.wantStart("after the playback's record was deleted", deploy.credential, titleID, short, early+1500)
}
