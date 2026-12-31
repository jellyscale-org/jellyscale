package collection

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

func TestDVP7BackfillStateBackoffAndClear(t *testing.T) {
	var state dvBackfillState
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	if got := state.skipIDs(base); len(got) != 0 {
		t.Fatalf("initial skipIDs = %v, want empty", got)
	}

	if n := state.recordFailure("r1", base); n != 1 {
		t.Fatalf("attempt 1 = %d, want 1", n)
	}
	if got := state.skipIDs(base.Add(30 * time.Second)); !slices.Equal(got, []string{"r1"}) {
		t.Fatalf("skipIDs at +30s = %v, want [r1]", got)
	}
	if got := state.skipIDs(base.Add(dvBackfillBaseBackoff)); len(got) != 0 {
		t.Fatalf("skipIDs at base backoff = %v, want empty", got)
	}

	if n := state.recordFailure("r1", base); n != 2 {
		t.Fatalf("attempt 2 = %d, want 2", n)
	}
	if got := state.skipIDs(base.Add(dvBackfillBaseBackoff)); !slices.Equal(got, []string{"r1"}) {
		t.Fatalf("attempt 2 should back off 2x; skipIDs at 1x = %v", got)
	}
	if got := state.skipIDs(base.Add(2 * dvBackfillBaseBackoff)); len(got) != 0 {
		t.Fatalf("skipIDs at 2x backoff = %v, want empty", got)
	}

	if got := dvBackfillDelay(20); got != dvBackfillMaxBackoff {
		t.Fatalf("dvBackfillDelay(20) = %v, want %v", got, dvBackfillMaxBackoff)
	}

	state.clear("r1")
	if got := state.skipIDs(base); len(got) != 0 {
		t.Fatalf("skipIDs after clear = %v, want empty", got)
	}
}

func TestDVP7BackfillOutcome(t *testing.T) {
	storeErrs := []error{
		store.ErrUnreachable,
		store.ErrTimeout,
		store.ErrRefused,
		store.ErrInterrupted,
		store.ErrChanged,
		store.ErrNotFound,
		store.ErrFailed,
		fmt.Errorf("wrapped: %w", store.ErrUnreachable),
	}
	for _, err := range storeErrs {
		settle, retryStore := dvBackfillOutcome(err)
		if settle || !retryStore {
			t.Errorf("dvBackfillOutcome(%v) = (%v, %v), want (false, true)", err, settle, retryStore)
		}
	}

	settle, retryStore := dvBackfillOutcome(fmt.Errorf("probe: %w", library.ErrInvalidData))
	if !settle || retryStore {
		t.Errorf("ErrInvalidData = (%v, %v), want (true, false)", settle, retryStore)
	}

	for _, what := range []string{"packets before the first picture", "bytes", "requests", "tool output"} {
		settle, retryStore := dvBackfillOutcome(&library.Limit{What: what})
		if !settle || retryStore {
			t.Errorf("Limit(%q) = (%v, %v), want (true, false)", what, settle, retryStore)
		}
	}

	for _, what := range []string{"time", "memory"} {
		settle, retryStore := dvBackfillOutcome(&library.Limit{What: what})
		if settle || retryStore {
			t.Errorf("Limit(%q) = (%v, %v), want (false, false)", what, settle, retryStore)
		}
	}

	settle, retryStore = dvBackfillOutcome(errors.New("unexpected ffprobe exit"))
	if settle || retryStore {
		t.Errorf("unexpected error = (%v, %v), want (false, false)", settle, retryStore)
	}
}
