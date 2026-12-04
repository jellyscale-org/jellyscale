//go:build integration

package playback_test

import (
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
