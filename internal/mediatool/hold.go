package mediatool

import (
	"context"
	"time"
)

type holdKey struct{}

// WithHold tells the stall watch of every run under ctx that the tools' reading
// is held on purpose while held says so, which is not a stall.
func WithHold(ctx context.Context, held func() bool) context.Context {
	return context.WithValue(ctx, holdKey{}, held)
}

// WithTimeout is context.WithTimeout whose time does not run while ctx is held
// (see WithHold), so that time held uses up none of a job's limit. Ask
// context.Cause whether the limit ended it: under a hold, Err says only that it
// was cancelled.
func WithTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	held, _ := ctx.Value(holdKey{}).(func() bool)
	if held == nil {
		return context.WithTimeout(ctx, timeout)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		tick := time.NewTicker(min(max(timeout/10, 10*time.Millisecond), time.Second))
		defer tick.Stop()
		var ran time.Duration
		for last := time.Now(); ran < timeout; {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if !held() {
					ran += now.Sub(last)
				}
				last = now
			}
		}
		cancel(context.DeadlineExceeded)
	}()
	return ctx, func() { cancel(nil) }
}
