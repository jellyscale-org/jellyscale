package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"jellyscale/internal/transcode"
)

type trackingCloser struct {
	io.Reader
	closed bool
}

func (c *trackingCloser) Close() error {
	c.closed = true
	return nil
}

func TestSubtitleResult(t *testing.T) {
	t.Run("pending extraction returns SubtitlePending without warning", func(t *testing.T) {
		var buf bytes.Buffer
		service := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}

		body, err := service.subtitleResult(context.Background(), nil, transcode.ErrNotYetRead)
		if body != nil {
			t.Fatalf("body = %v, want nil", body)
		}
		if !errors.Is(err, SubtitlePending) || !errors.Is(err, WaitAgain) {
			t.Fatalf("err = %v, want SubtitlePending wrapping WaitAgain", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no warning log for pending subtitle, got %q", buf.String())
		}
	})

	t.Run("unreadable track returns TrackUnavailable without warning", func(t *testing.T) {
		var buf bytes.Buffer
		service := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}

		_, err := service.subtitleResult(context.Background(), nil, fmt.Errorf("%w: bad file", transcode.ErrUnreadable))
		if !errors.Is(err, TrackUnavailable) {
			t.Fatalf("err = %v, want TrackUnavailable", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no warning log for unreadable track, got %q", buf.String())
		}
	})

	t.Run("genuine failures and timeouts warn and return WaitAgain without SubtitlePending", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"job failed", fmt.Errorf("%w: store error", transcode.ErrJobFailed)},
			{"no worker", transcode.ErrNoSubtitleWorker},
			{"deadline exceeded", context.DeadlineExceeded},
			{"unexpected", errors.New("db unavailable")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				service := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}

				_, err := service.subtitleResult(context.Background(), nil, tc.err)
				if !errors.Is(err, WaitAgain) {
					t.Fatalf("err = %v, want WaitAgain", err)
				}
				if errors.Is(err, SubtitlePending) {
					t.Fatalf("err = %v must not be SubtitlePending", err)
				}
				if !strings.Contains(buf.String(), "a selected subtitle could not be read") {
					t.Fatalf("expected warning log, got %q", buf.String())
				}
			})
		}
	})

	t.Run("client cancellation wins without warning and closes body", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			body *trackingCloser
		}{
			{"canceled during pending", transcode.ErrNotYetRead, nil},
			{"canceled racing hold deadline", context.DeadlineExceeded, nil},
			{"canceled just as body opened", nil, &trackingCloser{Reader: strings.NewReader("WEBVTT\n")}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var buf bytes.Buffer
				service := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}
				ctx, cancel := context.WithCancel(context.Background())
				cancel()

				var in io.ReadCloser
				if tc.body != nil {
					in = tc.body
				}
				body, err := service.subtitleResult(ctx, in, tc.err)
				if body != nil {
					t.Fatalf("body = %v, want nil", body)
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
				if tc.body != nil && !tc.body.closed {
					t.Fatal("expected opened body to be closed on cancellation")
				}
				if buf.Len() != 0 {
					t.Fatalf("expected no warning log on client cancellation, got %q", buf.String())
				}
			})
		}
	})
}
