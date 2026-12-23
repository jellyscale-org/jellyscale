//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// onStopHandler runs onStop once, synchronously, right after the "stopping ffmpeg"
// line with reason "upload failed" is recorded.
type onStopHandler struct {
	inner  slog.Handler
	attrs  []slog.Attr
	once   *sync.Once
	onStop func(jobID int64)
}

func (h *onStopHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *onStopHandler) Handle(ctx context.Context, record slog.Record) error {
	if err := h.inner.Handle(ctx, record); err != nil {
		return err
	}
	if record.Message != "stopping ffmpeg" {
		return nil
	}
	var reason string
	var jobID int64
	for _, a := range h.attrs {
		if a.Key == "job" {
			jobID = a.Value.Int64()
		}
	}
	record.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "reason":
			reason = a.Value.String()
		case "job":
			jobID = a.Value.Int64()
		}
		return true
	})
	if reason == "upload failed" {
		h.once.Do(func() { h.onStop(jobID) })
	}
	return nil
}

func (h *onStopHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &onStopHandler{
		inner:  h.inner.WithAttrs(attrs),
		attrs:  slices.Concat(h.attrs, attrs),
		once:   h.once,
		onStop: h.onStop,
	}
}

func (h *onStopHandler) WithGroup(name string) slog.Handler {
	return &onStopHandler{
		inner:  h.inner.WithGroup(name),
		attrs:  h.attrs,
		once:   h.once,
		onStop: h.onStop,
	}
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
	if strings.Contains(stopLine, "upload failed: upload failed") {
		t.Errorf("stop line double-prefixed upload failed: %q", stopLine)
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

// ctxPut is a segment store whose Put captures the job context on its first
// call and fails with a fixed storage error.
type ctxPut struct {
	store.Store
	err  error
	ctxs chan context.Context
	once sync.Once
}

func (f *ctxPut) Put(ctx context.Context, key string, body io.Reader) error {
	f.once.Do(func() { f.ctxs <- ctx })
	return f.err
}

// When a job is cancelled after its segment upload already failed and logged the
// stop line, the final log line still reports the upload failure and storage error
// rather than blaming a replacement or cancel, while the cancelled DB row is left intact.
func TestAFailedUploadCancelledAfterStopLineKeepsUploadFailed(t *testing.T) {
	const storageErr = "503 Service Unavailable"
	slow(t)
	r := newRig(t, nil)
	failing := &ctxPut{Store: r.segments, err: errors.New(storageErr), ctxs: make(chan context.Context, 1)}
	var logs logBuffer
	var once sync.Once
	cancelled := make(chan error, 1)
	handler := &onStopHandler{
		inner: logs.logger().Handler(),
		once:  &once,
		onStop: func(jobID int64) {
			// Cancel the job row and wait for the keeper to cancel the job's own
			// context before stop() finishes and w.run calls cause().
			if _, err := r.pool.Exec(context.Background(), "UPDATE transcode_jobs SET state = 'cancelled', ended_at = now() WHERE id = $1", jobID); err != nil {
				cancelled <- err
				return
			}
			jobCtx := <-failing.ctxs
			select {
			case <-jobCtx.Done():
				cancelled <- context.Cause(jobCtx)
			case <-time.After(15 * time.Second):
				cancelled <- errors.New("timed out waiting for keeper to cancel job context")
			}
		},
	}
	r.worker(t, func(w *Worker) {
		w.Segments, w.Log, w.NoHelpers = failing, slog.New(handler), true
	})
	j := r.jobs(t)
	ctx := context.Background()
	if err := j.Watch(ctx, r.viewer(psid(0)), r.hash, 0); err != nil {
		t.Fatal(err)
	}
	jobID, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case causeErr := <-cancelled:
		if causeErr == nil || !strings.Contains(causeErr.Error(), "a newer job replaced this one") {
			t.Fatalf("harness error: job context cause = %v, want replaced/cancelled error", causeErr)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("the worker never logged upload failed stop line:\n%s", logs.String())
	}
	waitFor(t, "the worker to log transcode failed", 30*time.Second, func() bool {
		return strings.Contains(logs.String(), "transcode failed") || strings.Contains(logs.String(), "transcode interrupted")
	})
	stopLine := firstStopReason(t, &logs)
	if !strings.Contains(stopLine, "upload failed") || !strings.Contains(stopLine, storageErr) {
		t.Errorf("stop line = %q, want both %q and %q", stopLine, "upload failed", storageErr)
	}
	if strings.Contains(stopLine, "upload failed: upload failed") {
		t.Errorf("stop line double-prefixed upload failed: %q", stopLine)
	}
	allLogs := logs.String()
	if !strings.Contains(allLogs, "transcode failed") || !strings.Contains(allLogs, storageErr) {
		t.Errorf("logs missing transcode failed with storage error:\n%s", allLogs)
	}
	for _, misleading := range []string{"a newer job replaced this one", "transcode interrupted", "upload interrupted"} {
		if strings.Contains(allLogs, misleading) {
			t.Errorf("logs unexpectedly contain %q:\n%s", misleading, allLogs)
		}
	}
	if got := r.jobState(t, jobID); got != "cancelled" {
		t.Errorf("cancelled job row was overwritten to %q, want cancelled", got)
	}
}

// A non-store error inside the upload step (such as a corrupt init segment in
// scratch) is not wrapped as uploadError and keeps its own worker fault
// classification without an "upload failed" prefix.
func TestANonStoreUploadStepErrorKeepsItsClassification(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	j := r.jobs(t)
	if err := j.Watch(ctx, r.viewer(psid(0)), r.hash, 0); err != nil {
		t.Fatal(err)
	}
	jobID, _, err := j.ensure(ctx, r.spec, r.hash, psid(0), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	worker := &Worker{
		ID:          "test-worker",
		Pool:        r.pool,
		Segments:    r.segments,
		SegmentsURI: r.storeURI,
		Scratch:     t.TempDir(),
		Lease:       3 * time.Second,
		Heartbeat:   200 * time.Millisecond,
	}
	r.exec(t, `INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, slots, locked) VALUES (1099511627776, 1099511627776, $1, 'worker', $2, 1, true)`, worker.ID, r.storeURI)
	r.exec(t, "UPDATE transcode_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '10 seconds' WHERE id = $1", jobID, worker.ID)
	job := claimed{ID: jobID, Hash: r.hash, Start: 0, uploads: newUploadWatch()}
	jobCtx, leased := worker.keepJobLease(ctx, job, nil)
	defer leased.stop()

	dir := t.TempDir()
	initPath := filepath.Join(dir, "init.mp4")
	segPath := filepath.Join(dir, "0.m4s")
	if err := os.WriteFile(initPath, []byte("not-a-box"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segPath, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	err = worker.upload(jobCtx, job, 0, segPath)
	if err == nil {
		t.Fatal("upload succeeded with corrupt init.mp4, want error")
	}
	var uploadErr *uploadError
	if errors.As(err, &uploadErr) {
		t.Fatalf("non-store upload step error was wrapped as uploadError: %v", err)
	}
	if fault, again := whose(err, worker.Scratch); fault != faultWorker || !again {
		t.Errorf("whose = (%q, %t), want (%q, true)", fault, again, faultWorker)
	}
	if state, reason := endState(context.Background(), err); state != "failed" || strings.Contains(reason, "upload failed") {
		t.Errorf("endState = (%q, %q), want failed without upload failed prefix", state, reason)
	}
}
