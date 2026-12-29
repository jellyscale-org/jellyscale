package main

import (
	"context"
	"testing"
	"time"

	"jellyscale/internal/transcode"
)

func TestDrainWorkerCompletesCleanlyAndStopsLivenessAfterWait(t *testing.T) {
	w := &transcode.Worker{ID: "w1"}
	livenessStopped := make(chan struct{})
	loopDone := make(chan struct{})
	cleanupCalled := make(chan struct{})

	var order []string
	drainWorker(w, func() {
		order = append(order, "stopLiveness")
		close(livenessStopped)
		close(loopDone)
	}, time.Second, time.Second, time.Second, []namedDone{
		{name: "making", done: loopDone},
	}, func(ctx context.Context) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("cleanup ctx has no deadline")
		}
		order = append(order, "cleanup")
		close(cleanupCalled)
	})

	select {
	case <-livenessStopped:
	default:
		t.Fatal("stopLiveness was not called")
	}
	select {
	case <-cleanupCalled:
	default:
		t.Fatal("cleanup was not called")
	}
	if len(order) != 2 || order[0] != "stopLiveness" || order[1] != "cleanup" {
		t.Fatalf("order = %v, want [stopLiveness cleanup]", order)
	}
}

func TestDrainWorkerBoundsStuckGoroutineAndTimeout(t *testing.T) {
	w := &transcode.Worker{ID: "w1"}
	neverDone := make(chan struct{})
	var livenessStopped, cleanupCalled bool

	drainWorker(w, func() {
		livenessStopped = true
	}, 20*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond, []namedDone{
		{name: "stuck", done: neverDone},
	}, func(context.Context) {
		cleanupCalled = true
	})

	if !livenessStopped {
		t.Fatal("stopLiveness was not called after drain timeout")
	}
	if !cleanupCalled {
		t.Fatal("cleanup was not called after stop timeout")
	}
}
