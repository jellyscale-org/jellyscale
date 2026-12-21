//go:build integration

package transcode

import (
	"context"
	"errors"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// cancel ends a job as a seek's replacement of it does.
func (s *seeker) cancel(t *testing.T, job int64) {
	t.Helper()
	s.r.exec(t, "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", job)
}

// A request whose jobs end under it again and again is failed once it has started as many as it may, and no more are
// started for it.
func TestARequestWhoseJobsKeepEndingUnderItIsFailedAtTheRestartLimit(t *testing.T) {
	s := newSeeker(t)
	request := s.ask(t, psid(0), 523)
	for range maxRestarts + 1 {
		s.cancel(t, s.queued(t, 523))
	}
	var failed FailedError
	if err := request.ended(t); !errors.As(err, &failed) || failed.Reason != "jobs kept ending without the segment" {
		t.Errorf("the request ended with %v after %d jobs ended under it, want it failed for jobs that kept ending", err, maxRestarts+1)
	}
	if jobs := s.jobsOf(t, psid(0)); jobs != maxRestarts+1 {
		t.Errorf("the viewer has %d jobs, want the %d that the request may start", jobs, maxRestarts+1)
	}
}

// A request that the viewer's seek replaced the last job it may start of is no request whose jobs kept ending: the
// viewer went elsewhere, and the request is told so, as it would have been had it started fewer.
func TestARequestTheViewerLeftBehindIsNotFailedAtTheRestartLimit(t *testing.T) {
	s := newSeeker(t)
	landing := s.replica(t)
	old := s.ask(t, psid(0), 523)
	for range maxRestarts { // Each of its jobs but the last it may start ends under it.
		s.cancel(t, s.queued(t, 523))
	}
	s.queued(t, 523) // The last.

	seek := landing.ask(t, psid(0), 512)
	landing.settling(t, seek) <- time.Now()
	landed := s.queued(t, 512)

	// It is held, as any request the viewer left behind is while the job of its later ask has made nothing.
	look := s.holding(t, old)
	s.made(t, landed)
	look <- time.Now()
	if err := old.ended(t); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the request ended with %v after the viewer's seek replaced the last job it may start, want it superseded", err)
	}
}

// A request the viewer has left behind is not answered while the job of the viewer's later ask has made nothing. Its
// client asks again at once, as the answer tells it to, and that ask would be the viewer's last: it would replace the job
// before it made a segment, and the viewer's other request would replace that job in turn, and again, with no gesture of
// the viewer's. The job is left to make its first segment, or to end.
func TestARequestTheViewerLeftBehindWaitsWhileTheJobThatReplacedItsJobHasMadeNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(t *testing.T, s *seeker, landed int64)
	}{
		{"the job makes its first segment", func(t *testing.T, s *seeker, landed int64) { s.made(t, landed) }},
		{"the job ends", func(t *testing.T, s *seeker, landed int64) { s.cancel(t, landed) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSeeker(t)
			earlier := s.runningJob(t, psid(0), 530)
			s.made(t, earlier) // The viewer was watching.
			old := s.ask(t, psid(0), 523)
			fireOld := s.settling(t, old)
			landing := s.ask(t, psid(0), 512)
			s.settling(t, landing) <- time.Now()
			landed := s.queued(t, 512)
			fireOld <- time.Now()

			look := s.holding(t, old)
			look <- time.Now() // It looks again, and the job has made nothing.
			look = s.holding(t, old)
			if old.over() {
				t.Fatalf("the request for segment 523 ended with %v while the job at 512 had made nothing, want it held", old.err)
			}
			if jobs, live := s.jobsOf(t, psid(0)), s.liveJobs(t, psid(0)); jobs != 2 || live != 1 {
				t.Errorf("the viewer has %d jobs, %d of them live, while the request is held, want its earlier job and the one at 512", jobs, live)
			}

			c.end(t, s, landed)
			look <- time.Now()
			if err := old.ended(t); !errors.Is(err, ErrSuperseded) {
				t.Errorf("the request for segment 523 ended with %v once the job at 512 was done with, want it superseded", err)
			}
			if jobs := s.jobsOf(t, psid(0)); jobs != 2 {
				t.Errorf("the viewer has %d jobs, want its earlier job and the one at 512", jobs)
			}
		})
	}
}

// Only a request that would be held up for the job of the viewer's later ask is: where the viewer has no job that has
// made nothing, or a job reaches the segment, it is answered at once.
func TestARequestTheViewerLeftBehindIsAnsweredAtOnceWhereNoJobOfItsOwnWaitsForASegment(t *testing.T) {
	t.Run("the viewer's job has made a segment", func(t *testing.T) {
		s := newSeeker(t)
		s.made(t, s.job(t, psid(0), 512))
		left := s.request(t, psid(0), 523)
		s.settling(t, left) <- time.Now()
		if err := left.ended(t); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the request ended with %v, want it superseded", err)
		}
		if len(s.timers.polled) != 0 {
			t.Error("the request was held back for a job that had made a segment")
		}
	})

	t.Run("the viewer has no job", func(t *testing.T) {
		s := newSeeker(t)
		if err := s.j.Watch(t.Context(), s.r.viewer(psid(0)), s.r.hash, 512); err != nil {
			t.Fatal(err)
		}
		left := s.request(t, psid(0), 523)
		if err := left.ended(t); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the request ended with %v, want it superseded", err)
		}
		if len(s.timers.polled) != 0 {
			t.Error("the request was held back where the viewer had no job")
		}
	})

	t.Run("another viewer's job reaches the segment", func(t *testing.T) {
		s := newSeeker(t)
		s.runningJob(t, psid(1), 521) // Reaches 523.
		s.job(t, psid(0), 512)
		left := s.request(t, psid(0), 523) // A job reaches it, so it does not wait to settle either.
		if err := left.ended(t); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the request ended with %v, want it superseded", err)
		}
		if len(s.timers.polled) != 0 {
			t.Error("the request was held back for a job while another viewer's job reached its segment")
		}
	})
}

// Segment answers a request the viewer left behind at once, with what its caller holds back, and waits for no job: the
// hold is the caller's, on the request of its client, so that no limit the caller puts on its wait for a segment ends it.
func TestASegmentRequestTheViewerLeftBehindIsAnsweredAtOnceWithWhatToHoldBack(t *testing.T) {
	s := newSeeker(t)
	if err := s.j.Watch(t.Context(), s.r.viewer(psid(0)), s.r.hash, 523); err != nil {
		t.Fatal(err)
	}
	s.job(t, psid(0), 512) // The viewer asked for 523, and then for 512, where its job has made nothing.
	left := s.requested(t, psid(0), 523, false)
	s.settling(t, left) <- time.Now()
	err := left.ended(t)
	var superseded SupersededError
	if !errors.As(err, &superseded) || !errors.Is(err, ErrSuperseded) || errors.Is(err, context.Canceled) {
		t.Fatalf("the request ended with %v, want it superseded, with what to hold back", err)
	}
	if superseded.Hash != s.r.hash || superseded.Viewer.PlaySessionID != psid(0) || superseded.N != 523 {
		t.Errorf("the request is to be held back as %+v, want the viewer's request for segment 523 of the spec", superseded)
	}
	if len(s.timers.polled) != 0 {
		t.Error("the request was held back where it was made, with the job of the viewer's later ask having made nothing")
	}
}

// A client that asks again for each of the two segments it was told to ask again for, as the answers say, does not keep
// the recovery of a playback no worker serves from counting: every time round, the request that waits for the job where
// the viewer landed hears that no worker took it, which the playback's recovery is made of, and the request the viewer
// left behind is not answered before then, so that its ask again cannot take the job that waits.
func TestAClientThatAsksAgainForBothSeekedSegmentsStillHearsThatNoWorkerTookTheJob(t *testing.T) {
	s := newSeeker(t)
	for cycle := 1; cycle <= 3; cycle++ {
		old := s.ask(t, psid(0), 523)
		s.queued(t, 523)
		landing := s.ask(t, psid(0), 512)
		s.settling(t, landing) <- time.Now()
		landed := s.queued(t, 512)

		look := s.holding(t, old)
		look <- time.Now()
		look = s.holding(t, old)
		if old.over() || landing.over() {
			t.Fatalf("cycle %d: the request for segment 523 ended with %v and the one for 512 with %v while no worker had taken the job at 512, want both waiting", cycle, old.err, landing.err)
		}

		// The queue timeout is long, and has passed for the job at 512.
		s.r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '1 day' WHERE id = $1", landed)
		if err := landing.ended(t); !errors.Is(err, ErrNoWorker) {
			t.Errorf("cycle %d: the request for segment 512 ended with %v, want it told that no worker took the job", cycle, err)
		}
		look <- time.Now()
		if err := old.ended(t); !errors.Is(err, ErrSuperseded) {
			t.Errorf("cycle %d: the request for segment 523 ended with %v once the job at 512 ended, want it superseded", cycle, err)
		}
	}
	if jobs := s.jobsOf(t, psid(0)); jobs != 6 {
		t.Errorf("the viewer has %d jobs after three cycles of the client's asks, want two in each", jobs)
	}
}

// A client that asks again, as soon as it is told to, for each of the two segments it was told to ask again for gets both
// after one seek, from a worker that takes the time a segment plays to make one. The job of the seek is not replaced
// before it has made a segment, so each is made, and the viewer has the job it left, the one it landed on and the one
// for the client's other request, and no more.
func TestAClientThatAsksAgainForBothSeekedSegmentsGetsBoth(t *testing.T) {
	slow(t)
	s := newSeeker(t)
	landing := s.replica(t)
	s.j.NewTimer, landing.j.NewTimer = nil, nil // The waits are the wall clock's.
	s.r.worker(t, func(w *Worker) { w.NoHelpers = true })

	type client struct {
		via     *seeker
		n, asks int
		current *ask
		got     []byte
	}
	finished := make(chan *client, 16)
	askFor := func(c *client) {
		c.asks++
		c.current = c.via.ask(t, psid(0), c.n)
		go func() {
			<-c.current.done
			finished <- c
		}()
	}
	first, seek := &client{via: s, n: 15}, &client{via: landing, n: 4}
	askFor(first)
	waitFor(t, "the first job to be taken", 30*time.Second, func() bool {
		return s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 1
	})
	askFor(seek)

	for served := 0; served < 2; {
		select {
		case c := <-finished:
			switch err := c.current.err; {
			case err == nil:
				c.got = c.current.body
				served++
			case errors.Is(err, ErrSuperseded) && c.asks < 6:
				askFor(c) // As it is told to, at once.
			default:
				t.Fatalf("the client asking for segment %d was answered %v after asking %d times, want the segment", c.n, err, c.asks)
			}
		case <-time.After(2 * time.Minute):
			t.Fatal("neither client was answered")
		}
	}
	for _, c := range []*client{first, seek} {
		if len(c.got) == 0 {
			t.Errorf("the client asking for segment %d got no bytes", c.n)
		}
	}
	if jobs := s.jobsOf(t, psid(0)); jobs > 3 {
		t.Errorf("the viewer has %d jobs, want at most the one it left, the one it landed on and the one for the client's other request", jobs)
	}
}

// leftBehind is a request for segment 523 that the viewer left behind for a seek to 512, as it is placed and held back
// for the job of that seek, which has made nothing.
func (s *seeker) leftBehind(t *testing.T) *ask {
	t.Helper()
	earlier := s.runningJob(t, psid(0), 530)
	s.made(t, earlier) // The viewer was watching.
	old := s.ask(t, psid(0), 523)
	fireOld := s.settling(t, old)
	landing := s.ask(t, psid(0), 512)
	s.settling(t, landing) <- time.Now()
	s.queued(t, 512)
	fireOld <- time.Now()
	return old
}

// A request held back for the job of the viewer's later ask is held no longer than a request may wait for a segment,
// and no longer than its client waits, whatever the job does.
func TestARequestTheViewerLeftBehindIsHeldNoLongerThanARequestMayWaitOrItsClientDoes(t *testing.T) {
	t.Run("its wait for a segment passes", func(t *testing.T) {
		s := newSeeker(t)
		s.j.WaitTimeout = 100 * time.Millisecond
		old := s.leftBehind(t)
		if err := old.ended(t); !errors.Is(err, ErrSuperseded) {
			t.Errorf("the request for segment 523 ended with %v once it had waited as long as a request may, want it superseded", err)
		}
	})

	t.Run("its client leaves", func(t *testing.T) {
		s := newSeeker(t)
		old := s.leftBehind(t)
		s.holding(t, old)
		old.cancel()
		if err := old.ended(t); !errors.Is(err, context.Canceled) {
			t.Errorf("the request for segment 523 ended with %v after its client left, want it canceled", err)
		}
	})
}

// A viewer who is stopped is refused as stopped where it is placed, once, and not failed for the jobs its request has
// started: the end of the playback is no fault of theirs.
func TestAStoppedViewersPlacementIsRefusedAsStoppedWhateverJobsItsRequestHasStarted(t *testing.T) {
	s := newSeeker(t)
	s.job(t, psid(0), 523)
	if err := s.j.Stop(context.Background(), s.r.user, psid(0), "", ""); err != nil {
		t.Fatal(err)
	}
	stopped := segmentRefused.WithLabelValues("stopped")
	before := counterValue(t, stopped)
	_, _, _, err := s.j.place(context.Background(), s.r.spec, s.r.hash, playback.OutputVersion, psid(0), 523, 523, false, true)
	if !errors.Is(err, ErrStopped) {
		t.Errorf("the placement of a stopped viewer's request that has started every job it may ended with %v, want it refused as stopped", err)
	}
	if got := counterValue(t, stopped) - before; got != 1 {
		t.Errorf("%v stopped refusals counted, want 1", got)
	}
}
