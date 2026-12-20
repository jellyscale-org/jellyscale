//go:build integration

package transcode

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

// settleTimers are the clock of the wait a request makes for a viewer to stop seeking. Each wait takes a timer of its
// own, which a test fires when that wait is to end.
type settleTimers struct {
	mu      sync.Mutex
	waits   []time.Duration
	entered chan chan time.Time // The firing channel of each wait, as it begins.
}

func newSettleTimers() *settleTimers {
	return &settleTimers{entered: make(chan chan time.Time, 16)}
}

func (s *settleTimers) newTimer(d time.Duration) (<-chan time.Time, func() bool) {
	fire := make(chan time.Time, 1)
	s.mu.Lock()
	s.waits = append(s.waits, d)
	s.mu.Unlock()
	s.entered <- fire
	return fire, func() bool { return true }
}

// begun is how long each wait begun so far was to last.
func (s *settleTimers) begun() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.waits...)
}

// seeker is a stream replica for one spec. No worker runs, so nothing is made, and a job stays as a test left it.
type seeker struct {
	r      *rig
	j      *Jobs
	timers *settleTimers
}

func newSeeker(t *testing.T) *seeker {
	t.Helper()
	r := newRig(t, nil)
	timers := newSettleTimers()
	j := r.jobs(t)
	j.QueueTimeout = time.Hour // No worker takes a queued job, and it stays live while the viewer seeks.
	j.NewTimer = timers.newTimer
	return &seeker{r: r, j: j, timers: timers}
}

// job is a job of the viewer's, queued at segment n.
func (s *seeker) job(t *testing.T, viewer string, n int) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.j.Watch(ctx, s.r.viewer(viewer), s.r.hash, n); err != nil {
		t.Fatal(err)
	}
	id, _, err := s.j.ensure(ctx, s.r.spec, s.r.hash, viewer, n, n)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// runningJob is job as a worker that holds it for an hour has taken it.
func (s *seeker) runningJob(t *testing.T, viewer string, n int) int64 {
	t.Helper()
	id := s.job(t, viewer, n)
	s.r.exec(t, "UPDATE transcode_jobs SET state = 'running', worker = 'w', lease_expires_at = now() + interval '1 hour' WHERE id = $1", id)
	return id
}

func (s *seeker) jobsOf(t *testing.T, viewer string) int {
	t.Helper()
	return s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1", viewer)
}

func (s *seeker) jobsAt(t *testing.T, viewer string, n int) int {
	t.Helper()
	return s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND start_segment = $2", viewer, n)
}

func (s *seeker) jobAt(t *testing.T, viewer string, n int) int64 {
	t.Helper()
	var id int64
	if err := s.r.pool.QueryRow(context.Background(), "SELECT id FROM transcode_jobs WHERE owner = $1 AND start_segment = $2", viewer, n).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (s *seeker) state(t *testing.T, job int64) string {
	t.Helper()
	var state string
	if err := s.r.pool.QueryRow(context.Background(), "SELECT state FROM transcode_jobs WHERE id = $1", job).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// ask is a viewer's request for segment n as a stream replica serves it: the segment is recorded as the one asked for
// last, and then waited for. Its client gives up with cancel.
type ask struct {
	n      int
	cancel context.CancelFunc
	done   chan struct{}
	body   []byte // Once done is closed.
	err    error  // Once done is closed.
}

func (s *seeker) ask(t *testing.T, viewer string, n int) *ask {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.j.Watch(ctx, s.r.viewer(viewer), s.r.hash, n); err != nil {
		cancel()
		t.Fatal(err)
	}
	a := &ask{n: n, cancel: cancel, done: make(chan struct{})}
	t.Cleanup(func() {
		cancel()
		select {
		case <-a.done:
		case <-time.After(30 * time.Second):
			t.Errorf("the request for segment %d did not end when its client left", n)
		}
	})
	go func() {
		defer close(a.done)
		a.body, a.err = bytesOf(s.j.Segment(ctx, s.r.spec, s.r.hash, s.r.viewer(viewer), n, 0))
	}()
	return a
}

func (a *ask) over() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// ended is how the request ended. The bound is for a hang.
func (a *ask) ended(t *testing.T) error {
	t.Helper()
	select {
	case <-a.done:
		return a.err
	case <-time.After(30 * time.Second):
		t.Fatalf("the request for segment %d did not end", a.n)
		return nil
	}
}

// settling is the firing channel of the wait that request a makes when it would replace the viewer's job.
func (s *seeker) settling(t *testing.T, a *ask) chan time.Time {
	t.Helper()
	select {
	case fire := <-s.timers.entered:
		return fire
	case <-a.done:
		t.Fatalf("the request for segment %d ended with %v without waiting for the viewer to settle", a.n, a.err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the request for segment %d did not wait for the viewer to settle", a.n)
	}
	return nil
}

// reached waits until done holds, as it does once a request that is not made to wait has run its course. It ends the
// test if a request begins a wait first: waiting is the number of waits begun before the requests being watched.
func (s *seeker) reached(t *testing.T, what string, waiting int, done func() bool) {
	t.Helper()
	waitFor(t, what, 30*time.Second, func() bool { return done() || len(s.timers.begun()) > waiting })
	if len(s.timers.begun()) > waiting {
		t.Fatalf("%s: a request was made to wait for the viewer to settle", what)
	}
}

// A viewer who holds rewind down asks for one segment after another a few times a second, each behind the last, and
// leaves each request as it asks the next. Nothing is started for the segments it passes: its job goes on until it
// lands, and then one job replaces it, at the segment where it landed.
func TestAViewerSeekingRapidlyStartsOneJobWhereItLands(t *testing.T) {
	s := newSeeker(t)
	earlier := s.runningJob(t, psid(0), 530)
	seeks := []int{523, 521, 519, 517, 514, 512}
	var fires []chan time.Time
	var previous *ask
	for _, n := range seeks {
		a := s.ask(t, psid(0), n)
		fires = append(fires, s.settling(t, a))
		if previous != nil {
			previous.cancel()
			if err := previous.ended(t); !errors.Is(err, context.Canceled) {
				t.Errorf("the request for segment %d, which its client left, ended with %v, want it canceled", previous.n, err)
			}
		}
		previous = a
	}
	if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 1 || state != "running" {
		t.Errorf("while the viewer seeks it has %d jobs and its job is %s, want that one job, running", jobs, state)
	}

	fires[len(fires)-1] <- time.Now() // It has landed.
	s.reached(t, "the job where the viewer landed", len(seeks), func() bool { return s.jobsAt(t, psid(0), 512) == 1 })
	if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 2 || state != "cancelled" {
		t.Errorf("after it landed the viewer has %d jobs and its earlier job is %s, want the new job and the earlier one cancelled", jobs, state)
	}
	for _, n := range seeks[:len(seeks)-1] {
		if s.jobsAt(t, psid(0), n) != 0 {
			t.Errorf("a job was started at segment %d, which the viewer passed", n)
		}
	}
	if waits := s.timers.begun(); len(waits) != len(seeks) || waits[0] != 350*time.Millisecond {
		t.Errorf("the requests waited %v, want one wait each of 350ms", waits)
	}
}

// A client that leaves its old requests running has them answered, once the viewer has settled elsewhere, with a
// refusal that says to ask again, and starts nothing for them. It is not a cancellation: the client may still wait.
func TestRequestsASeekLeftBehindAreSupersededAndStartNothing(t *testing.T) {
	s := newSeeker(t)
	earlier := s.runningJob(t, psid(0), 530)
	seeks := []int{523, 521, 519, 517, 514, 512}
	var asks []*ask
	var fires []chan time.Time
	for _, n := range seeks {
		a := s.ask(t, psid(0), n)
		asks = append(asks, a)
		fires = append(fires, s.settling(t, a))
	}
	for i, a := range asks[:len(asks)-1] {
		fires[i] <- time.Now()
		if err := a.ended(t); !errors.Is(err, ErrSuperseded) || errors.Is(err, context.Canceled) {
			t.Errorf("the request for segment %d ended with %v, want it superseded and not canceled", a.n, err)
		}
	}
	if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 1 || state != "running" {
		t.Errorf("after the requests it left behind ended the viewer has %d jobs and its job is %s, want that one job, running", jobs, state)
	}

	fires[len(fires)-1] <- time.Now()
	s.reached(t, "the job where the viewer landed", len(seeks), func() bool { return s.jobsAt(t, psid(0), 512) == 1 })
	if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 2 || state != "cancelled" {
		t.Errorf("after it landed the viewer has %d jobs and its earlier job is %s, want the new job and the earlier one cancelled", jobs, state)
	}
}

// A request is left behind only by a viewer whose last ask is outside the run its own would start: before it, or
// catchUpSegments or more after it. The segments just after it are the next ones of that run, which a player asks for
// in order, so a viewer who goes forward by less than that is not told to ask again.
func TestARequestIsLeftBehindOnlyByAnAskOutsideTheRunItWouldStart(t *testing.T) {
	for _, c := range []struct {
		name  string
		later int // The segment of the viewer's last ask, from the one of the request.
		left  bool
	}{
		{"an earlier segment", -1, true},
		{"the same segment", 0, false},
		{"the next segment", 1, false},
		{"the last segment the run reaches", catchUpSegments - 1, false},
		{"the first segment after the run", catchUpSegments, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSeeker(t)
			earlier := s.runningJob(t, psid(0), 530)
			request := s.ask(t, psid(0), 512)
			fire := s.settling(t, request)
			s.settling(t, s.ask(t, psid(0), 512+c.later)) // The last ask settles as well.
			fire <- time.Now()
			if c.left {
				if err := request.ended(t); !errors.Is(err, ErrSuperseded) {
					t.Errorf("the request for segment 512 ended with %v after the viewer asked for segment %d, want it superseded", err, 512+c.later)
				}
				if jobs, state := s.jobsAt(t, psid(0), 512), s.state(t, earlier); jobs != 0 || state != "running" {
					t.Errorf("a superseded request left %d jobs at its segment and the viewer's job %s, want none started and that job running", jobs, state)
				}
				return
			}
			s.reached(t, "the job at 512", 2, func() bool { return s.jobsAt(t, psid(0), 512) == 1 || request.over() })
			if request.over() {
				t.Fatalf("the request for segment 512 ended with %v after the viewer asked for segment %d, want a job started for it", request.err, 512+c.later)
			}
		})
	}
}

// Only a request that would replace the viewer's own running job waits for it to settle. The others get what they
// ask for as they did, and no one else waits on a viewer who is settling.
func TestRequestsThatReplaceNoJobAreNotMadeToWait(t *testing.T) {
	t.Run("another playback of the spec, while a viewer settles", func(t *testing.T) {
		s := newSeeker(t)
		s.runningJob(t, psid(0), 530)
		settling := s.ask(t, psid(0), 512)
		fire := s.settling(t, settling)
		// A first Play asks for its segment while the wait is on: no lock the wait holds stands in its way.
		s.ask(t, psid(1), 400)
		s.reached(t, "the other playback's job", 1, func() bool { return s.jobsAt(t, psid(1), 400) == 1 })
		fire <- time.Now()
		s.reached(t, "the job where the viewer landed", 1, func() bool { return s.jobsAt(t, psid(0), 512) == 1 })
		if n := s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(1)); n != 1 {
			t.Errorf("the other playback has %d queued jobs after the viewer landed, want its own left alone", n)
		}
	})

	t.Run("a viewer whose only job is a reservation", func(t *testing.T) {
		s := newSeeker(t)
		s.r.addNode(t, "w", 8, playback.OutputVersion) // A first request that replaces its reservation is admitted again.
		reserved := s.job(t, psid(0), 530)
		s.r.exec(t, "UPDATE transcode_jobs SET reserved = true WHERE id = $1", reserved)
		s.ask(t, psid(0), 512)
		s.reached(t, "the job at 512", 0, func() bool { return s.jobsAt(t, psid(0), 512) == 1 })
	})

	t.Run("the init segment", func(t *testing.T) {
		s := newSeeker(t)
		earlier := s.runningJob(t, psid(0), 530)
		// The request names the job it joins again, which is how it is seen to have passed the point where it would wait.
		s.r.exec(t, "UPDATE transcode_viewers SET job_id = 0 WHERE play_session_id = $1", psid(0))
		s.ask(t, psid(0), -1)
		s.reached(t, "the viewer's job named again", 0, func() bool {
			return s.r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND job_id = $2", psid(0), earlier) == 1
		})
	})

	t.Run("a segment that is stored", func(t *testing.T) {
		s := newSeeker(t)
		earlier := s.runningJob(t, psid(0), 530)
		if err := s.r.segments.Put(context.Background(), SegmentKey(s.r.hash, 512), strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
		a := s.ask(t, psid(0), 512)
		s.reached(t, "the stored segment", 0, a.over)
		if string(a.body) != "stored" || a.err != nil {
			t.Errorf("the request for the stored segment ended with %q, %v, want the segment", a.body, a.err)
		}
		if state := s.state(t, earlier); state != "running" {
			t.Errorf("the viewer's job is %s after it asked for a stored segment, want it running", state)
		}
	})

	t.Run("the segments the viewer's job is about to make", func(t *testing.T) {
		s := newSeeker(t)
		earlier := s.runningJob(t, psid(0), 530)
		s.r.exec(t, "UPDATE transcode_viewers SET job_id = 0 WHERE play_session_id = $1", psid(0))
		// A job at 530 is worth waiting on for the catchUpSegments from it: the next one asked for is its to make.
		s.ask(t, psid(0), 530+catchUpSegments-1)
		s.reached(t, "the viewer's job named again", 0, func() bool {
			return s.r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND job_id = $2", psid(0), earlier) == 1
		})
		// One further is a seek.
		s.settling(t, s.ask(t, psid(0), 530+catchUpSegments))
	})

	t.Run("segments asked together after a seek", func(t *testing.T) {
		s := newSeeker(t)
		earlier := s.runningJob(t, psid(0), 530)
		first := s.ask(t, psid(0), 512)
		fireFirst := s.settling(t, first)
		next := s.ask(t, psid(0), 513)
		fireNext := s.settling(t, next)
		fireFirst <- time.Now()
		// The first is not left behind by the second, which is the next segment of the job it starts.
		s.reached(t, "the job at 512", 2, func() bool { return s.jobsAt(t, psid(0), 512) == 1 || first.over() })
		if first.over() {
			t.Fatalf("the request for segment 512 ended with %v, want a job started at 512 for the viewer, who asked for 513 after", first.err)
		}
		started := s.jobAt(t, psid(0), 512)
		// The second request names the job it joins, which is how it is seen to have chosen.
		s.r.exec(t, "UPDATE transcode_viewers SET job_id = 0 WHERE play_session_id = $1", psid(0))
		fireNext <- time.Now()
		s.reached(t, "the next segment's request joining the job", 2, func() bool {
			return s.r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND job_id = $2", psid(0), started) == 1
		})
		if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 2 || state != "cancelled" {
			t.Errorf("the viewer has %d jobs and its earlier job is %s, want one job at 512 for both and the earlier one cancelled", jobs, state)
		}
	})
}

// A segment that is stored while the viewer settles is the one it asked for, and getting it replaces no job.
func TestASegmentStoredWhileTheViewerSettlesReplacesNoJob(t *testing.T) {
	s := newSeeker(t)
	earlier := s.runningJob(t, psid(0), 530)
	a := s.ask(t, psid(0), 512)
	fire := s.settling(t, a)
	if err := s.r.segments.Put(context.Background(), SegmentKey(s.r.hash, 512), strings.NewReader("landed")); err != nil {
		t.Fatal(err)
	}
	fire <- time.Now()
	if err := a.ended(t); err != nil || string(a.body) != "landed" {
		t.Fatalf("the request for the segment that landed ended with %q, %v, want the segment", a.body, err)
	}
	if jobs, state := s.jobsOf(t, psid(0)), s.state(t, earlier); jobs != 1 || state != "running" {
		t.Errorf("the viewer has %d jobs and its job is %s, want that one job, running", jobs, state)
	}
}

// Postgres going away as a request settles does not fail it: each of its two reads is made again when Postgres is
// back, as every other read a request waiting for a segment makes is, and the viewer's job is replaced as if it had not.
func TestASeekSettlesThroughPostgresGoingAway(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statement string
		whileWait bool // The cut is for the read after the wait, so it is armed once the wait has begun.
	}{
		{"as it checks for a job to replace", "owner = $4 AND NOT reserved", false},
		{"as it reads where the viewer is", "SELECT COALESCE((SELECT segment FROM transcode_viewers", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStack(t, 0)
			timers := newSettleTimers()
			st.jobs.QueueTimeout = time.Hour // No worker takes the viewer's job, and it stays live while the viewer seeks.
			st.jobs.NewTimer = timers.newTimer
			s := &seeker{r: st.r, j: st.jobs, timers: timers}
			s.runningJob(t, psid(0), 530)

			var cut <-chan struct{}
			if !tc.whileWait {
				cut = st.replica.SeverOn(tc.statement)
			}
			a := s.ask(t, psid(0), 512)
			fire := s.settling(t, a)
			if tc.whileWait {
				cut = st.replica.SeverOn(tc.statement)
			}
			fire <- time.Now()
			waitFor(t, "a job at the segment the viewer landed on", 30*time.Second, func() bool { return a.over() || s.jobsAt(t, psid(0), 512) == 1 })
			if a.over() {
				t.Fatalf("the request ended with %v when Postgres went away, want it to go on and start a job at 512", a.err)
			}
			select {
			case <-cut:
			default:
				t.Fatal("the proxy never saw the statement it was armed for, so Postgres was never away")
			}
		})
	}
}
