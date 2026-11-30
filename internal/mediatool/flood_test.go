package mediatool_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"jellyscale/internal/mediatool"
	"jellyscale/internal/testenv"
)

// A tool that never stops writing looks busy for ever to a stall check.
func TestAToolThatKeepsWritingPastTheBoundIsEnded(t *testing.T) {
	testenv.Shims(t, map[string]string{"ffprobe": `while :; do head -c 262144 /dev/zero; done`})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // Only ends a run that nothing else does.
	defer cancel()
	_, err := mediatool.Run(ctx, "ffprobe", nil, mediatool.Options{Stall: time.Minute})
	if ctx.Err() != nil || !errors.Is(err, mediatool.ErrOutput) || mediatool.FileFailure(err) {
		t.Errorf("the run ended with %v (our bound on the test: %v); want it ended for its output, not the file", err, ctx.Err())
	}
}
