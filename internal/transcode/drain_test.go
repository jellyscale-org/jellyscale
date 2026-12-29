package transcode

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBeginDrainCancelsPrepareAndWaitsForLiveJob(t *testing.T) {
	w := &Worker{ID: "w1", MemoryBudget: 1 << 30, ScratchBudget: 1 << 30}
	w.setID()

	// Track one prepare job and one live viewer job.
	w.track(claimed{ID: 1, Prepare: true})
	w.track(claimed{ID: 2, Prepare: false})

	prepCtx, cancelPrep := context.WithCancelCause(context.Background())
	defer cancelPrep(nil)
	w.setJobCancel(1, cancelPrep)

	liveCtx, cancelLive := context.WithCancelCause(context.Background())
	defer cancelLive(nil)
	w.setJobCancel(2, cancelLive)

	if err := w.BeginDrain(context.Background()); err != nil {
		t.Fatalf("BeginDrain: %v", err)
	}
	if !w.isDraining() {
		t.Fatal("expected worker to be draining")
	}
	select {
	case <-w.drainChan():
	default:
		t.Fatal("expected drainChan to be closed")
	}
	if !errors.Is(context.Cause(prepCtx), errDraining) {
		t.Fatalf("prepare job cause = %v, want errDraining", context.Cause(prepCtx))
	}
	if liveCtx.Err() != nil {
		t.Fatalf("live job was cancelled immediately on BeginDrain: %v", context.Cause(liveCtx))
	}

	// WaitDrain must stay blocked while the live job is still tracked.
	waitDone := make(chan struct{})
	go func() {
		w.WaitDrain(context.Background())
		close(waitDone)
	}()
	// Prepare job exits first; WaitDrain must still wait for the live job.
	w.untrack(1)
	select {
	case <-waitDone:
		t.Fatal("WaitDrain returned while live job 2 was still running")
	case <-time.After(30 * time.Millisecond):
	}

	// Untracking the live job unblocks WaitDrain immediately.
	w.untrack(2)
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("WaitDrain did not return after last live job ended")
	}
}

func TestSetJobCancelCancelsLatePrepareJobDuringDrain(t *testing.T) {
	w := &Worker{ID: "w1"}
	w.track(claimed{ID: 7, Prepare: true})
	if err := w.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	prepCtx, cancelPrep := context.WithCancelCause(context.Background())
	defer cancelPrep(nil)
	w.setJobCancel(7, cancelPrep)
	if !errors.Is(context.Cause(prepCtx), errDraining) {
		t.Fatalf("late prepare job cause = %v, want errDraining", context.Cause(prepCtx))
	}
}

func TestDrainWaitsUntilRunClaimLoopStops(t *testing.T) {
	w := &Worker{ID: "w1"}
	w.markRunStarted()
	if err := w.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		w.WaitDrain(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("WaitDrain returned before claim loop stopped")
	case <-time.After(30 * time.Millisecond):
	}
	w.markClaimStopped()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WaitDrain did not return after claim loop stopped")
	}
}

func TestDrainErrorStateAndCause(t *testing.T) {
	state, reason := endState(context.Background(), errDraining)
	if state != "cancelled" {
		t.Fatalf("endState(errDraining) state = %q (%q), want cancelled", state, reason)
	}
	if cause := jobEndCause(context.Background(), errDraining, "interrupted", "", "", false); cause != "interrupted" {
		t.Fatalf("jobEndCause(errDraining) = %q, want interrupted", cause)
	}
}

func TestBeginDrainIdempotent(t *testing.T) {
	w := &Worker{ID: "w1"}
	if err := w.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	w.WaitDrain(ctx)
	if ctx.Err() != nil {
		t.Fatal("WaitDrain timed out on idle worker")
	}
}
