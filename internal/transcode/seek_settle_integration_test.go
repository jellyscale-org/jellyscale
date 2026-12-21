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
	"jellyscale/internal/store"
)

// settleTimers are the clock of the waits a request makes: for a viewer to stop seeking, and, once the viewer has left
// the request behind, for the job of its later ask to make a segment. Each wait takes a timer of its own, which a test
// fires when that wait is to end.
type settleTimers struct {
	mu      sync.Mutex
	waits   []time.Duration
	entered chan chan time.Time // The firing channel of each wait to settle, as it begins.
	polled  chan chan time.Time // The firing channel of each look a held request takes again, as it begins.
}

func newSettleTimers() *settleTimers {
	return &settleTimers{entered: make(chan chan time.Time, 16), polled: make(chan chan time.Time, 16)}
}

func (s *settleTimers) newTimer(d time.Duration) (<-chan time.Time, func() bool) {
	fire := make(chan time.Time, 1)
	if d == pollInterval {
		s.polled <- fire
		return fire, func() bool { return true }
	}
	s.mu.Lock()
	s.waits = append(s.waits, d)
	s.mu.Unlock()
	s.entered <- fire
	return fire, func() bool { return true }
}

// begun is how long each wait to settle begun so far was to last.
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

func (s *seeker) liveJobs(t *testing.T, viewer string) int {
	t.Helper()
	return s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state IN ('queued', 'running')", viewer)
}

// watches is whether the viewer's row names the job.
func (s *seeker) watches(t *testing.T, viewer string, job int64) bool {
	t.Helper()
	return s.r.count(t, "SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND job_id = $2", viewer, job) == 1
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
	if err := s.j.Watch(context.Background(), s.r.viewer(viewer), s.r.hash, n); err != nil {
		t.Fatal(err)
	}
	return s.request(t, viewer, n)
}

// request is ask for a segment whose ask is already recorded, as the request is that reaches a replica after the
// viewer's later asks. A request the viewer left behind is held back as the stream role holds it: on the request of its
// client, once Segment has told it so.
func (s *seeker) request(t *testing.T, viewer string, n int) *ask {
	t.Helper()
	return s.requested(t, viewer, n, true)
}

// requested is request, which holds back a request the viewer left behind only if holdBack: else it ends as Segment
// answered it, with the SupersededError that says what to hold back.
func (s *seeker) requested(t *testing.T, viewer string, n int, holdBack bool) *ask {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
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
		var left SupersededError
		if !holdBack || !errors.As(a.err, &left) {
			return
		}
		if err := s.j.HoldBack(ctx, left); err != nil {
			a.err = err
		}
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

// holding is the firing channel of the look that request a takes again while it is held back, which it has begun once
// it has seen that the viewer left it behind and the job of the viewer's later ask has made nothing.
func (s *seeker) holding(t *testing.T, a *ask) chan time.Time {
	t.Helper()
	select {
	case fire := <-s.timers.polled:
		return fire
	case <-a.done:
		t.Fatalf("the request for segment %d ended with %v instead of being held back", a.n, a.err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the request for segment %d was not held back", a.n)
	}
	return nil
}

// made is job once it has made its first segment, as a worker's progress records it.
func (s *seeker) made(t *testing.T, job int64) {
	t.Helper()
	s.r.exec(t, "UPDATE transcode_jobs SET next_segment = start_segment + 1 WHERE id = $1", job)
}

// queued is the one job queued at segment n, once it is.
func (s *seeker) queued(t *testing.T, n int) int64 {
	t.Helper()
	waitFor(t, "the job queued at the segment", 30*time.Second, func() bool {
		return s.r.count(t, "SELECT count(*) FROM transcode_jobs WHERE start_segment = $1 AND state = 'queued'", n) == 1
	})
	var id int64
	if err := s.r.pool.QueryRow(context.Background(), "SELECT id FROM transcode_jobs WHERE start_segment = $1 AND state = 'queued'", n).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// replica is another stream replica of the spec: a pool and a clock of its own, on the same database and store.
func (s *seeker) replica(t *testing.T) *seeker {
	t.Helper()
	timers := newSettleTimers()
	j := s.r.jobs(t)
	j.QueueTimeout = s.j.QueueTimeout
	j.NewTimer = timers.newTimer
	return &seeker{r: s.r, j: j, timers: timers}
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

// gatedStore holds the next Stat of a key until it is let go, as a store that is slow to answer does.
type gatedStore struct {
	store.Store
	mu      sync.Mutex
	key     string
	reached chan struct{}
	release chan struct{}
}

// hold arms the gate for key. reached closes when a Stat of the key is held, and release lets it go on.
func (g *gatedStore) hold(key string) (reached <-chan struct{}, release func()) {
	held, let := make(chan struct{}), make(chan struct{})
	g.mu.Lock()
	g.key, g.reached, g.release = key, held, let
	g.mu.Unlock()
	return held, func() { close(let) }
}

func (g *gatedStore) Stat(ctx context.Context, key string) (store.Object, error) {
	g.mu.Lock()
	held, reached, release := key == g.key, g.reached, g.release
	if held {
		g.key = "" // Only the next Stat is held.
	}
	g.mu.Unlock()
	if held {
		close(reached)
		select {
		case <-release:
		case <-ctx.Done():
			return store.Object{}, ctx.Err()
		}
	}
	return g.Store.Stat(ctx, key)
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
	s.made(t, earlier) // The viewer was watching, so no job of the seek is waited for.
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
			s.made(t, earlier)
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

// A request that joined the viewer's job and is still waiting when the viewer seeks away has that job replaced under
// it. It starts nothing: the viewer is not where it asked, and the job it would replace is the one making what the
// viewer waits on, whose own request would then replace it in turn.
func TestARequestWhoseJobASeekReplacedStartsNothing(t *testing.T) {
	s := newSeeker(t)
	earlier := s.runningJob(t, psid(0), 521)
	// The job reaches 523, so the request joins it and waits, and is not made to settle. Its row names the job again.
	s.r.exec(t, "UPDATE transcode_viewers SET job_id = 0 WHERE play_session_id = $1", psid(0))
	waiting := s.ask(t, psid(0), 523)
	s.reached(t, "the request joining the viewer's job", 0, func() bool { return s.watches(t, psid(0), earlier) })

	landing := s.ask(t, psid(0), 512)
	s.settling(t, landing) <- time.Now()
	landed := s.queued(t, 512)
	look := s.holding(t, waiting) // It is held until the job of the viewer's seek has made a segment.
	s.made(t, landed)
	look <- time.Now()
	if err := waiting.ended(t); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the request for segment 523, whose job the viewer's seek replaced, ended with %v, want it superseded", err)
	}
	if jobs, live := s.jobsOf(t, psid(0)), s.liveJobs(t, psid(0)); jobs != 2 || live != 1 || s.state(t, landed) != "queued" {
		t.Errorf("the viewer has %d jobs, %d of them live, want its earlier job and one at 512, which is live", jobs, live)
	}
	if landing.over() {
		t.Errorf("the request for segment 512 ended with %v, want it waiting for its job", landing.err)
	}
}

// The viewer's newest ask is never held for the job of an earlier one. A viewer who seeks back to where it was, while the
// job of the seek it made in between has made nothing, has that job replaced as for any seek, and the request that job
// served is the one left behind, which is held in turn.
func TestASeekBackIsNotHeldForTheJobOfTheSeekBeforeIt(t *testing.T) {
	s := newSeeker(t)
	earlier := s.runningJob(t, psid(0), 530)
	s.made(t, earlier)
	first := s.ask(t, psid(0), 523)
	fireFirst := s.settling(t, first)
	landing := s.ask(t, psid(0), 512)
	s.settling(t, landing) <- time.Now()
	landed := s.queued(t, 512)
	fireFirst <- time.Now()
	lookFirst := s.holding(t, first)

	back := s.ask(t, psid(0), 523)
	s.settling(t, back) <- time.Now()
	returned := s.queued(t, 523)
	if state := s.state(t, landed); state != "cancelled" {
		t.Errorf("the job at 512 is %s after the viewer asked for 523 again, want it replaced though it had made nothing", state)
	}
	lookLanding := s.holding(t, landing)
	if landing.over() || back.over() {
		t.Fatalf("the request for segment 512 ended with %v and the new one for 523 with %v, want the first held and the second waiting for its job", landing.err, back.err)
	}

	lookFirst <- time.Now() // The viewer is back at 523: the request that was held for it is told to ask again.
	if err := first.ended(t); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the request for segment 523 that was held ended with %v, want it superseded", err)
	}
	s.made(t, returned)
	lookLanding <- time.Now()
	if err := landing.ended(t); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the request for segment 512 ended with %v once the job at 523 made a segment, want it superseded", err)
	}
	if jobs, live := s.jobsOf(t, psid(0)), s.liveJobs(t, psid(0)); jobs != 3 || live != 1 {
		t.Errorf("the viewer has %d jobs, %d of them live, want one for each place it went and the last of them live", jobs, live)
	}
}

// A request that finds nothing in the store as the viewer seeks on starts nothing when it has looked: the job the
// viewer's later ask started meanwhile is the one making what the viewer waits on, on this replica or another.
func TestASeekDuringARequestsLookAtTheStoreIsNotUndoneByIt(t *testing.T) {
	s := newSeeker(t)
	gate := &gatedStore{Store: s.j.Segments}
	s.j.Segments = gate
	s.runningJob(t, psid(0), 530)
	request := s.ask(t, psid(0), 523)
	fire := s.settling(t, request)
	held, release := gate.hold(SegmentKey(s.r.hash, 523))
	fire <- time.Now()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the request did not look at the store again after it settled")
	}

	landing := s.ask(t, psid(0), 500)
	s.settling(t, landing) <- time.Now()
	s.reached(t, "the job where the viewer landed", 2, func() bool { return s.jobsAt(t, psid(0), 500) == 1 })
	landed := s.jobAt(t, psid(0), 500)
	release()
	look := s.holding(t, request) // Placed, it is told the viewer left it behind, and held for the job where it landed.
	if state := s.state(t, landed); state != "queued" {
		t.Fatalf("the request for segment 523 replaced the viewer's job at 500, where the viewer landed as it looked at the store: it is %s", state)
	}
	s.made(t, landed)
	look <- time.Now()
	if err := request.ended(t); !errors.Is(err, ErrSuperseded) {
		t.Errorf("the request for segment 523 ended with %v, want it superseded", err)
	}
	if jobs, live := s.jobsOf(t, psid(0)), s.liveJobs(t, psid(0)); jobs != 2 || live != 1 {
		t.Errorf("the viewer has %d jobs, %d of them live, want its earlier job and the one at 500, which is live", jobs, live)
	}
}

// A request the viewer has left behind that another viewer's job reaches joins nothing: joining would replace the
// viewer's own job, as starting one does.
func TestARequestTheViewerLeftBehindJoinsNoJobInPlaceOfItsOwn(t *testing.T) {
	s := newSeeker(t)
	s.runningJob(t, psid(1), 521) // Reaches 523.
	if err := s.j.Watch(context.Background(), s.r.viewer(psid(0)), s.r.hash, 523); err != nil {
		t.Fatal(err)
	}
	own := s.job(t, psid(0), 512) // The viewer asked for 523, and then for 512, where it has its job.
	left := s.request(t, psid(0), 523)
	waitFor(t, "the request to end or the viewer's job to be replaced", 30*time.Second, func() bool { return left.over() || s.state(t, own) != "queued" })
	if !left.over() {
		t.Fatalf("the request for segment 523, which the viewer left behind, joined another job and left the viewer's own %s", s.state(t, own))
	}
	if !errors.Is(left.err, ErrSuperseded) {
		t.Errorf("the request for segment 523 ended with %v, want it superseded", left.err)
	}
	if state := s.state(t, own); state != "queued" {
		t.Errorf("the viewer's job at 512 is %s, want it left queued", state)
	}
}

// A viewer who is stopped while its request settles is refused as stopped, once, though it asked for another segment
// before it was stopped.
func TestAViewerStoppedAsItSettlesIsRefusedAsStopped(t *testing.T) {
	s := newSeeker(t)
	s.runningJob(t, psid(0), 530)
	request := s.ask(t, psid(0), 523)
	fire := s.settling(t, request)
	s.settling(t, s.ask(t, psid(0), 512))
	stopped := segmentRefused.WithLabelValues("stopped")
	before := counterValue(t, stopped)
	if err := s.j.Stop(context.Background(), s.r.user, psid(0), "", ""); err != nil {
		t.Fatal(err)
	}
	fire <- time.Now()
	if err := request.ended(t); !errors.Is(err, ErrStopped) {
		t.Errorf("the request for segment 523 ended with %v after the viewer was stopped, want it refused as stopped", err)
	}
	if got := counterValue(t, stopped) - before; got != 1 {
		t.Errorf("%v stopped refusals counted, want 1", got)
	}
}

// A placement judges a stopped viewer before it judges where the viewer asked last, so a viewer who is stopped is
// refused as stopped, once, whatever it asked for before.
func TestAStoppedViewersPlacementIsRefusedAsStoppedWhereverItAskedLast(t *testing.T) {
	s := newSeeker(t)
	s.job(t, psid(0), 512)
	if err := s.j.Stop(context.Background(), s.r.user, psid(0), "", ""); err != nil {
		t.Fatal(err)
	}
	stopped := segmentRefused.WithLabelValues("stopped")
	before := counterValue(t, stopped)
	if _, _, err := s.j.ensure(context.Background(), s.r.spec, s.r.hash, psid(0), 523, 523); !errors.Is(err, ErrStopped) {
		t.Errorf("a stopped viewer's placement for segment 523, after it asked for 512, ended with %v, want it refused as stopped", err)
	}
	if got := counterValue(t, stopped) - before; got != 1 {
		t.Errorf("%v stopped refusals counted, want 1", got)
	}
}

// Postgres going away as a request checks whether to settle does not fail it: the read is made again when Postgres is
// back, as every other read a request waiting for a segment makes is, and the viewer's job is replaced as if it had not.
func TestASeekSettlesThroughPostgresGoingAway(t *testing.T) {
	st := newStack(t, 0)
	timers := newSettleTimers()
	st.jobs.QueueTimeout = time.Hour // No worker takes the viewer's job, and it stays live while the viewer seeks.
	st.jobs.NewTimer = timers.newTimer
	s := &seeker{r: st.r, j: st.jobs, timers: timers}
	s.runningJob(t, psid(0), 530)

	cut := st.replica.SeverOn("owner = $4 AND NOT reserved")
	a := s.ask(t, psid(0), 512)
	s.settling(t, a) <- time.Now()
	waitFor(t, "a job at the segment the viewer landed on", 30*time.Second, func() bool { return a.over() || s.jobsAt(t, psid(0), 512) == 1 })
	if a.over() {
		t.Fatalf("the request ended with %v when Postgres went away, want it to go on and start a job at 512", a.err)
	}
	select {
	case <-cut:
	default:
		t.Fatal("the proxy never saw the statement it was armed for, so Postgres was never away")
	}
}
