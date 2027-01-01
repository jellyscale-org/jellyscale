//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// gatedEncoder puts an ffmpeg first on the path that waits while the gate is shut, and then, if fail has been called,
// ends at once with an error, else is the real one: so that a job makes its first segment, or ends without one, when
// the test lets it and not after a time the host sets. Call it after the films are made, which need the real one.
func gatedEncoder(t *testing.T) (shut, open, fail func()) {
	t.Helper()
	dir := t.TempDir()
	gate, failing := filepath.Join(dir, "shut"), filepath.Join(dir, "failing")
	script := "#!/bin/sh\nwhile [ -e \"" + gate + "\" ]; do sleep 0.05; done\n[ -e \"" + failing + "\" ] && exit 1\nexec " + testenv.FFmpeg(t) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mark := func(path string) func() {
		return func() {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	return mark(gate), func() { _ = os.Remove(gate) }, mark(failing)
}

// asksOnce is one ask for a name of the playback's folder, which is answered on the channel it returns.
func (deploy *rig) asksOnce(playing converted, name string) <-chan answer {
	heard := make(chan answer, 1)
	go func() { heard <- fetch(deploy.t, deploy.base, playing.in(name), nil) }()
	return heard
}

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

// A viewer seeks, and the request its seek left behind is not told to ask again while the job of the seek has made
// nothing, however many holds pass: its player asks again at once, that ask is the viewer's last, and it would replace
// the job before it had made a segment, and the request of the seek would replace that in turn when it asked again, so
// that no job lived to make a segment, though the encoder works. Here the encoder starts only when the test says, so
// its first segment comes after several holds. The request left behind hears nothing until that job has made a segment
// or has ended, and then it is told to ask again, as it is told for any seek: where the job made a segment it is served,
// and where the job failed the playback has ended. Seam: the hold is 2 s, so that a few pass.
func TestARequestASeekLeftBehindIsHeldPastItsHoldUntilTheJobOfTheSeekMakesASegmentOrEnds(t *testing.T) {
	for _, c := range []struct {
		name  string
		fails bool
	}{
		{"the job makes its first segment", false},
		{"the job ends without one", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			film := sdr360(t, "navy", 150)
			shut, open, fail := gatedEncoder(t)
			deploy := started(t, map[string][]byte{"Long Tide (2004).mp4": film},
				withOptions(rigOptions{segmentHold: 2 * time.Second, workerCores: 4, maxProcs: 4}))
			playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Long Tide"), "device": mp4Browser()})
			names := deploy.segmentNames(playing)
			t.Cleanup(open) // So that a request still held when the test fails is answered before the rig goes.
			shut()

			before := deploy.asksOnce(playing, names[1])
			servertest.WaitUntil(t, "the first segment's job to be taken", func() bool {
				return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND NOT reserved AND start_segment = 0`) > 0
			})
			seeked := deploy.asksOnce(playing, names[16])
			const seekedJob = `SELECT count(*) FROM transcode_jobs WHERE state = 'running' AND NOT reserved AND start_segment = 15 AND next_segment <= start_segment`
			servertest.WaitUntil(t, "the job of the seek to be taken", func() bool { return deploy.count(seekedJob) > 0 })
			jobs := deploy.count(`SELECT count(*) FROM transcode_jobs`)

			// The seek is asked again as it is told to, each time its hold has passed, and the job of the seek has made nothing.
			for hold := 1; hold <= 2; hold++ {
				wantRefused(t, "the segment seeked to, before its job has made one", <-seeked, http.StatusServiceUnavailable, "unavailable", "retry")
				seeked = deploy.asksOnce(playing, names[16])
			}
			select {
			case got := <-before:
				t.Fatalf("the segment asked for before the seek was answered %d %s while the job of the seek had made nothing, want it held", got.status, got.body)
			default:
			}
			if got := deploy.count(seekedJob); got != 1 {
				t.Fatalf("%d jobs of the seek have made nothing after two holds, want the one that was taken: the encoder was let go", got)
			}
			if got := deploy.count(`SELECT count(*) FROM transcode_jobs`); got != jobs {
				t.Errorf("%d jobs after two holds, want the %d there were when the viewer landed: a job was started for a request that left it behind", got, jobs)
			}

			if c.fails {
				fail()
			}
			open()
			if c.fails {
				// A failed conversion is tried once more, as one combined stream.
				wantRefused(t, "the segment seeked to, once its job has failed", <-seeked, http.StatusConflict, "stream-moved", "reload-playlist")
				wantRefused(t, "the segment asked for before the seek, once the job of the seek has failed", <-before, http.StatusServiceUnavailable, "unavailable", "retry")
				wantRefused(t, "the segment asked for before the seek, asked again", deploy.segment(playing, names[1]), http.StatusConflict, "stream-moved", "reload-playlist")
				// The encoder still fails, so the retry ends the playback too.
				wantRefused(t, "the segment seeked to, on the combined stream", deploy.segmentAfterMoves(playing, path.Base(names[16])), http.StatusGone, "playback-ended", "play-again")
				wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
				const ofTheSeek = `SELECT count(*) FROM transcode_jobs WHERE start_segment = 15 AND spec_hash = (SELECT plan->'streams'->'v'->>'hash' FROM playbacks WHERE id = $1::uuid)`
				if got := deploy.count(ofTheSeek, playing.ID); got != 1 {
					t.Errorf("%d jobs of the seek once the playback has ended, want the one that failed: it was made again", got)
				}
				return
			}
			if got := <-seeked; got.status != http.StatusOK || len(got.body) == 0 {
				t.Errorf("the segment seeked to: %d, %d bytes, want it", got.status, len(got.body))
			}
			wantRefused(t, "the segment asked for before the seek, once the job of the seek has made one", <-before, http.StatusServiceUnavailable, "unavailable", "retry")
			if got := deploy.segment(playing, names[1]); got.status != http.StatusOK || len(got.body) == 0 {
				t.Errorf("the segment asked for before the seek, asked again: %d, %d bytes, want it", got.status, len(got.body))
			}
			if got := deploy.count(`SELECT count(*) FROM transcode_jobs`); got > jobs+1 {
				t.Errorf("%d jobs once both segments are served, want at most the %d there were when the viewer landed and the one its player's ask again started", got, jobs)
			}
		})
	}
}
