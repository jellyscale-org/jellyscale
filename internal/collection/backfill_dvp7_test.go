package collection

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

func TestDVP7BackfillStateBackoffClearAndPrune(t *testing.T) {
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

	// Entries expired longer than 2*dvBackfillMaxBackoff are pruned cleanly.
	state.skipIDs(base.Add(3 * dvBackfillMaxBackoff))
	if _, ok := state.retries["r1"]; ok {
		t.Fatalf("expected long-expired retry entry to be pruned")
	}

	state.recordFailure("r2", base)
	state.clear("r2")
	if got := state.skipIDs(base); len(got) != 0 {
		t.Fatalf("skipIDs after clear = %v, want empty", got)
	}
}

func TestClassifyDVP7Error(t *testing.T) {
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
		if got := classifyDVP7Error(err, false); got != dvActionStoreFault {
			t.Errorf("classifyDVP7Error(%v, false) = %v, want dvActionStoreFault", err, got)
		}
	}

	// Probe timeouts must never settle to "unknown", even when wrapped as a raw
	// context error or signal kill from probeCtx cancellation.
	if got := classifyDVP7Error(errors.New("ffprobe: signal: killed"), true); got != dvActionRetryForever {
		t.Errorf("timedOut signal kill = %v, want dvActionRetryForever", got)
	}
	if got := classifyDVP7Error(fmt.Errorf("store: %w", context.DeadlineExceeded), false); got != dvActionRetryForever {
		t.Errorf("DeadlineExceeded = %v, want dvActionRetryForever", got)
	}
	if got := classifyDVP7Error(context.Canceled, false); got != dvActionRetryForever {
		t.Errorf("Canceled = %v, want dvActionRetryForever", got)
	}

	// Environmental/resource limits must never settle to "unknown".
	for _, what := range []string{"time", "memory"} {
		if got := classifyDVP7Error(&library.Limit{What: what}, false); got != dvActionRetryForever {
			t.Errorf("Limit(%q) = %v, want dvActionRetryForever", what, got)
		}
	}

	// Unclassified non-file errors (including signal kill / crash) never poison.
	if got := classifyDVP7Error(errors.New("unexpected ffprobe exit"), false); got != dvActionRetryForever {
		t.Errorf("non-FileFailure error = %v, want dvActionRetryForever", got)
	}
	_, killedErr := mediatool.Run(context.Background(), "sh", []string{"-c", "kill -9 $$"}, mediatool.Options{})
	if got := classifyDVP7Error(fmt.Errorf("ffprobe: %w", killedErr), false); got != dvActionRetryForever {
		t.Errorf("external SIGKILL = %v, want dvActionRetryForever", got)
	}

	// Deterministic invalid data and per-file limits settle immediately.
	if got := classifyDVP7Error(fmt.Errorf("probe: %w", library.ErrInvalidData), false); got != dvActionSettleNow {
		t.Errorf("ErrInvalidData = %v, want dvActionSettleNow", got)
	}
	for _, what := range []string{"packets before the first picture", "bytes", "requests", "tool output"} {
		if got := classifyDVP7Error(&library.Limit{What: what}, false); got != dvActionSettleNow {
			t.Errorf("Limit(%q) = %v, want dvActionSettleNow", what, got)
		}
	}

	// Completed file-level non-zero exit retries bounded before settling.
	_, exitErr := mediatool.Run(context.Background(), "sh", []string{"-c", "exit 1"}, mediatool.Options{})
	if got := classifyDVP7Error(fmt.Errorf("ffprobe: %w", exitErr), false); got != dvActionRetryBounded {
		t.Errorf("completed exit 1 = %v, want dvActionRetryBounded", got)
	}
}
