package playback

import (
	"context"
	"testing"
	"time"
)

func TestServiceCloseFlushesEnqueuesAndBoundsTimeout(t *testing.T) {
	t.Run("flushes queued records before returning", func(t *testing.T) {
		svc := &Service{
			failCh:   make(chan failureRecord, 4),
			failDone: make(chan struct{}),
		}
		if !svc.enqueueFailure(failureRecord{kind: "refused"}) {
			t.Fatal("expected enqueue before Close to succeed")
		}
		if !svc.enqueueFailure(failureRecord{kind: "ended"}) {
			t.Fatal("expected second enqueue before Close to succeed")
		}
		var drained []string
		go func() {
			defer close(svc.failDone)
			for rec := range svc.failCh {
				drained = append(drained, rec.kind)
			}
		}()
		svc.Close(context.Background())
		if len(drained) != 2 || drained[0] != "refused" || drained[1] != "ended" {
			t.Fatalf("drained records = %v, want [refused ended]", drained)
		}
		if svc.enqueueFailure(failureRecord{kind: "refused"}) {
			t.Fatal("expected enqueue after Close to return false")
		}
	})

	t.Run("rejects enqueue after Close without starting writer", func(t *testing.T) {
		svc := &Service{}
		svc.Close(context.Background())
		if svc.enqueueFailure(failureRecord{kind: "refused"}) {
			t.Fatal("expected enqueue after Close to return false")
		}
		if svc.failCh != nil || svc.failDone != nil {
			t.Fatal("expected Close before first record not to allocate writer channels")
		}
	})

	t.Run("returns when ctx expires before writer finishes", func(t *testing.T) {
		svc := &Service{
			failCh:   make(chan failureRecord),
			failDone: make(chan struct{}),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			svc.Close(ctx)
		}()
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not return when ctx expired")
		}
	})
}
