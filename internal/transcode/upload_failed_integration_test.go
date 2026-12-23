//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// failingPut is a segment store whose Put fails with a fixed storage error
// while the caller's context is still live.
type failingPut struct {
	store.Store
	err error
}

func (f *failingPut) Put(ctx context.Context, key string, body io.Reader) error {
	return f.err
}

// A segment upload that fails while the job is still ours logs the underlying
// storage error on both the stop line and the failure line, keeps "upload failed"
// as the final reason, and never blames a replacement or cancel.
func TestAFailedUploadLogsTheStorageErrorAndKeepsUploadFailed(t *testing.T) {
	const storageErr = "503 Service Unavailable"
	slow(t) // Keep ffmpeg running while the first segment upload fails.
	r := newRig(t, nil)
	failing := &failingPut{Store: r.segments, err: errors.New(storageErr)}
	var logs logBuffer
	r.worker(t, func(w *Worker) { w.Segments, w.Log, w.NoHelpers = failing, logs.logger(), true })
	j := r.jobs(t)
	ctx := context.Background()
	if err := j.Watch(ctx, r.viewer(psid(0)), r.hash, 0); err != nil {
		t.Fatal(err)
	}
	jobID, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to fail after upload error", 60*time.Second, func() bool {
		state := r.jobState(t, jobID)
		return state != "queued" && state != "running"
	})
	if got := r.jobState(t, jobID); got != "failed" {
		t.Fatalf("job state = %q, want failed\n%s", got, logs.String())
	}
	stopLine := firstStopReason(t, &logs)
	if !strings.Contains(stopLine, "upload failed") || !strings.Contains(stopLine, storageErr) {
		t.Errorf("stop line = %q, want both %q and %q", stopLine, "upload failed", storageErr)
	}
	allLogs := logs.String()
	if !strings.Contains(allLogs, "transcode failed") || !strings.Contains(allLogs, storageErr) {
		t.Errorf("logs missing transcode failed with storage error:\n%s", allLogs)
	}
	for _, misleading := range []string{"a newer job replaced this one", "upload interrupted"} {
		if strings.Contains(allLogs, misleading) {
			t.Errorf("logs unexpectedly contain %q:\n%s", misleading, allLogs)
		}
	}
	var dbErr string
	if err := r.pool.QueryRow(ctx, "SELECT COALESCE(error, '') FROM transcode_jobs WHERE id = $1", jobID).Scan(&dbErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dbErr, "upload failed") || !strings.Contains(dbErr, storageErr) {
		t.Errorf("transcode_jobs.error = %q, want both %q and %q", dbErr, "upload failed", storageErr)
	}
}
