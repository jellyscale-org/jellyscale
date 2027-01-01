package mediatool_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/mediatool"
)

// A tool whose reading is held on purpose makes no progress, and is not stalled
// for it, however long the hold lasts.
func TestAToolWhoseReadingIsHeldIsNotStalled(t *testing.T) {
	ctx := mediatool.WithHold(context.Background(), func() bool { return true })
	// Ten times the stall limit with nothing read or written.
	if _, err := mediatool.Run(ctx, "sleep", []string{"1"}, mediatool.Options{Stall: 100 * time.Millisecond}); err != nil {
		t.Fatalf("a held run ended with %v", err)
	}
}

// Time held does not count against a time limit; time not held does.
func TestATimeLimitDoesNotRunWhileHeld(t *testing.T) {
	var held atomic.Bool
	held.Store(true)
	ctx, cancel := mediatool.WithTimeout(mediatool.WithHold(context.Background(), held.Load), 100*time.Millisecond)
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatalf("a held limit ended: %v", context.Cause(ctx))
	case <-time.After(time.Second): // Ten times the limit.
	}
	held.Store(false)
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the limit never ended")
	}
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("the limit ended with %v, want the deadline", context.Cause(ctx))
	}
}
