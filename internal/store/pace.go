package store

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Pace holds the reads that share it to a number of bytes a second, added up.
type Pace struct {
	rate  atomic.Int64 // 0 for no limit.
	mu    sync.Mutex
	due   time.Time // When the bytes given so far are paid for.
	now   func() time.Time
	pause func(ctx context.Context, wait time.Duration)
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

// Lift ends the limit, for reads already under way too: someone is now waiting.
func (pace *Pace) Lift() { pace.rate.Store(0) }

// paceLate is how late a reader may come back and still make the time up: a
// timer that woke late, or what was read being passed on. Later than that,
// nothing was being read, and such time is not saved up.
const paceLate = 100 * time.Millisecond

// wait holds a reader back until the n bytes it was given are paid for.
func (pace *Pace) wait(ctx context.Context, n int) error {
	rate := pace.rate.Load()
	if rate <= 0 || n <= 0 {
		return ctx.Err()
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
	return ctx.Err()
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
