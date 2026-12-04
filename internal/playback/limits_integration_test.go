//go:build integration

package playback_test

import (
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv"
)

// Criterion 3. A film isn't cut off only because sending it takes long: a viewer
// who reads slowly gets every byte, and a client that stops reading is cut.
//
// The seams make the connection's total write limit 1 s and the progress
// deadline 2 s, so a slow read outlasts the total many times over. What that
// hides: nothing of the production values themselves, which only scale the same
// two deadlines.
func TestASlowViewerGetsTheWholeFilmAndOneThatStopsReadingIsCut(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big},
		withSeams("JELLYSCALE_TEST_STREAM_WRITE_TIMEOUT=1s", "JELLYSCALE_TEST_SEND_PROGRESS=2s"))
	replica := deploy.streams[0]
	started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Long Tide"), "device": phone()})

	slow := openSlow(t, replica, started.Link, nil)
	got := awaitEnd(t, "a slow read", slow.readAtPace(2<<20, 500*time.Millisecond))
	if !got.whole || got.sum != digest(big) {
		t.Error("a viewer reading 2 MiB every half second did not get the whole film")
	}

	stalled := openSlow(t, replica, started.Link, nil)
	// Five times the progress deadline, in which a right build cuts the send.
	time.Sleep(10 * time.Second)
	if _, whole := stalled.readAll(); whole {
		t.Error("a client that stopped reading was never cut")
	}
}

// Criterion 3. One playback can't take what other viewers need: on one replica
// it has at most four sends at once, a further request ending its oldest, so
// another viewer is served though the replica's connections are few.
//
// The seam makes the replica's connection limit 6. What that hides: nothing; the
// production limit only takes more requests to fill.
func TestOnePlaybackHoldsAtMostFourSendsOnAReplica(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big}, withSeams("JELLYSCALE_TEST_STREAM_MAX_CONNS=6"))
	replica := deploy.streams[0]
	titleID := deploy.filmID("Long Tide")
	greedy := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	other := deploy.played(deploy.signIn(), map[string]any{"titleId": titleID, "device": phone()})

	// Each send stays open, its client reading nothing, until the check reads it.
	var sends []*slowClient
	for range 10 {
		sends = append(sends, openSlow(t, replica, greedy.Link, map[string]string{"Range": "bytes=0-"}))
	}
	if content, whole := openSlow(t, replica, other.Link, nil).readAll(); !whole || digest(content) != digest(big) {
		t.Error("another viewer was not sent their film beside a playback that asked ten times")
	}
	for index, send := range sends {
		_, whole := send.readAll()
		if want := index >= 6; whole != want {
			t.Errorf("send %d of 10 whole: %v, want %v (the four newest whole, the older cut)", index+1, whole, want)
		}
	}
}

// Criterion 3. The limits on people who aren't signed in still hold: links no
// replica has checked wait for a few lookups at a time and are refused as too
// busy when none comes free, while a link already accepted is served without one.
//
// The seams make the wait for a lookup 1 s and keep an accepted link's answer
// fresh for ten minutes, so it stays fresh while the database is held. What that
// hides: how soon an end reaches a replica, which the check of an end proves at
// production timing.
func TestUnknownLinksWaitForALookupAndNeverDelayAnAcceptedLink(t *testing.T) {
	deploy := started(t, map[string][]byte{"Short Tide (2004).mkv": clip(t, ".mkv", "red", 180)},
		withSeams("JELLYSCALE_TEST_LINK_LOOKUP_WAIT=1s", "JELLYSCALE_TEST_PLAYBACK_RECHECK=10m"))
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	replica := deploy.streamThrough(proxy)
	started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Short Tide"), "device": phone()})
	if got := fetch(t, replica, started.Link, map[string]string{"Range": "bytes=0-99"}); got.status != http.StatusPartialContent {
		t.Fatalf("the link before the flood: status %d", got.status)
	}

	// The database answers nothing, so each lookup holds its slot until Release.
	proxy.Hold()
	t.Cleanup(proxy.Release)
	const flood, slots = 30, 8
	answers := make(chan answer, flood)
	var mu sync.Mutex
	answered := 0
	for range flood {
		link := unknownLink(t)
		go func() {
			got := fetchFromAnother(replica, link)
			mu.Lock()
			answered++
			mu.Unlock()
			answers <- got
		}()
	}
	waitFor(t, "every link without a lookup slot to be answered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return answered >= flood-slots
	})
	if got := fetch(t, replica, started.Link, map[string]string{"Range": "bytes=100-199"}); got.status != http.StatusPartialContent {
		t.Errorf("an accepted link during the flood: status %d %s, want 206", got.status, got.body)
	}
	mu.Lock()
	early := answered
	mu.Unlock()
	proxy.Release()

	busy, ended := 0, 0
	for range flood {
		got := <-answers
		switch got.status {
		case http.StatusTooManyRequests:
			wantRefused(t, "a link with no lookup slot", got, http.StatusTooManyRequests, "too-busy", "retry")
			busy++
		case http.StatusGone:
			ended++
		default:
			t.Errorf("an unknown link: %d %s", got.status, got.body)
		}
	}
	if early != flood-slots || busy != flood-slots || ended != slots {
		t.Errorf("with the database held, %d of %d unknown links were answered (%d too busy, %d refused once it answered); want %d too busy and %d looked up",
			early, flood, busy, ended, flood-slots, slots)
	}
}

// Criterion 3 (the task's notes: a film's requests count as verified on the role
// that serves them). A flood of connections that never finish a request is
// evicted, and never a film being sent.
//
// The seam makes the replica's connection limit 8. What that hides: nothing; the
// production limit only takes more connections to fill.
func TestAFloodOfUnfinishedRequestsNeverDropsAFilmBeingSent(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big}, withSeams("JELLYSCALE_TEST_STREAM_MAX_CONNS=8"))
	replica := deploy.streams[0]
	started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Long Tide"), "device": phone()})
	playing := openSlow(t, replica, started.Link, nil)

	host := replica[len("http://"):]
	for range 20 {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := conn.Write([]byte("GET /api/stream/v1/playbacks/")); err != nil {
			t.Fatal(err)
		}
	}
	// The replica accepts connections in order, so once a later request is answered
	// it has taken in the whole flood.
	if got := fetch(t, replica, unknownLink(t), nil); got.status != http.StatusGone {
		t.Fatalf("a request after the flood: %d %s", got.status, got.body)
	}
	if content, whole := playing.readAll(); !whole || digest(content) != digest(big) {
		t.Error("the film being sent was dropped for a flood of unfinished requests")
	}
}

// fetchFromAnother is fetch for a goroutine of the check's own, which can't end
// the check: a request that gets no answer is answered status 0.
func fetchFromAnother(base, link string) answer {
	response, err := appClient.Get(base + link)
	if err != nil {
		return answer{body: []byte(err.Error())}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return answer{body: []byte(err.Error())}
	}
	return answer{status: response.StatusCode, header: response.Header, body: body}
}

// waitFor waits for a state the check's own requests reach. Only a hang ends it.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(hangBound)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %v", what, hangBound)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
