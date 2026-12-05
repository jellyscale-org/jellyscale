//go:build integration

package playback_test

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"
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

// One playback can't take what other viewers need: on one replica it has at
// most four sends at once, a fifth ending its oldest, so another viewer is
// served though the replica's connections are few.
//
// The seam makes the replica's connection limit 8. What that hides: nothing;
// the production limit only takes more requests to fill.
func TestOnePlaybackHoldsAtMostFourSendsOnAReplica(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big}, withSeams("JELLYSCALE_TEST_STREAM_MAX_CONNS=8"))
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

// A request on a live link that declares a body it never sends is let go, so
// such requests can't hold the replica's connections; and a viewer whose send
// outlasts the time allowed to read a request still gets every byte.
//
// The seam makes the replica's connection limit 8. What that hides: nothing;
// the production limit only takes more requests to fill. The slow viewer reads
// 1 MiB every half second, so the large film takes longer than the 15 s
// production read timeout.
func TestARequestThatNeverSendsItsDeclaredBodyIsLetGo(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big}, withSeams("JELLYSCALE_TEST_STREAM_MAX_CONNS=8"))
	replica := deploy.streams[0]
	titleID := deploy.filmID("Long Tide")
	held := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	slow := deploy.played(deploy.signIn(), map[string]any{"titleId": titleID, "device": phone()})

	slowRead := openSlow(t, replica, slow.Link, nil).readAtPace(1<<20, 500*time.Millisecond)

	host := replica[len("http://"):]
	declared := []string{"Content-Length: 1000", "Transfer-Encoding: chunked"}
	var stuck []net.Conn
	for index := range 6 {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		request := "GET " + held.Link + " HTTP/1.1\r\nHost: x\r\n" + declared[index%2] + "\r\n\r\n"
		if _, err := conn.Write([]byte(request)); err != nil {
			t.Fatal(err)
		}
		stuck = append(stuck, conn)
	}
	giveUp := time.Now().Add(hangBound)
	for index, conn := range stuck {
		_ = conn.SetReadDeadline(giveUp)
		if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("a request with %q and no body was still held after %v", declared[index%2], hangBound)
		}
	}

	later := deploy.played(deploy.signIn(), map[string]any{"titleId": titleID, "device": phone()})
	if content, whole := openSlow(t, replica, later.Link, nil).readAll(); !whole || digest(content) != digest(big) {
		t.Error("another viewer was not sent their film after the requests without their bodies")
	}
	if got := awaitEnd(t, "a slow read", slowRead); !got.whole || got.sum != digest(big) {
		t.Error("a viewer reading 1 MiB every half second did not get the whole film")
	}
}

// A flood of connections that never finish a request is evicted, and never a
// film being sent: an accepted link's connection counts as verified on the
// role that serves it.
//
// The seam makes the replica's connection limit 8. What that hides: nothing;
// the production limit only takes more connections to fill.
func TestAFloodOfUnfinishedRequestsNeverDropsAFilmBeingSent(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big}, withSeams("JELLYSCALE_TEST_STREAM_MAX_CONNS=8"))
	replica := deploy.streams[0]
	started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Long Tide"), "device": phone()})
	playing := openSlow(t, replica, started.Link, nil)

	host := replica[len("http://"):]
	var flood []net.Conn
	for range 20 {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := conn.Write([]byte("GET /api/stream/v1/playbacks/")); err != nil {
			t.Fatal(err)
		}
		flood = append(flood, conn)
	}
	// The replica accepts connections in order, so once a later request is
	// answered it has taken in the whole flood.
	if got := fetch(t, replica, unknownLink(t), nil); got.status != http.StatusGone {
		t.Fatalf("a request after the flood: %d %s", got.status, got.body)
	}
	// The limit is in force: the replica has already closed the oldest unfinished
	// connection to admit later ones. The second only bounds a read that would
	// otherwise wait for the header timeout (10 s), which also closes it.
	_ = flood[0].SetReadDeadline(time.Now().Add(time.Second))
	if _, err := flood[0].Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the oldest unfinished connection was still open after the flood (read: %v); the connection limit is not in force", err)
	}
	if content, whole := playing.readAll(); !whole || digest(content) != digest(big) {
		t.Error("the film being sent was dropped for a flood of unfinished requests")
	}
}
