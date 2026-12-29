//go:build integration

package transcode

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/subtitles"
)

func TestOpenWebVTTPendingActiveJobAndTerminalErrors(t *testing.T) {
	r := newRig(t, nil)
	source, assets := r.track(t)
	j := r.jobs(t)
	j.Segments, j.SegmentsURI = assets, r.sources.Made
	passKey := subtitles.PassKey(source)

	// Register a live worker row so workerAliveSQL is true while we drive exact
	// subtitle_jobs states deterministically.
	registerLiveWorker := func(t *testing.T, name string) {
		t.Helper()
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO transcode_nodes (id, roles, seen_at, draining, slots)
			VALUES ($1, 'worker', now(), false, 1)
			ON CONFLICT (id) DO UPDATE SET roles = 'worker', seen_at = now(), draining = false`, name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = r.pool.Exec(context.Background(), `DELETE FROM transcode_nodes WHERE id = $1`, name)
		})
	}
	clearJobs := func(t *testing.T) {
		t.Helper()
		_ = assets.Delete(context.Background(), subtitles.WebVTTKey(source, 2))
		_ = assets.Delete(context.Background(), subtitles.Key(source, 2))
		if _, err := r.pool.Exec(context.Background(), `DELETE FROM subtitle_jobs WHERE key IN ($1, 'other-viewer-pass')`, passKey); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("active running job returns ErrNotYetRead until done then serves WebVTT", func(t *testing.T) {
		clearJobs(t)
		registerLiveWorker(t, "subtitle-worker-active")
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
			VALUES ($1, 'track', $2, $3, 2, 'running', 'subtitle-worker-active', now() + interval '1 minute')`,
			passKey, r.spec.Item, source.ID); err != nil {
			t.Fatal(err)
		}

		// Two consecutive short holds simulating a slow progressing extraction both
		// return ErrNotYetRead instead of context.DeadlineExceeded.
		for attempt := range 2 {
			waiting, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			_, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
			cancel()
			if !errors.Is(err, ErrNotYetRead) {
				t.Fatalf("attempt %d: err = %v, want ErrNotYetRead", attempt+1, err)
			}
		}

		const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n"
		if err := assets.Put(context.Background(), subtitles.WebVTTKey(source, 2), strings.NewReader(vtt)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(context.Background(), `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, passKey); err != nil {
			t.Fatal(err)
		}
		Notify(context.Background(), r.pool, subtitleHint)

		waiting, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		body, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
		if err != nil {
			t.Fatalf("after done: err = %v, want nil", err)
		}
		defer body.Close()
		got, err := io.ReadAll(body)
		if err != nil || string(got) != vtt {
			t.Fatalf("got %q (%v), want %q", got, err, vtt)
		}
	})

	t.Run("queued behind another active viewer extraction returns ErrNotYetRead", func(t *testing.T) {
		clearJobs(t)
		registerLiveWorker(t, "subtitle-worker-busy")
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
			VALUES ('other-viewer-pass', 'track', $1, $2, 2, 'running', 'subtitle-worker-busy', now() + interval '1 minute')`,
			r.spec.Item, source.ID); err != nil {
			t.Fatal(err)
		}

		waiting, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
		cancel()
		if !errors.Is(err, ErrNotYetRead) {
			t.Fatalf("queued behind active viewer job: err = %v, want ErrNotYetRead", err)
		}
	})

	t.Run("expired lease does not report ErrNotYetRead", func(t *testing.T) {
		clearJobs(t)
		registerLiveWorker(t, "subtitle-worker-stale")
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
			VALUES ($1, 'track', $2, $3, 2, 'running', 'subtitle-worker-stale', now() - interval '10 seconds')`,
			passKey, r.spec.Item, source.ID); err != nil {
			t.Fatal(err)
		}

		waiting, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
		cancel()
		if errors.Is(err, ErrNotYetRead) {
			t.Fatalf("expired lease returned ErrNotYetRead, want deadline or no-worker error")
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrNoSubtitleWorker) {
			t.Fatalf("expired lease err = %v, want DeadlineExceeded or ErrNoSubtitleWorker", err)
		}
	})

	t.Run("no live worker does not report ErrNotYetRead", func(t *testing.T) {
		clearJobs(t)
		if _, err := r.pool.Exec(context.Background(), `DELETE FROM transcode_nodes`); err != nil {
			t.Fatal(err)
		}

		waiting, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
		cancel()
		if errors.Is(err, ErrNotYetRead) {
			t.Fatalf("missing live worker returned ErrNotYetRead, want DeadlineExceeded or ErrNoSubtitleWorker")
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrNoSubtitleWorker) {
			t.Fatalf("missing live worker err = %v, want DeadlineExceeded or ErrNoSubtitleWorker", err)
		}
	})

	t.Run("failed jobs return ErrJobFailed or ErrUnreadable truthfully", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			permanent bool
			want      error
		}{
			{"transient failure", false, ErrJobFailed},
			{"permanent failure", true, ErrUnreadable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearJobs(t)
				if _, err := r.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, permanent, error, ended_at)
					VALUES ($1, 'track', $2, $3, 2, 'failed', $4, 'boom', now())`,
					passKey, r.spec.Item, source.ID, tc.permanent); err != nil {
					t.Fatal(err)
				}
				waiting, cancel := context.WithTimeout(context.Background(), time.Second)
				_, err := j.OpenWebVTT(waiting, context.Background(), r.spec.Item, source.ID, source.ETag, 2)
				cancel()
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
			})
		}
	})

	t.Run("client cancellation returns context.Canceled promptly", func(t *testing.T) {
		clearJobs(t)
		registerLiveWorker(t, "subtitle-worker-cancel")
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
			VALUES ($1, 'track', $2, $3, 2, 'running', 'subtitle-worker-cancel', now() + interval '1 minute')`,
			passKey, r.spec.Item, source.ID); err != nil {
			t.Fatal(err)
		}

		wake, unsubscribe := j.Hub.Subscribe(subtitleHint)
		defer unsubscribe()
		parent, cancelParent := context.WithCancel(context.Background())
		waiting, cancelWait := context.WithTimeout(parent, 5*time.Second)
		defer cancelWait()
		errCh := make(chan error, 1)
		go func() {
			_, err := j.OpenWebVTT(waiting, parent, r.spec.Item, source.ID, source.ETag, 2)
			errCh <- err
		}()
		select {
		case <-wake:
		case <-time.After(2 * time.Second):
			t.Fatal("OpenWebVTT did not enter wait")
		}
		cancelParent()
		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("client cancel err = %v, want context.Canceled", err)
		}
	})
}
