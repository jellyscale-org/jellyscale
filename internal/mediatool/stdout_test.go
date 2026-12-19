package mediatool_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/mediatool"
	"jellyscale/internal/testenv"
)

// writerFunc is an io.Writer of one function.
type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// Output a writer is given is not held, and so the bound on what a run holds is not
// one on what it may write: a film's packets listed are more than 8 MiB.
func TestOutputGivenToAWriterIsNotBoundedOrKept(t *testing.T) {
	const written = 20 << 20
	testenv.Shims(t, map[string]string{"ffprobe": `head -c 20971520 /dev/zero`})
	var got atomic.Int64
	result, err := mediatool.Run(context.Background(), "ffprobe", nil, mediatool.Options{
		Stdout: writerFunc(func(p []byte) (int, error) { got.Add(int64(len(p))); return len(p), nil }),
	})
	if err != nil {
		t.Fatalf("a run whose output is given to a writer failed: %v", err)
	}
	if got.Load() != written || len(result.Stdout) != 0 {
		t.Errorf("the writer was given %d bytes and the result keeps %d; want all %d given and none kept", got.Load(), len(result.Stdout), written)
	}
}

// A writer that fails ends the tool, which would otherwise write for ever, and the
// run returns the writer's error: the tool died of it, which is no fault in the file.
func TestAWriterThatFailsEndsTheTool(t *testing.T) {
	testenv.Shims(t, map[string]string{"ffprobe": `while :; do head -c 262144 /dev/zero; done`})
	errFull := errors.New("the writer is full")
	var got int
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // Only ends a run that nothing else does.
	defer cancel()
	_, err := mediatool.Run(ctx, "ffprobe", nil, mediatool.Options{
		Stdout: writerFunc(func(p []byte) (int, error) {
			if got += len(p); got > 1<<20 {
				return 0, errFull
			}
			return len(p), nil
		}),
	})
	if ctx.Err() != nil || !errors.Is(err, errFull) || mediatool.FileFailure(err) {
		t.Errorf("the run ended with %v (our bound on the test: %v); want the writer's error, which is not the file's", err, ctx.Err())
	}
}

// A run that takes hours is not one a transcode's speed is judged beside, but the
// short ones that are not marked are, as they were.
func TestAnUncountedRunIsNotAnExtraction(t *testing.T) {
	for _, tc := range []struct {
		name      string
		uncounted bool
		counted   bool
	}{{"a run of the worker's own", false, true}, {"a run marked uncounted", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.Shims(t, map[string]string{"ffprobe": `echo started; exec sleep 600`})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			var once atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				mediatool.Run(ctx, "ffprobe", nil, mediatool.Options{ //nolint:errcheck // Ended by the test.
					Uncounted: tc.uncounted,
					Stdout: writerFunc(func(p []byte) (int, error) {
						if once.CompareAndSwap(false, true) {
							close(started)
						}
						return len(p), nil
					}),
				})
			}()
			<-started // The run was counted, if it is, before the tool started.
			if got := mediatool.Extracting(0); got != tc.counted {
				t.Errorf("while it runs: counted %v, want %v", got, tc.counted)
			}
			cancel()
			<-done
			if mediatool.Extracting(0) {
				t.Error("the count of runs is above zero after Run returned")
			}
		})
	}
}
