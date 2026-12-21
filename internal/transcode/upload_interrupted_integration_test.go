//go:build integration

package transcode

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// heldPut is a segment store whose Put says it has begun and then waits for its caller to give up, as
// a store that is slow to take a segment does.
type heldPut struct {
	store.Store
	begun chan struct{} // Closed when the first Put has begun.
	once  sync.Once
}

func (h *heldPut) Put(ctx context.Context, key string, body io.Reader) error {
	h.once.Do(func() { close(h.begun) })
	<-ctx.Done()
	return ctx.Err()
}

// A viewer's seek replaces its job, and the job's worker is storing a segment when it learns of it. The
// worker gave the job up and nothing failed, so it says that, and not that the upload failed.
func TestAJobGivenUpWhileItStoresASegmentIsStoppedAsInterrupted(t *testing.T) {
	slow(t) // The job is still running when the viewer seeks.
	r := newRig(t, nil)
	held := &heldPut{Store: r.segments, begun: make(chan struct{})}
	var logs logBuffer
	r.worker(t, func(w *Worker) { w.Segments, w.Log, w.NoHelpers = held, logs.logger(), true })
	j := r.jobs(t)
	ctx := context.Background()
	// A job whose viewer is not watching is no one's, and ends at once.
	startAt := func(n int) {
		t.Helper()
		if err := j.Watch(ctx, r.viewer(psid(0)), r.hash, n); err != nil {
			t.Fatal(err)
		}
		if _, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), n, n); err != nil {
			t.Fatal(err)
		}
	}
	startAt(0)
	select {
	case <-held.begun:
	case <-time.After(time.Minute):
		t.Fatalf("the worker never began to store a segment:\n%s", logs.String())
	}
	startAt(15) // The seek.
	if reason := firstStopReason(t, &logs); !strings.Contains(reason, "upload interrupted") {
		t.Errorf("a worker whose job was replaced while it stored a segment stopped ffmpeg for %s, want an interrupted upload", reason)
	}
	if strings.Contains(logs.String(), "upload failed") {
		t.Errorf("the worker logged a failed upload for a job that was given up:\n%s", logs.String())
	}
}
