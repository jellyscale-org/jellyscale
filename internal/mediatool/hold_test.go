package mediatool_test

import (
	"context"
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
