package transcode

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBeginDrainCancelsPrepareAndWaitsForAllJobs(t *testing.T) {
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

	// WaitDrain must stay blocked while any job is still tracked.
	waitDone := make(chan struct{})
	go func() {
		w.WaitDrain(context.Background())
		close(waitDone)
	}()
	// Live job exits first; WaitDrain still waits for cancelled prepare job teardown.
	w.untrack(2)
	select {
	case <-waitDone:
		t.Fatal("WaitDrain returned while prepare job 1 was still tearing down")
	case <-time.After(30 * time.Millisecond):
	}

	// Untracking the last job unblocks WaitDrain immediately.
	w.untrack(1)
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("WaitDrain did not return after last job ended")
	}
}

func TestWithDrainCancel(t *testing.T) {
	// Cancels immediately when BeginDrain fires during setup.
	w1 := &Worker{ID: "w1"}
	setupCtx, stopSetup := w1.withDrainCancel(context.Background())
	defer stopSetup()
	if err := w1.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-setupCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("setupCtx did not cancel on BeginDrain")
	}
	if !errors.Is(context.Cause(setupCtx), errDraining) {
		t.Fatalf("setupCtx cause = %v, want errDraining", context.Cause(setupCtx))
	}

	// Does not cancel after stopSetup returns.
	w2 := &Worker{ID: "w2"}
	setupCtx2, stopSetup2 := w2.withDrainCancel(context.Background())
	stopSetup2()
	if err := w2.BeginDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-setupCtx2.Done():
		t.Fatal("setupCtx2 cancelled after stopSetup returned")
	case <-time.After(30 * time.Millisecond):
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
