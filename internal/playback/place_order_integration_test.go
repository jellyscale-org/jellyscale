//go:build integration

package playback_test

import (
	"bytes"
	"fmt"
	"math"
	"net"
	"net/http"
	"sync"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// longFilm is a 20 s H.264 film with AAC sound, 180 pixels tall: long enough for
// places a few seconds apart, all before the last 5 %. Two colours are two films.
func longFilm(t *testing.T, color string) []byte {
	t.Helper()
	return made(t, ".mkv", "-f", "lavfi", "-i", "color=c="+color+":size=320x180:rate=24:duration=20",
		"-f", "lavfi", "-i", "sine=duration=20", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
}

// pause reports a position as a paused player does, and fails unless it is taken.
func (deploy *rig) pause(credential, playbackID string, positionMs int64) {
	deploy.t.Helper()
	got := deploy.send(http.MethodPost, "/api/v1/playbacks/"+playbackID+"/reports", credential,
		map[string]any{"positionMs": positionMs, "paused": true})
	if got.status != http.StatusNoContent {
		deploy.t.Fatalf("a paused report of %d: %d %s, want 204", positionMs, got.status, got.body)
	}
}

// apiThrough starts another api role whose database is reached through proxy,
// and sends the front's api requests to it from then on.
func (deploy *rig) apiThrough(proxy *testenv.DBProxy) {
	deploy.t.Helper()
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		deploy.t.Fatal(err)
	}
	lines := servertest.WithSetting(deploy.t, deploy.lines, "database.host", host)
	lines = servertest.WithSetting(deploy.t, lines, "database.port", port)
	api, address := servertest.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, lines))
	deploy.outputs = append(deploy.outputs, api.Out())
	deploy.front.route(deploy.t, address, deploy.streams[0])
}

// reportsInFlight sends the first report through an api of its own whose first
// write of a place is held before it reaches Postgres, then the second, and waits
// until the second has either answered or waits behind the first for its
// playback's row. Then meanwhile runs, if given, and the first goes on. Both
// reports must be taken.
func (deploy *rig) reportsInFlight(first, second func() answer, meanwhile func()) {
	deploy.t.Helper()
	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	deploy.apiThrough(proxy)
	arrived, until := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(until) })
	deploy.t.Cleanup(release)
	proxy.OnStatement(func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO places")) },
		func() {
			close(arrived)
			<-until
		}, nil)

	answers := make(chan answer, 1)
	go func() { answers <- first() }()
	<-arrived
	seconds := make(chan answer, 1)
	go func() { seconds <- second() }()
	var secondAnswer *answer
	servertest.WaitUntil(deploy.t, "the second report to answer or wait behind the first", func() bool {
		select {
		case got := <-seconds:
			secondAnswer = &got
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND query LIKE '%playbacks%'`, deploy.db.Name) > 0
	})
	if meanwhile != nil {
		meanwhile()
	}
	release()
	firstAnswer := <-answers
	if secondAnswer == nil {
		got := <-seconds
		secondAnswer = &got
	}
	for what, got := range map[string]answer{"the first report": firstAnswer, "the second report": *secondAnswer} {
		if got.status != http.StatusNoContent {
			deploy.t.Errorf("%s: %d %s, want 204", what, got.status, got.body)
		}
	}
}

// Two reports from one playback in flight at once land in the order the
// database took them: the place is the second's.
func TestTwoReportsInFlightAtOnceLeaveThePlaceTheDatabaseTookLast(t *testing.T) {
	content := longFilm(t, "olive")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})

	deploy.reportsInFlight(
		func() answer { return deploy.report(deploy.credential, watching.ID, start+4000) },
		func() answer { return deploy.report(deploy.credential, watching.ID, start+8000) }, nil)
	deploy.wantStart("after two reports at once", deploy.signIn(), titleID, "", start+8000)
}

// A rewind to where the playback started, sent while the move it rewinds is
// still in flight, is the place: it moves from where the database took the
// move to, not from where the playback was before.
func TestARewindInFlightBehindTheMoveItRewindsIsThePlace(t *testing.T) {
	content := longFilm(t, "olive")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})

	deploy.reportsInFlight(
		func() answer { return deploy.report(deploy.credential, watching.ID, start+8000) },
		func() answer { return deploy.report(deploy.credential, watching.ID, start) }, nil)
	deploy.wantStart("after a rewind the database took last", deploy.signIn(), titleID, "", start)
}

// A report's time is read once it holds its playback's row: a report that
// waited for the row is newer than another device's move made while it waited.
func TestAReportThatWaitedForItsPlaybackIsNewerThanAMoveMadeMeanwhile(t *testing.T) {
	content := longFilm(t, "navy")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	play := map[string]any{"titleId": titleID, "device": phone()}
	tv, other := deploy.credential, deploy.signIn()
	tvPlayback := deploy.played(tv, play)
	otherPlayback := deploy.played(other, play)

	deploy.reportsInFlight(
		func() answer { return deploy.report(tv, tvPlayback.ID, start+4000) },
		func() answer { return deploy.report(tv, tvPlayback.ID, start+8000) },
		func() { deploy.reached(other, otherPlayback.ID, start+12000) })
	deploy.wantStart("after the report that waited for its playback", deploy.signIn(), titleID, "", start+8000)
}

// A report held before it takes its playback's row cannot let another device's
// move win. The move's time is when the row write takes the row, after that wait,
// so the delayed report's place is the newer one.
func TestARowWriteAfterAnotherDevicesMoveIsTheNewestPlace(t *testing.T) {
	content := longFilm(t, "olive")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	play := map[string]any{"titleId": titleID, "device": phone()}
	tv, other := deploy.credential, deploy.signIn()
	watching := deploy.played(tv, play)
	otherPlayback := deploy.played(other, play)

	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	replica := deploy.apiReplica(proxy)
	held := make(chan struct{})
	var once sync.Once
	release := proxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("device_id = $2::uuid FOR UPDATE")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	reported := make(chan answer, 1)
	go func() { reported <- reportTo(t, replica, tv, watching.ID, start+8000) }()
	<-held
	deploy.reached(other, otherPlayback.ID, start+4000)
	release()
	if got := <-reported; got.status != http.StatusNoContent {
		t.Fatalf("the delayed report: %d %s, want 204", got.status, got.body)
	}
	deploy.wantStart("after the delayed report", deploy.signIn(), titleID, "", start+8000)
}

// The newest move wins, whichever device made it. A place reached on the TV is
// where the phone starts; the TV, paused, goes on reporting where it stopped and
// never pulls the place back from the phone that carried on; and a report the TV
// sends after its playback ended doesn't either.
func TestTheNewestMoveWinsWhicheverDeviceMadeIt(t *testing.T) {
	content := longFilm(t, "navy")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	play := map[string]any{"titleId": titleID, "device": phone()}
	tv, phoneCredential := deploy.credential, deploy.signIn()

	t.Run("paused", func(t *testing.T) {
		watching := deploy.played(tv, play)
		deploy.reached(tv, watching.ID, start+5000)
		deploy.pause(tv, watching.ID, start+5000)
		carried := deploy.played(phoneCredential, play)
		if carried.StartMs != start+5000 {
			t.Errorf("the phone starts at %d, want the TV's place %d", carried.StartMs, start+5000)
		}
		deploy.reached(phoneCredential, carried.ID, start+9000)
		for range 3 {
			deploy.pause(tv, watching.ID, start+5000)
		}
		deploy.wantStart("after the paused TV reported again", tv, titleID, "", start+9000)
		deploy.end(tv, watching.ID)
		deploy.end(phoneCredential, carried.ID)
	})

	t.Run("late", func(t *testing.T) {
		watching := deploy.played(tv, play)
		deploy.reached(tv, watching.ID, start+3000)
		if got := deploy.end(tv, watching.ID); got.status != http.StatusNoContent {
			t.Fatalf("endPlayback: %d %s", got.status, got.body)
		}
		carried := deploy.played(phoneCredential, play)
		if carried.StartMs != start+3000 {
			t.Errorf("the phone starts at %d, want the TV's place %d", carried.StartMs, start+3000)
		}
		deploy.reached(phoneCredential, carried.ID, start+7000)
		wantRefused(t, "the TV's late report", deploy.report(tv, watching.ID, start+5000),
			http.StatusGone, "playback-ended", "play-again")
		deploy.wantStart("after the TV's late report", tv, titleID, "", start+7000)
	})
}

// Each person has their own place in a title, and a report on another person's
// playback is refused and moves neither place.
func TestEachPersonStartsAtTheirOwnPlace(t *testing.T) {
	content := longFilm(t, "teal")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	play := map[string]any{"titleId": titleID, "device": phone()}
	mine, theirs := deploy.credential, deploy.signInSecondPerson()

	myPlayback := deploy.played(mine, play)
	deploy.reached(mine, myPlayback.ID, start+4000)
	theirPlayback := deploy.played(theirs, play)
	if theirPlayback.StartMs != start {
		t.Errorf("the second person starts at %d, want the beginning %d", theirPlayback.StartMs, start)
	}
	deploy.reached(theirs, theirPlayback.ID, start+9000)

	wantRefused(t, "a report on the other person's playback", deploy.report(mine, theirPlayback.ID, start+15000),
		http.StatusGone, "playback-ended", "play-again")
	deploy.wantStart("the first person", mine, titleID, "", start+4000)
	deploy.wantStart("the second person", theirs, titleID, "", start+9000)
}

// A position more than 48 hours past the film's first moment, or the largest
// integer, is refused as invalid and changes neither the place nor the
// playback; on another device's playback it is playback-ended. A position just
// past the film's stored end keeps the playback live and is its end: Play then
// starts at the beginning.
func TestAnImpossiblePositionChangesNothingAndOnePastTheEndIsTheEnd(t *testing.T) {
	content := longFilm(t, "maroon")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	length := deploy.onlyVersion(titleID).LengthMs
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, start+6000)

	const twoDays = 48 * 60 * 60 * 1000
	for _, position := range []int64{start + twoDays + 1, math.MaxInt64} {
		what := fmt.Sprintf("a report of %d", position)
		wantRefused(t, what, deploy.report(deploy.credential, watching.ID, position),
			http.StatusBadRequest, "invalid-request", "update-app")
		wantRefused(t, what+" on another device's playback", deploy.report(deploy.signIn(), watching.ID, position),
			http.StatusGone, "playback-ended", "play-again")
		if got := deploy.count("SELECT count(*) FROM playbacks WHERE id = $1 AND position_ms = $2", watching.ID, start+6000); got != 1 {
			t.Errorf("after %s the playback's position moved", what)
		}
		deploy.wantStart("after "+what, deploy.signIn(), titleID, "", start+6000)
	}

	deploy.reached(deploy.credential, watching.ID, start+length+500)
	deploy.reached(deploy.credential, watching.ID, start+length+500)
	deploy.wantStart("after a position past the end", deploy.signIn(), titleID, "", start)
}

// A position before the film's first moment, as a player that counts from zero
// sends for a film whose own clock starts before it, is taken as the film's
// beginning: the report keeps the playback live and moves the place there.
func TestAPositionBeforeTheFilmsFirstMomentIsItsBeginning(t *testing.T) {
	content := longFilm(t, "maroon")
	deploy := started(t, map[string][]byte{"Tide Race (2004).mkv": content})
	titleID := deploy.filmID("Tide Race")
	start := startOf(t, content)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, start+6000)

	deploy.reached(deploy.credential, watching.ID, start-1000)
	deploy.pause(deploy.credential, watching.ID, start-1000)
	deploy.wantStart("after a position before the film's first moment", deploy.signIn(), titleID, "", start)
}
