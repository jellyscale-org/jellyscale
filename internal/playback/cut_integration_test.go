//go:build integration

package playback_test

import (
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/testenv"
)

// A read at this pace takes about 13 s for the large film (66 MiB): longer than
// the 5 s a right build takes to cut a send, so a send that is never cut ends
// whole, and short enough that one rechecked far less often ends whole too.
const (
	paceChunk = 256 << 10
	pacePause = 50 * time.Millisecond
)

// Criterion 3, at production timing. When a playback ends, or its device is
// signed out, the film being sent stops on every replica, and every replica
// refuses its link from then on.
func TestAnEndOrASignOutStopsTheFilmOnEveryReplica(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big})
	second := deploy.stream(deploy.lines)
	replicas := []string{deploy.streams[0], second}
	titleID := deploy.filmID("Long Tide")

	ends := map[string]func(credential, playbackID string){
		"ended": func(credential, playbackID string) {
			if got := deploy.end(credential, playbackID); got.status != http.StatusNoContent {
				t.Fatalf("endPlayback: %d %s", got.status, got.body)
			}
		},
		"signed out": func(credential, _ string) { deploy.signOut(credential) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			credential := deploy.signIn()
			started := deploy.played(credential, map[string]any{"titleId": titleID, "device": phone()})
			var reads []<-chan paced
			for _, replica := range replicas {
				client := openSlow(t, replica, started.Link, nil)
				if client.status != http.StatusOK {
					t.Fatalf("the link on %s: status %d", replica, client.status)
				}
				reads = append(reads, client.readAtPace(paceChunk, pacePause))
			}
			end(credential, started.ID)
			for index, read := range reads {
				if awaitEnd(t, replicas[index], read).whole {
					t.Errorf("the replica at %s sent the whole film after the playback %s", replicas[index], name)
				}
				wantRefused(t, "the link afterwards on "+replicas[index], fetch(t, replicas[index], started.Link, nil),
					http.StatusGone, "playback-ended", "play-again")
			}
		})
	}
}

// Criterion 3 (the task's notes: a link that can't be checked is refused). With
// the database gone, a replica that never served a link refuses it as
// unavailable, and a film being sent stops at its next check.
func TestALinkThatCannotBeCheckedIsRefused(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big})
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	serving := deploy.streamThrough(proxy)
	fresh := deploy.streamThrough(proxy)
	started := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Long Tide"), "device": phone()})
	client := openSlow(t, serving, started.Link, nil)
	if client.status != http.StatusOK {
		t.Fatalf("the link: status %d", client.status)
	}
	read := client.readAtPace(paceChunk, pacePause)

	proxy.Away()
	t.Cleanup(proxy.Back)
	wantRefused(t, "a link a replica never checked, with the database gone", fetch(t, fresh, started.Link, nil),
		http.StatusServiceUnavailable, "unavailable", "retry")
	if awaitEnd(t, "the film being sent", read).whole {
		t.Error("a replica that could not check the link sent the whole film")
	}
}

// At production timing, while a device plays eight films with four sends each
// on each of two replicas, signing it out stops all sixty-four sends and every
// replica refuses all eight links from then on, while another device's film
// being sent on the same replica is sent whole.
func TestASignOutStopsEveryFilmOfTheDeviceWhileManyPlay(t *testing.T) {
	big := theBigFilm(t)
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": big})
	second := deploy.stream(deploy.lines)
	replicas := []string{deploy.streams[0], second}
	play := map[string]any{"titleId": deploy.filmID("Long Tide"), "device": phone()}

	busy := deploy.signIn()
	var links []string
	var reads []<-chan paced
	for range 8 {
		started := deploy.played(busy, play)
		links = append(links, started.Link)
		for _, replica := range replicas {
			for range 4 {
				client := openSlow(t, replica, started.Link, nil)
				if client.status != http.StatusOK {
					t.Fatalf("the link on %s: status %d", replica, client.status)
				}
				reads = append(reads, client.readAtPace(paceChunk, pacePause))
			}
		}
	}
	// Opened before the sign-out and read only after every send above has ended.
	other := openSlow(t, replicas[0], deploy.played(deploy.credential, play).Link, nil)

	deploy.signOut(busy)
	cut := 0
	for _, read := range reads {
		if !awaitEnd(t, "a send of the signed-out device", read).whole {
			cut++
		}
	}
	if cut != len(reads) {
		t.Errorf("%d of %d sends of the signed-out device were stopped, want all", cut, len(reads))
	}
	for _, link := range links {
		for _, replica := range replicas {
			wantRefused(t, "a link of the signed-out device on "+replica, fetch(t, replica, link, nil),
				http.StatusGone, "playback-ended", "play-again")
		}
	}
	if content, whole := other.readAll(); !whole || digest(content) != digest(big) {
		t.Error("another device's film was not sent whole beside the signed-out device's")
	}
}
