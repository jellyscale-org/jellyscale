package store

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Pace holds the reads that share it to a number of bytes a second, added up,
// and can stop them all where they are for a while.
type Pace struct {
	rate atomic.Int64 // 0 for no limit.
	mu   sync.Mutex
	due  time.Time // When the bytes given so far are paid for.
	// held is closed by the release of a hold, and nil while there is none.
	held   chan struct{}
	lifted bool
	now    func() time.Time
	pause  func(ctx context.Context, wait time.Duration)
}

// NewPace returns a Pace of bytesPerSecond.
func NewPace(bytesPerSecond int64) *Pace {
	pace := &Pace{now: time.Now, pause: func(ctx context.Context, wait time.Duration) {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}}
	pace.rate.Store(bytesPerSecond)
	return pace
}

// Lift ends the limit and any hold, for good and for reads already under way
// too: someone is now waiting.
func (pace *Pace) Lift() {
	pace.rate.Store(0)
	pace.mu.Lock()
	defer pace.mu.Unlock()
	pace.lifted = true
	pace.release()
}

// Hold stops the reads where they are while hold is true. A reader is stopped
// after the bytes it has in hand, so no call to the disk waits on it.
func (pace *Pace) Hold(hold bool) {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	switch {
	case !hold:
		pace.release()
	case pace.held == nil && !pace.lifted:
		pace.held = make(chan struct{})
	}
}

// release ends the hold. The caller has the lock.
func (pace *Pace) release() {
	if pace.held != nil {
		close(pace.held)
		pace.held = nil
	}
}

// Held says whether the reads are stopped on purpose.
func (pace *Pace) Held() bool { return pace.holding() != nil }

func (pace *Pace) holding() <-chan struct{} {
	pace.mu.Lock()
	defer pace.mu.Unlock()
	return pace.held
}

// paceLate is how late a reader may come back and still make the time up: a
// timer that woke late, or what was read being passed on. Later than that,
// nothing was being read, and such time is not saved up.
const paceLate = 100 * time.Millisecond

// wait holds a reader back until the n bytes it was given are paid for, and for
// as long as the reads are held.
func (pace *Pace) wait(ctx context.Context, n int) error {
	pace.pay(ctx, n)
	if held := pace.holding(); held != nil {
		select {
		case <-ctx.Done():
		case <-held:
		}
	}
	return ctx.Err()
}

func (pace *Pace) pay(ctx context.Context, n int) {
	rate := pace.rate.Load()
	if rate <= 0 || n <= 0 {
		return
	}
	pace.mu.Lock()
	now := pace.now()
	if pace.due.Before(now.Add(-paceLate)) {
		pace.due = now
	}
	pace.due = pace.due.Add(time.Duration(n) * time.Second / time.Duration(rate))
	wait := pace.due.Sub(now)
	pace.mu.Unlock()
	if wait > 0 {
		pace.pause(ctx, wait)
	}
}

// SlowReadAllowance is the time a job that reads size bytes once at
// bytesPerSecond is allowed on top of its own limit: twice the read itself.
func SlowReadAllowance(size, bytesPerSecond int64) time.Duration {
	if bytesPerSecond <= 0 {
		return 0
	}
	return time.Duration(2*size/bytesPerSecond) * time.Second
}

// Paced is files with what is read from them held to pace.
func Paced(files Store, pace *Pace) Store { return paced{Store: files, pace: pace} }

type paced struct {
	Store
	pace *Pace
}

// SlowReadAllowance is the time reading size bytes through these files may take
// for the limit alone.
func (p paced) SlowReadAllowance(size int64) time.Duration {
	return SlowReadAllowance(size, p.pace.rate.Load())
}

func (p paced) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, Object, error) {
	body, object, err := p.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return pacedBody{ReadCloser: body, ctx: ctx, pace: p.pace}, object, nil
}

func (p paced) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	read, err := p.Store.ReadRange(ctx, key, from, length, version)
	if err != nil {
		return nil, err
	}
	return read, p.pace.wait(ctx, len(read))
}

type pacedBody struct {
	io.ReadCloser
	ctx  context.Context
	pace *Pace
}

func (body pacedBody) Read(p []byte) (int, error) {
	// No more than a quarter second's worth at once, so no wait is long.
	if rate := body.pace.rate.Load(); rate > 0 && int64(len(p)) > max(rate/4, 1) {
		p = p[:max(rate/4, 1)]
	}
	n, err := body.ReadCloser.Read(p)
	if stopped := body.pace.wait(body.ctx, n); stopped != nil {
		return n, stopped
	}
	return n, err
}
