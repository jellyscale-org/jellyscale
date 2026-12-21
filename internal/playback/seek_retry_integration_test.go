//go:build integration

package playback_test

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// A viewer seeks once, and its player asks again for what it is told to ask again for: the segment it asked for
// before the seek and the one it seeked to, each as often as the answer says. Where no machine takes the job, the
// playback still ends and its report says so. The asks again are no seek: they must not keep replacing the one job
// that would be refused for want of a machine, each cancelled before it has waited for one. Seam: the hold is 4 s, a
// job waits 3 s for a machine and the budget is 6 s, where the seek's wait and a player's pause are well within the
// wait for a machine; they hide nothing but the length of it.
func TestAPlayerThatAsksAgainForBothSeekedSegmentsStillHasItsPlaybackEndedWhereNoMachineTakesTheJob(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)},
		withOptions(rigOptions{segmentHold: 4 * time.Second, queueTimeout: 3 * time.Second, recovery: 6 * time.Second}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
	names := deploy.segmentNames(playing)
	deploy.worker.Kill()

	// A player asks again after the pause the answer gives, until it hears something else: a segment, or the end.
	const asks = 8
	var players sync.WaitGroup
	t.Cleanup(players.Wait)
	play := func(name string) <-chan answer {
		heard := make(chan answer, 1)
		players.Add(1)
		go func() {
			defer players.Done()
			var got answer
			for range asks {
				if got = fetch(t, deploy.base, playing.in(name), nil); got.status != http.StatusServiceUnavailable {
					break
				}
				time.Sleep(time.Duration(max(1, retryAfter(got))) * time.Second)
			}
			heard <- got
		}()
		return heard
	}
	before := play(names[1])
	servertest.WaitUntil(t, "the first segment's job to queue", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'queued' AND NOT reserved AND start_segment = 0`) > 0
	})
	seeked := play(names[16])

	wantRefused(t, "the segment asked for before the seek", <-before, http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the segment seeked to", <-seeked, http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
}
