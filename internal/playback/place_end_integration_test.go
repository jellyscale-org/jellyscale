//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// playedRows counts the places of the title marked played, for anyone.
func (deploy *rig) playedRows(titleID string) int {
	deploy.t.Helper()
	return deploy.count("SELECT count(*) FROM places WHERE title_id = $1 AND played_at IS NOT NULL", titleID)
}

// A place in the last 5 % of the film marks it played, and Play then starts at
// the beginning; one just before that line doesn't. A report the finished
// playback sends after its end doesn't bring the place back to before the
// finish. Watched again and stopped part-way, it starts there and stays played.
func TestATitleWatchedToItsEndStartsFromTheBeginningAndStaysPlayed(t *testing.T) {
	content := longFilm(t, "purple")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	length := deploy.onlyVersion(titleID).LengthMs
	line := start + length - length/20
	play := map[string]any{"titleId": titleID, "device": phone()}
	other := deploy.signIn()

	watching := deploy.played(deploy.credential, play)
	deploy.reached(deploy.credential, watching.ID, line-100)
	deploy.wantStart("just before the last 5 %", other, titleID, "", line-100)
	if got := deploy.playedRows(titleID); got != 0 {
		t.Errorf("just before the last 5 %%: %d places marked played, want 0", got)
	}

	deploy.reached(deploy.credential, watching.ID, start+2000)
	deploy.reached(deploy.credential, watching.ID, line+100)
	deploy.wantStart("in the last 5 %", other, titleID, "", start)
	if got := deploy.end(deploy.credential, watching.ID); got.status != http.StatusNoContent {
		t.Fatalf("endPlayback: %d %s", got.status, got.body)
	}
	wantRefused(t, "an earlier report after the finish", deploy.report(deploy.credential, watching.ID, start+5000),
		http.StatusGone, "playback-ended", "play-again")
	deploy.wantStart("after an earlier report that came late", other, titleID, "", start)

	again := deploy.played(deploy.credential, play)
	deploy.reached(deploy.credential, again.ID, start+6000)
	deploy.end(deploy.credential, again.ID)
	deploy.wantStart("watched again part-way", other, titleID, "", start+6000)
	if got := deploy.playedRows(titleID); got != 1 {
		t.Errorf("watched again part-way: %d places marked played, want 1", got)
	}
}

// When two titles become one, each person starts the joined title at the newer
// of their two places, on either id, and a title marked played stays played.
func TestJoinedTitlesKeepEachPersonsNewerPlaceAndThePlayedMark(t *testing.T) {
	older, newer := longFilm(t, "olive"), longFilm(t, "navy")
	deploy := started(t, map[string][]byte{"Join Tide (2004) {tmdb-55}.mkv": older})
	olderID := deploy.filmID("Join Tide")
	deploy.put("Join.Tide.2004.mkv", newer)
	deploy.scan()
	deploy.awaitReading()
	var newerID string
	var list struct {
		Films []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"films"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/films?sort=name&limit=200", deploy.credential, nil), http.StatusOK, &list)
	for _, film := range list.Films {
		if film.Name == "Join Tide" && film.ID != olderID {
			newerID = film.ID
			break
		}
	}
	if newerID == "" {
		t.Fatal("the second Join Tide was not listed")
	}
	start := startOf(t, older)
	length := deploy.onlyVersion(olderID).LengthMs
	mine, theirs := deploy.credential, deploy.signInSecondPerson()
	place := func(credential, titleID string, positionMs int64) {
		t.Helper()
		watching := deploy.played(credential, map[string]any{"titleId": titleID, "device": phone()})
		deploy.reached(credential, watching.ID, positionMs)
		deploy.end(credential, watching.ID)
	}

	place(mine, olderID, start+length-100)
	place(mine, newerID, start+7000)
	place(theirs, newerID, start+4000)
	place(theirs, olderID, start+9000)

	if err := os.Rename(filepath.Join(deploy.films, "Join.Tide.2004.mkv"),
		filepath.Join(deploy.films, "Join.Tide.2004 {tmdb-55}.mkv")); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	deploy.awaitReading()
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND merged_into = $2", newerID, olderID); got != 1 {
		t.Fatal("the fixture's two films were not joined")
	}

	for _, id := range []string{olderID, newerID} {
		deploy.wantStart("the first person, on "+id, mine, id, "", start+7000)
		deploy.wantStart("the second person, on "+id, theirs, id, "", start+9000)
	}
	if got := deploy.playedRows(olderID); got != 1 {
		t.Errorf("after the join: %d places of the older title marked played, want 1", got)
	}
}

// A finish that loses the order to another device's move still marks the
// title played, and the place stays the newer move: a finishing report that
// arrives after its playback ended, and one whose write was held before it
// reached Postgres until the other device's move was taken.
func TestAFinishThatLosesTheOrderStillMarksThePlayed(t *testing.T) {
	late, held := longFilm(t, "olive"), longFilm(t, "navy")
	deploy := started(t, map[string][]byte{"Late Race (2004).mkv": late, "Held Race (2004).mkv": held})
	play := func(titleID string) map[string]any { return map[string]any{"titleId": titleID, "device": phone()} }
	tv, other := deploy.credential, deploy.signIn()

	lateID := deploy.filmID("Late Race")
	start, length := startOf(t, late), deploy.onlyVersion(lateID).LengthMs
	tvPlayback := deploy.played(tv, play(lateID))
	deploy.reached(tv, tvPlayback.ID, start+12000)
	deploy.end(tv, tvPlayback.ID)
	otherPlayback := deploy.played(other, play(lateID))
	deploy.reached(other, otherPlayback.ID, start+3000)
	wantRefused(t, "the TV's late finishing report", deploy.report(tv, tvPlayback.ID, start+length),
		http.StatusGone, "playback-ended", "play-again")
	deploy.wantStart("after a late finish", other, lateID, "", start+3000)
	if got := deploy.playedRows(lateID); got != 1 {
		t.Errorf("after a late finish: %d places marked played, want 1", got)
	}

	heldID := deploy.filmID("Held Race")
	start, length = startOf(t, held), deploy.onlyVersion(heldID).LengthMs
	tvPlayback = deploy.played(tv, play(heldID))
	otherPlayback = deploy.played(other, play(heldID))
	deploy.reportsInFlight(
		func() answer { return deploy.report(tv, tvPlayback.ID, start+length-100) },
		func() answer { return deploy.report(other, otherPlayback.ID, start+5000) }, nil)
	deploy.wantStart("after a finish held behind another device's move", other, heldID, "", start+5000)
	if got := deploy.playedRows(heldID); got != 1 {
		t.Errorf("after a finish held behind another device's move: %d places marked played, want 1", got)
	}
}

// Reaching the last 5 % finishes the title however short the move: a report
// that crosses the line by less than a second, and a report where Play
// resumed, at a place another version left inside this version's last 5 %.
func TestReachingTheLast5PercentFinishesTheTitleHoweverShortTheMove(t *testing.T) {
	films, late, early := placedFilms(t)
	deploy := started(t, films)
	titleID := deploy.filmID("Held Tide")
	tall, short := deploy.versionOfHeight(titleID, 360), deploy.versionOfHeight(titleID, 180)
	lengths := map[string]int64{}
	for _, version := range deploy.versions(titleID) {
		lengths[version.ID] = version.LengthMs
	}
	other := deploy.signIn()

	inShortsEnd := lengths[short] - 100
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "versionId": tall, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, late+inShortsEnd)
	deploy.end(deploy.credential, watching.ID)
	resumed := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "versionId": short, "device": phone()})
	if resumed.StartMs != early+inShortsEnd {
		t.Fatalf("the shorter version resumes at %d, want %d", resumed.StartMs, early+inShortsEnd)
	}
	deploy.pause(deploy.credential, resumed.ID, early+inShortsEnd)
	deploy.wantStart("after a report where Play resumed in the last 5 %", other, titleID, short, early)
	if got := deploy.playedRows(titleID); got != 1 {
		t.Errorf("after a report where Play resumed in the last 5 %%: %d places marked played, want 1", got)
	}
	deploy.end(deploy.credential, resumed.ID)

	line := lengths[tall] - lengths[tall]/20
	crossing := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "versionId": tall, "device": phone()})
	deploy.reached(deploy.credential, crossing.ID, late+line-500)
	deploy.reached(deploy.credential, crossing.ID, late+line+400)
	deploy.wantStart("after crossing into the last 5 % by less than a second", other, titleID, tall, late)
}
