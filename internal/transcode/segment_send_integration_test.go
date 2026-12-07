//go:build integration

package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// How a segment reaches a viewer. A stored segment is sent while it is
// read, whole under a Content-Length that is its size, and a body that is short
// is never sent as a whole one. A request waiting for a segment asks the store
// nothing until Postgres says to look. The checks drive a server over HTTP that
// answers with Jobs.Segment and StoredSegment.Send, as a segment route does,
// over a store the test can watch, hold back and break. No worker runs: the
// test stores segments and records them as a worker would.

// watchedSegments is the transcode store, with what a test needs to withhold
// bytes, cut a body, fail a call, and count what was asked of it.
type watchedSegments struct {
	store.Store

	stats, opens, lists atomic.Int64
	live                atomic.Int64 // Bodies opened and not yet closed.

	mu        sync.Mutex
	statErr   func(key string) error
	afterStat func(key string)
	open      func(ctx context.Context, key string, offset int64) (io.ReadCloser, error) // nil: the real object.
	synth     map[string]int64                                                           // Objects that are not in the directory: key to size.
}

func (s *watchedSegments) set(change func(*watchedSegments)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

func (s *watchedSegments) reset() {
	s.set(func(s *watchedSegments) { s.statErr, s.afterStat, s.open, s.synth = nil, nil, nil, nil })
	s.stats.Store(0)
	s.opens.Store(0)
	s.lists.Store(0)
}

// requests is every request of any kind the store has had since reset.
func (s *watchedSegments) requests() int64 { return s.stats.Load() + s.opens.Load() + s.lists.Load() }

func (s *watchedSegments) Stat(ctx context.Context, key string) (store.Object, error) {
	s.stats.Add(1)
	s.mu.Lock()
	statErr, afterStat, synth := s.statErr, s.afterStat, s.synth
	s.mu.Unlock()
	if statErr != nil {
		if err := statErr(key); err != nil {
			return store.Object{}, err
		}
	}
	if size, ok := synth[key]; ok {
		return store.Object{Key: key, Size: size}, nil
	}
	object, err := s.Store.Stat(ctx, key)
	if err == nil && afterStat != nil {
		afterStat(key)
	}
	return object, err
}

func (s *watchedSegments) Open(ctx context.Context, key string, offset int64, version string) (io.ReadCloser, store.Object, error) {
	s.opens.Add(1)
	s.mu.Lock()
	open := s.open
	s.mu.Unlock()
	if open == nil {
		open = func(ctx context.Context, key string, offset int64) (io.ReadCloser, error) {
			body, _, err := s.Store.Open(ctx, key, offset, version)
			return body, err
		}
	}
	body, err := open(ctx, key, offset)
	if err != nil {
		return nil, store.Object{}, err
	}
	s.live.Add(1)
	return &watchedSegmentBody{ReadCloser: body, live: &s.live}, store.Object{}, nil
}

func (s *watchedSegments) List(ctx context.Context, prefix string) ([]store.Object, []store.Skipped, error) {
	s.lists.Add(1)
	return s.Store.List(ctx, prefix)
}

type watchedSegmentBody struct {
	io.ReadCloser
	live *atomic.Int64
	once sync.Once
}

func (b *watchedSegmentBody) Close() error {
	b.once.Do(func() { b.live.Add(-1) })
	return b.ReadCloser.Close()
}

// blob is n bytes no two stretches of which are alike, so a body cut and padded, shifted or
// taken from another object is told from the right one.
func blob(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

// heldBody gives the first `first` bytes of an object at once and the rest only when released; a read
// that waits ends when the request that opened it is cancelled or the body is closed.
type heldBody struct {
	data    []byte
	first   int
	release chan struct{}
	ctx     context.Context
	pos     int
	closed  chan struct{}
	once    sync.Once
	ended   chan struct{} // Closed when a read that waited was ended by the context or Close.
	endOnce sync.Once
}

func newHeldBody(ctx context.Context, data []byte, offset int64, first int, release chan struct{}, ended chan struct{}) *heldBody {
	return &heldBody{data: data, pos: int(offset), first: first, release: release, ctx: ctx, closed: make(chan struct{}), ended: ended}
}

func (g *heldBody) Read(p []byte) (int, error) {
	if g.pos >= len(g.data) {
		return 0, io.EOF
	}
	if g.pos >= g.first {
		select {
		case <-g.release:
		case <-g.ctx.Done():
			g.endOnce.Do(func() { close(g.ended) })
			return 0, g.ctx.Err()
		case <-g.closed:
			g.endOnce.Do(func() { close(g.ended) })
			return 0, io.ErrClosedPipe
		}
		g.first = len(g.data)
	}
	end := min(g.first, len(g.data))
	n := copy(p, g.data[g.pos:end])
	g.pos += n
	return n, nil
}

func (g *heldBody) Close() error { g.once.Do(func() { close(g.closed) }); return nil }

// shortBody is data and then err, as a body that ends early.
type shortBody struct {
	data []byte
	err  error
}

func (c *shortBody) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, c.err
	}
	n := copy(p, c.data)
	c.data = c.data[n:]
	return n, nil
}

func (*shortBody) Close() error { return nil }

// sender is one process that sends segments, over the rig's transcode store.
type sender struct {
	url   string
	store *watchedSegments
}

func (r *rig) sender(t *testing.T) *sender {
	t.Helper()
	jobs := r.jobs(t)
	watched := &watchedSegments{Store: r.segments}
	// No worker takes a job here, and a request waits as long as the test lets it.
	jobs.Segments, jobs.QueueTimeout, jobs.WaitTimeout = watched, time.Hour, 2*time.Minute
	viewer, spec, hash := r.viewer(psid(0)), r.spec, r.hash
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		n, err := strconv.Atoi(request.URL.Path[1:])
		if err != nil {
			http.NotFound(w, request)
			return
		}
		segment, err := jobs.Segment(request.Context(), spec, hash, viewer, n, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer segment.Close()
		// A segment that cannot be made whole ends the response short of its Content-Length.
		segment.Send(w, request.Method == http.MethodHead) //nolint:errcheck // The viewer sees the short body.
	}))
	t.Cleanup(server.Close)
	return &sender{url: server.URL, store: watched}
}

// segmentRig is a rig with senders, and the rows a worker would keep.
type segmentRig struct {
	*rig
	first, second *sender
	others        map[string]int64 // The other job rows by kind.
}

func newSegmentRig(t *testing.T) *segmentRig {
	t.Helper()
	r := newRig(t, nil)
	return &segmentRig{rig: r, first: r.sender(t), second: r.sender(t), others: map[string]int64{}}
}

// reset forgets what the last case stored and hooked, and its jobs.
func (k *segmentRig) reset(t *testing.T) {
	t.Helper()
	forget := func() {
		k.first.store.reset()
		k.second.store.reset()
		for n := -1; n < 8; n++ {
			k.segments.Delete(context.Background(), SegmentKey(k.hash, n)) //nolint:errcheck
		}
		k.exec(t, "TRUNCATE transcode_jobs, transcode_viewers")
		k.others = map[string]int64{}
	}
	forget()
	t.Cleanup(forget)
}

func (k *segmentRig) put(t *testing.T, n int, data []byte) {
	t.Helper()
	if err := k.segments.Put(context.Background(), SegmentKey(k.hash, n), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

// announce is what a worker does after it stores segment n (-1 is the init): the job row says it is
// stored, and a hint goes out. kind says whose job it is: "own" is the job the waiter waits on, "other"
// another viewer's and "helper" a helper's. withHint false is a hint lost.
func (k *segmentRig) announce(t *testing.T, kind string, n int, withHint bool) {
	t.Helper()
	ctx := context.Background()
	id, ok := k.others[kind]
	if !ok {
		var err error
		if kind == "own" {
			err = k.pool.QueryRow(ctx, "SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND owner <> 'someone else' ORDER BY id DESC LIMIT 1", k.hash).Scan(&id)
			k.exec(t, "UPDATE transcode_jobs SET state = 'running', worker = 'w9', lease_expires_at = now() + interval '1 hour' WHERE id = $1", id)
		} else {
			err = k.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, helper, output_version)
				VALUES ($1, '{}', 'someone else', 0, 0, 'running', 'w9', now() + interval '1 hour', $2, $3) RETURNING id`, k.hash, kind == "helper", playback.OutputVersion).Scan(&id)
		}
		if err != nil {
			t.Fatal(err)
		}
		k.others[kind] = id
	}
	k.exec(t, "UPDATE transcode_jobs SET next_segment = greatest(next_segment, $2, 1) WHERE id = $1", id, n+1)
	if withHint {
		Notify(ctx, k.pool, segmentHint(k.hash))
	}
}

// received is what a viewer's request got.
type received struct {
	status int
	length int64 // Content-Length, -1 when the response had none.
	body   []byte
	err    error // A body that did not end cleanly.
}

var oneShot = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// askSegment sends the request and returns when the response header arrives.
func askSegment(ctx context.Context, s *sender, n int) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", s.url+"/"+strconv.Itoa(n), nil)
	if err != nil {
		return nil, err
	}
	return oneShot.Do(request)
}

// fetchSegment reads a whole response; err is that of the header or of the body.
func fetchSegment(ctx context.Context, s *sender, n int) received {
	response, err := askSegment(ctx, s, n)
	if err != nil {
		return received{err: err, length: -1}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return received{status: response.StatusCode, length: response.ContentLength, body: body, err: err}
}

// answerBound is the wait for an answer that must come: ten times what any of them takes, so it bounds a hang.
const answerBound = 60 * time.Second

func mustReceive(t *testing.T, what string, answers <-chan received) received {
	t.Helper()
	select {
	case answer := <-answers:
		return answer
	case <-time.After(answerBound):
		t.Fatalf("%s: not answered", what)
		return received{}
	}
}

func (k *segmentRig) get(t *testing.T, n int) received {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), answerBound)
	defer cancel()
	return fetchSegment(ctx, k.first, n)
}

// wantWhole checks a reply is the object, whole, under a Content-Length that is its size.
func wantWhole(t *testing.T, what string, got received, want []byte) {
	t.Helper()
	switch {
	case got.err != nil:
		t.Errorf("%s: %v after %d of %d bytes", what, got.err, len(got.body), len(want))
	case got.status != 200:
		t.Errorf("%s: status %d: %.100s", what, got.status, got.body)
	case got.length != int64(len(want)):
		t.Errorf("%s: Content-Length %d, want %d", what, got.length, len(want))
	case !bytes.Equal(got.body, want):
		t.Errorf("%s: %d bytes that are not the object's %d", what, len(got.body), len(want))
	}
}

// wantAborted checks a reply was a 200 whose body was cut off: an error after fewer bytes than
// the Content-Length it promised, never a clean end and never padding.
func wantAborted(t *testing.T, what string, got received, want []byte) {
	t.Helper()
	switch {
	case got.status != 200 && got.err == nil:
		t.Errorf("%s: status %d: %.100s, want a 200 whose body is aborted", what, got.status, got.body)
	case got.err == nil:
		t.Errorf("%s: the body ended cleanly after %d bytes of a Content-Length of %d", what, len(got.body), got.length)
	case int64(len(got.body)) >= got.length:
		t.Errorf("%s: %d bytes arrived of a Content-Length of %d, and still an error: %v", what, len(got.body), got.length, got.err)
	case !bytes.HasPrefix(want, got.body):
		t.Errorf("%s: the %d bytes that arrived are not the start of the object", what, len(got.body))
	}
}

// wantNoneOpen waits for every body the store opened to be closed: a response that ended closes what it opened.
func wantNoneOpen(t *testing.T, what string, s *watchedSegments) {
	t.Helper()
	waitFor(t, what+": every object opened to be closed", answerBound, func() bool { return s.live.Load() == 0 })
}

func TestSegmentResponse(t *testing.T) {
	k := newSegmentRig(t)
	cases := []struct {
		name string
		run  func(t *testing.T, k *segmentRig)
	}{
		{"is sent while it is read", sentWhileRead},
		{"an empty object is not there yet", func(t *testing.T, k *segmentRig) { notThereYet(t, k, true) }},
		{"an absent object is not there yet", func(t *testing.T, k *segmentRig) { notThereYet(t, k, false) }},
		{"a body cut early that a reopen completes is sent whole", cutThenCompleted},
		{"a cut that nothing was sent of waits and reads again", cutBeforeAnything},
		{"a cut after some was sent is aborted, never a clean end", cutAfterSome},
		{"a store failure before anything is sent is an error and no job", storeFails},
		{"an object replaced by one of another size is never cut to the old length", replacedAfterSize},
		{"every object opened is closed when the response ends", closedWhenDone},
		{"a viewer who leaves mid-segment ends the read", leavesMidSegment},
		{"a stored segment costs one Stat and one Open", oneStatOneOpen},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k.reset(t)
			c.run(t, k)
		})
	}
}

// Init and media, both: the viewer has the segment's first bytes while the store has not given the rest,
// and gets the object's bytes unchanged under a Content-Length equal to its size (over 2048 bytes: net/http
// adds the header to a smaller body by itself).
func sentWhileRead(t *testing.T, k *segmentRig) {
	for _, n := range []int{-1, 2} {
		data := blob(int64(n)+10, 256<<10)
		k.put(t, n, data)
		release, ended := make(chan struct{}), make(chan struct{})
		k.first.store.set(func(s *watchedSegments) {
			s.open = func(ctx context.Context, _ string, offset int64) (io.ReadCloser, error) {
				return newHeldBody(ctx, data, offset, 8192, release, ended), nil
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), answerBound)
		response, err := askSegment(ctx, k.first, n)
		if err != nil {
			t.Fatalf("segment %d: nothing was sent while the store held back all but 8192 of %d bytes: %v", n, len(data), err)
		}
		first := make([]byte, 8192)
		if _, err := io.ReadFull(response.Body, first); err != nil || !bytes.Equal(first, data[:8192]) {
			t.Fatalf("segment %d: the first 8192 bytes while the store held back the rest: %v", n, err)
		}
		close(release)
		response.Body.Close()
		cancel()
		if response.ContentLength != int64(len(data)) {
			t.Errorf("segment %d: Content-Length %d on the response that began while the store held back the rest, want %d", n, response.ContentLength, len(data))
		}
		// Again, to read it all: the same object is sent whole once the store gives it.
		k.first.store.reset()
		wantWhole(t, fmt.Sprintf("segment %d after the viewer had it released", n), k.get(t, n), data)
	}
}

// waitsFor asks for segment n, checks that it goes unanswered for a window, and
// returns where the answer will arrive. A window is how long a request has not
// been answered, not a speed: a build that answers, with a 200 or an error, fails it.
func waitsFor(t *testing.T, k *segmentRig, n int) (<-chan received, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), answerBound)
	answers := make(chan received, 1)
	go func() { answers <- fetchSegment(ctx, k.first, n) }()
	select {
	case got := <-answers:
		cancel()
		t.Fatalf("request for segment %d was answered (status %d, %d bytes, %v), want it left waiting", n, got.status, len(got.body), got.err)
	case <-time.After(2 * time.Second):
	}
	return answers, cancel
}

// An absent or zero-length object is not there yet: the request waits and asks again, and never
// answers 200 with an empty body.
func notThereYet(t *testing.T, k *segmentRig, empty bool) {
	for _, n := range []int{-1, 2} {
		if empty {
			k.put(t, n, nil)
		}
		waiting, cancel := waitsFor(t, k, n)
		data := blob(int64(n)+20, 64<<10)
		k.put(t, n, data)
		k.announce(t, "own", n, true)
		wantWhole(t, "the request that waited", mustReceive(t, "the waiting request", waiting), data)
		cancel()
		k.reset(t)
	}
}

// A body that ends early mid-segment and that a reopen at that offset completes is sent whole, at
// several offsets of one segment, with no abort.
func cutThenCompleted(t *testing.T, k *segmentRig) {
	data := blob(30, 256<<10)
	k.put(t, 2, data)
	s := k.first.store
	for _, at := range []int{1, 4097, 100_000, 131_072, 262_143} {
		var cutOnce atomic.Bool
		s.set(func(s *watchedSegments) {
			s.open = func(ctx context.Context, key string, offset int64) (io.ReadCloser, error) {
				body, _, err := s.Store.Open(ctx, key, offset, "")
				if err != nil || offset != 0 || !cutOnce.CompareAndSwap(false, true) {
					return body, err
				}
				body.Close()
				return &shortBody{data: data[:at], err: io.ErrUnexpectedEOF}, nil
			}
		})
		s.opens.Store(0)
		wantWhole(t, fmt.Sprintf("a body cut at %d", at), k.get(t, 2), data)
		if s.opens.Load() < 2 {
			t.Errorf("a body cut at %d: the store was opened %d times, so the cut never happened", at, s.opens.Load())
		}
	}
}

// A body that gives nothing and ends early, however often it is reopened, is not a segment: nothing was
// sent, so the request waits and reads it again, and is answered whole once the object is whole.
func cutBeforeAnything(t *testing.T, k *segmentRig) {
	data := blob(31, 256<<10)
	k.put(t, 2, data)
	k.first.store.set(func(s *watchedSegments) {
		s.open = func(context.Context, string, int64) (io.ReadCloser, error) {
			return &shortBody{err: io.ErrUnexpectedEOF}, nil
		}
	})
	waiting, cancel := waitsFor(t, k, 2)
	defer cancel()
	k.first.store.reset()
	k.announce(t, "own", 2, true)
	wantWhole(t, "the request that waited", mustReceive(t, "the waiting request", waiting), data)
}

// Cut short after some was sent, however often it is reopened: the response is aborted, in whichever way the
// store ends the body, and a later request is served whole once the object is whole.
func cutAfterSome(t *testing.T, k *segmentRig) {
	data := blob(32, 256<<10)
	k.put(t, 2, data)
	for _, how := range []struct {
		name string
		err  error
	}{{"unexpected EOF", io.ErrUnexpectedEOF}, {"a clean EOF", io.EOF}, {"a read error", errors.New("disk read failed")}} {
		const at = 100_000
		k.first.store.set(func(s *watchedSegments) {
			s.open = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
				if offset == 0 {
					return &shortBody{data: data[:at], err: how.err}, nil
				}
				return &shortBody{err: how.err}, nil // Nothing more, however it is reopened.
			}
		})
		wantAborted(t, "ended by "+how.name, k.get(t, 2), data)
		k.first.store.reset()
		wantWhole(t, "after the object was whole, ended by "+how.name, k.get(t, 2), data)
	}
}

// A store failure that is not "not found" before anything is sent is an error, and starts no job.
func storeFails(t *testing.T, k *segmentRig) {
	data := blob(33, 64<<10)
	for _, c := range []struct {
		name string
		set  func(*watchedSegments)
	}{
		{"Stat fails", func(s *watchedSegments) { s.statErr = func(string) error { return errors.New("stat failed") } }},
		{"Stat times out", func(s *watchedSegments) { s.statErr = func(string) error { return context.DeadlineExceeded } }},
		{"Open fails", func(s *watchedSegments) {
			s.open = func(context.Context, string, int64) (io.ReadCloser, error) { return nil, errors.New("open failed") }
		}},
		{"Open times out", func(s *watchedSegments) {
			s.open = func(context.Context, string, int64) (io.ReadCloser, error) { return nil, context.DeadlineExceeded }
		}},
	} {
		k.put(t, 2, data)
		k.first.store.set(c.set)
		if got := k.get(t, 2); got.err != nil || got.status < 500 {
			t.Errorf("%s: answered %d with %d bytes (%v), want an error status", c.name, got.status, len(got.body), got.err)
		}
		if jobs := k.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 0 {
			t.Errorf("%s: %d jobs were started; a store failure is not a segment that is not there yet", c.name, jobs)
		}
		k.first.store.reset()
	}
}

// An object replaced after its size was read is one object whole under its own length, or aborted: never
// the new object's bytes cut to the old length.
func replacedAfterSize(t *testing.T, k *segmentRig) {
	old := blob(34, 256<<10)
	for _, size := range []int{100_000, 400_000} {
		replacement := blob(35, size)
		k.put(t, 2, old)
		var swapped atomic.Bool
		k.first.store.set(func(s *watchedSegments) {
			s.afterStat = func(string) {
				if swapped.CompareAndSwap(false, true) {
					k.put(t, 2, replacement)
				}
			}
		})
		got := k.get(t, 2)
		switch {
		case got.err == nil && got.status == 200 && got.length == int64(len(old)) && bytes.Equal(got.body, old):
		case got.err == nil && got.status == 200 && got.length == int64(len(replacement)) && bytes.Equal(got.body, replacement):
		case got.err != nil && got.status == 200 && int64(len(got.body)) < got.length:
		default:
			t.Errorf("object replaced by %d bytes after its size was read: status %d, Content-Length %d, %d bytes, error %v; want one object whole or an aborted response", size, got.status, got.length, len(got.body), got.err)
		}
		k.first.store.reset()
	}
}

// A response that ends closes what it opened, whether it was complete or aborted.
func closedWhenDone(t *testing.T, k *segmentRig) {
	data := blob(36, 256<<10)
	k.put(t, 2, data)
	s := k.first.store
	wantWhole(t, "complete", k.get(t, 2), data)
	wantNoneOpen(t, "after a complete response", s)
	s.set(func(s *watchedSegments) {
		s.open = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
			return &shortBody{data: data[:100_000*(1-min(int(offset), 1))], err: io.ErrUnexpectedEOF}, nil
		}
	})
	k.get(t, 2) // Aborted.
	wantNoneOpen(t, "after an aborted response", s)
}

// A viewer who goes away mid-segment ends the read from the store, and what was opened is closed.
func leavesMidSegment(t *testing.T, k *segmentRig) {
	data := blob(37, 256<<10)
	k.put(t, 2, data)
	release, ended := make(chan struct{}), make(chan struct{})
	k.first.store.set(func(s *watchedSegments) {
		s.open = func(ctx context.Context, _ string, offset int64) (io.ReadCloser, error) {
			return newHeldBody(ctx, data, offset, 8192, release, ended), nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), answerBound)
	defer cancel()
	response, err := askSegment(ctx, k.first, 2)
	if err != nil {
		t.Fatalf("nothing was sent while the store held back the rest: %v", err)
	}
	if _, err := io.ReadFull(response.Body, make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	response.Body.Close() // The viewer leaves.
	select {
	case <-ended:
	case <-time.After(answerBound):
		t.Fatal("the read from the store was still waiting a minute after the viewer left")
	}
	wantNoneOpen(t, "after the viewer left", k.first.store)
}

// A segment already in the store costs at most one Stat and one Open of the store when no body is cut and
// nothing else (no List).
func oneStatOneOpen(t *testing.T, k *segmentRig) {
	for _, n := range []int{-1, 2} {
		data := blob(int64(n)+40, 256<<10)
		k.put(t, n, data)
		s := k.first.store
		s.reset()
		wantWhole(t, fmt.Sprintf("segment %d", n), k.get(t, n), data)
		if s.stats.Load() > 1 || s.opens.Load() > 1 || s.lists.Load() != 0 {
			t.Errorf("segment %d: the store had %d Stat, %d Open and %d List requests, want at most 1, 1 and 0", n, s.stats.Load(), s.opens.Load(), s.lists.Load())
		}
	}
}

// A segment of a stream that went on from another is led by that stream's init
// segment, under a Content-Length that counts both.
func TestASegmentLedByAnInitSegmentIsSentAfterItUnderALengthThatCountsBoth(t *testing.T) {
	segments := store.NewPosix(t.TempDir())
	lead, data := blob(60, 1024), blob(61, 64<<10)
	if err := segments.Put(context.Background(), SegmentKey("spec", 0), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	segment, err := (&Jobs{Segments: segments}).Stored(context.Background(), "spec", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer segment.Close()
	segment.StartWith(lead)
	sent := httptest.NewRecorder()
	if err := segment.Send(sent, false); err != nil {
		t.Fatal(err)
	}
	want := append(bytes.Clone(lead), data...)
	if got := sent.Header().Get("Content-Length"); got != strconv.Itoa(len(want)) || !bytes.Equal(sent.Body.Bytes(), want) {
		t.Errorf("Content-Length %s and %d bytes sent, want the init segment and then the segment, %d bytes", got, sent.Body.Len(), len(want))
	}
}

// What a process holds for each viewer who is mid-segment.
const (
	memoryViewers          = 16
	memorySegmentSize      = 16 << 20 // A copied segment of a 4K film: tens of MB.
	segmentMemoryPerViewer = 1 << 20  // At most a sixteenth of the segment, and the same for a segment of any size.
)

// generated is a segment of any size that is never held: byte i of it is a function of i, so that what a
// viewer is sent is checked without the test keeping the object either.
type generated struct {
	size, pos int64
	served    *atomic.Int64
}

func patternAt(i int64) byte { return byte(i*7 + i>>9) }

func (g *generated) Read(p []byte) (int, error) {
	if g.pos >= g.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), g.size-g.pos))
	for i := range n {
		p[i] = patternAt(g.pos + int64(i))
	}
	g.pos += int64(n)
	g.served.Add(int64(n))
	return n, nil
}

func (*generated) Close() error { return nil }

// At least 16 viewers are each mid-segment at once, on copy segments of 16 MiB, each having received part
// of its segment and stopped reading. The process's peak heap growth stays under the viewers times the
// per-viewer bound (a sixteenth of the segment, whatever its size). A build that holds a segment whole
// holds 256 MiB; one that reads ahead of a viewer who has stopped reads on until the whole segment is
// held, and so does the same.
func TestStreamMemoryDoesNotGrowWithViewersOrSegments(t *testing.T) {
	k := newSegmentRig(t)
	k.reset(t)
	var served atomic.Int64
	sizes := map[string]int64{}
	const segments = 6
	for n := range segments {
		sizes[SegmentKey(k.hash, n)] = memorySegmentSize
	}
	k.first.store.set(func(s *watchedSegments) {
		s.synth = sizes
		s.open = func(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
			return &generated{size: memorySegmentSize, pos: offset, served: &served}, nil
		}
	})

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stopSampling := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
			select {
			case <-stopSampling:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*answerBound)
	defer cancel()
	const held = 64 << 10            // What each viewer reads before it stops.
	var got, finished sync.WaitGroup // got: mid-segment; finished: gone.
	release := make(chan struct{})
	for v := range memoryViewers {
		got.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			reached := false
			defer func() {
				if !reached {
					got.Done()
				}
			}()
			response, err := askSegment(ctx, k.first, v%segments)
			if err != nil {
				t.Errorf("viewer %d: no response: %v", v, err)
				return
			}
			defer response.Body.Close()
			first := make([]byte, held)
			if _, err := io.ReadFull(response.Body, first); err != nil {
				t.Errorf("viewer %d: %v", v, err)
				return
			}
			want := make([]byte, held)
			for i := range want {
				want[i] = patternAt(int64(i))
			}
			if !bytes.Equal(first, want) || response.ContentLength != memorySegmentSize {
				t.Errorf("viewer %d: the first bytes were not the object's, or Content-Length %d", v, response.ContentLength)
			}
			reached = true
			got.Done() // Mid-segment: it has stopped reading, and stays until released.
			<-release
		}()
	}
	got.Wait()
	// Wait until the process has stopped reading from the store: what it will hold is held.
	var last int64 = -1
	for stable := 0; stable < 4; {
		time.Sleep(300 * time.Millisecond)
		if now := served.Load(); now == last {
			stable++
		} else {
			stable, last = 0, now
		}
	}
	runtime.GC()
	var live runtime.MemStats
	runtime.ReadMemStats(&live)
	if live.HeapAlloc > peak.Load() {
		peak.Store(live.HeapAlloc)
	}
	close(stopSampling)
	<-sampled
	close(release)
	finished.Wait()

	growth := int64(peak.Load()) - int64(base.HeapAlloc)
	ceiling := int64(memoryViewers) * segmentMemoryPerViewer
	t.Logf("%d viewers mid-segment of %d MiB segments: the store gave %d MiB, peak heap growth %d KiB, ceiling %d KiB", memoryViewers, memorySegmentSize>>20, served.Load()>>20, growth>>10, ceiling>>10)
	if growth > ceiling {
		t.Errorf("peak heap growth %d KiB with %d viewers mid-segment, want under %d KiB (%d KiB per viewer, whatever the segment's size)", growth>>10, memoryViewers, ceiling>>10, segmentMemoryPerViewer>>10)
	}
	wantNoneOpen(t, "after the viewers left", k.first.store)
}

// A request waiting for a segment makes no store request of any kind after its first look, over a wait of at
// least 5 seconds in which three other segments of the spec are stored, recorded and hinted. It looks
// again when its job is cancelled, and once its own segment is stored and recorded it is answered, with at
// most one Stat and one Open of the store after the window.
func TestWaitingRequestAsksTheStoreNothingUntilItsSegmentIsStored(t *testing.T) {
	k := newSegmentRig(t)
	k.reset(t)
	const n = 4
	s := k.first.store
	ctx, cancel := context.WithTimeout(context.Background(), 4*answerBound)
	defer cancel()
	answer := make(chan received, 1)
	go func() { answer <- fetchSegment(ctx, k.first, n) }()
	waitFor(t, "the waiting request's job and its first look at the store", answerBound, func() bool {
		return k.count(t, "SELECT count(*) FROM transcode_jobs") >= 1 && s.requests() >= 1
	})
	time.Sleep(time.Second) // Whatever else the first look does is done.
	mark := s.requests()

	// Over 5 seconds, three other segments of the spec are stored, recorded and hinted.
	for i := range 3 {
		k.put(t, i, blob(int64(i), 4096))
		k.announce(t, "other", i, true)
		time.Sleep(1800 * time.Millisecond)
	}
	if during := s.requests() - mark; during != 0 {
		t.Errorf("the waiting request made %d store requests (%d Stat, %d Open, %d List in all) over a wait of 5 seconds in which other segments of its spec were stored and hinted, want none", during, s.stats.Load(), s.opens.Load(), s.lists.Load())
	}
	select {
	case got := <-answer:
		t.Fatalf("answered (status %d, %d bytes) before its segment was stored", got.status, len(got.body))
	default:
	}

	// Its job is cancelled: it looks once more, and goes on waiting.
	k.exec(t, "UPDATE transcode_jobs SET state = 'cancelled' WHERE state = 'queued'")
	Notify(ctx, k.pool, segmentHint(k.hash))
	waitFor(t, "the request to look once more when its job was cancelled", answerBound, func() bool { return s.requests() > mark })

	data := blob(99, 128<<10)
	s.stats.Store(0)
	s.opens.Store(0)
	k.put(t, n, data)
	k.announce(t, "other", n, true)
	wantWhole(t, "the waiting request", mustReceive(t, "the waiting request", answer), data)
	if s.stats.Load() > 2 || s.opens.Load() > 1 {
		t.Errorf("once its segment was stored the request made %d Stat and %d Open requests, want at most one Open and the Stat of the look", s.stats.Load(), s.opens.Load())
	}
}

// A waiting request is answered once its segment is stored and recorded, whichever job stored it (the one
// it waits on, another viewer's, a helper's), several waiters of one segment at once and waiters on two
// processes, with the hint sent and with every hint lost (the poll of Postgres answers it).
func TestWaitersAreAnsweredWhicheverJobStoredTheSegment(t *testing.T) {
	k := newSegmentRig(t)
	const n = 4
	for _, kind := range []string{"own", "other", "helper"} {
		for _, hint := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s job, hint sent %v", kind, hint), func(t *testing.T) {
				k.reset(t)
				ctx, cancel := context.WithTimeout(context.Background(), 4*answerBound)
				defer cancel()
				const onFirst, onSecond = 3, 2
				answers := make(chan received, onFirst+onSecond)
				for i := range onFirst + onSecond {
					process := k.first
					if i >= onFirst {
						process = k.second
					}
					go func() { answers <- fetchSegment(ctx, process, n) }()
				}
				waitFor(t, "a job and a first look in each process", answerBound, func() bool {
					return k.count(t, "SELECT count(*) FROM transcode_jobs") >= 1 && k.first.store.requests() >= 1 && k.second.store.requests() >= 1
				})
				time.Sleep(time.Second) // Every waiter is in its wait.
				data := blob(int64(len(kind))+50, 192<<10)
				k.put(t, n, data)
				k.announce(t, kind, n, hint)
				for i := range onFirst + onSecond {
					wantWhole(t, fmt.Sprintf("waiter %d", i), mustReceive(t, "a waiter", answers), data)
				}
			})
		}
	}
}
