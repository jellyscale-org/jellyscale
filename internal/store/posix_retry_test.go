package store

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type warnRecorder struct {
	mu       sync.Mutex
	messages []string
}

func (w *warnRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnRecorder) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		w.mu.Lock()
		w.messages = append(w.messages, r.Message)
		w.mu.Unlock()
	}
	return nil
}
func (w *warnRecorder) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnRecorder) WithGroup(string) slog.Handler      { return w }

func (w *warnRecorder) warnings() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, len(w.messages))
	copy(out, w.messages)
	return out
}

func captureWarnings(t *testing.T) *warnRecorder {
	t.Helper()
	rec := &warnRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return rec
}

// blinking is a location whose folder is not there for the first attempt of a
// read, and is, with a film in it, once the pause before the second has been
// taken: a mount that was gone for a moment. waits are the pauses taken.
func blinking(t *testing.T) (location *Posix, waits *[]time.Duration) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "films")
	location = NewPosix(root)
	location.Name = t.Name()
	waits = new([]time.Duration)
	location.pause = func(_ context.Context, wait time.Duration) {
		*waits = append(*waits, wait)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(root, "film.mkv"), []byte("a film"), 0o644); err != nil {
			t.Error(err)
		}
	}
	return location, waits
}

// A disk that blinks answers the second time: a read it fails once is made
// again, counted as one request and as one retry.
func TestAPosixReadIsMadeAgainWhenTheFolderBlinks(t *testing.T) {
	ctx := context.Background()
	for _, read := range []struct {
		name, operation string
		do              func(*Posix) error
	}{
		{"Stat", "stat", func(location *Posix) error {
			_, err := location.Stat(ctx, "film.mkv")
			return err
		}},
		{"Open", "get", func(location *Posix) error {
			body, _, err := location.Open(ctx, "film.mkv", 0, "")
			if err == nil {
				err = body.Close()
			}
			return err
		}},
		{"ReadRange", "get", func(location *Posix) error {
			_, err := location.ReadRange(ctx, "film.mkv", 0, 6, "")
			return err
		}},
	} {
		t.Run(read.name, func(t *testing.T) {
			location, waits := blinking(t)
			retries := counterValue(t, storeRetries.WithLabelValues(location.Name))
			requests := counterValue(t, storeRequests.WithLabelValues(location.Name, read.operation, "ok"))
			if err := read.do(location); err != nil {
				t.Fatalf("%s of a folder that was away for one attempt: %v", read.name, err)
			}
			if len(*waits) != 1 {
				t.Errorf("%s paused %d times, want once", read.name, len(*waits))
			}
			if got := counterValue(t, storeRetries.WithLabelValues(location.Name)) - retries; got != 1 {
				t.Errorf("retries counted = %v, want 1", got)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(location.Name, read.operation, "ok")) - requests; got != 1 {
				t.Errorf("%s counted as %v requests, want 1", read.name, got)
			}
		})
	}
}

// A folder that stays away fails as it did, unreachable, after the attempts
// the pauses allow and no more.
func TestAPosixReadFailsAsBeforeWhenTheFolderStaysAway(t *testing.T) {
	location := NewPosix(filepath.Join(t.TempDir(), "unmounted"))
	location.Name = t.Name()
	retries := counterValue(t, storeRetries.WithLabelValues(location.Name))
	requests := counterValue(t, storeRequests.WithLabelValues(location.Name, "stat", "failed"))
	var waits int
	location.pause = func(context.Context, time.Duration) { waits++ }
	if _, err := location.Stat(context.Background(), "film.mkv"); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("Stat of a folder that stays away: %v, want ErrUnreachable", err)
	}
	if waits != len(pauses) {
		t.Errorf("paused %d times, want %d", waits, len(pauses))
	}
	if got := counterValue(t, storeRetries.WithLabelValues(location.Name)) - retries; got != float64(len(pauses)) {
		t.Errorf("retries counted = %v, want %d", got, len(pauses))
	}
	if got := counterValue(t, storeRequests.WithLabelValues(location.Name, "stat", "failed")) - requests; got != 1 {
		t.Errorf("the failed Stat counted as %v requests, want 1", got)
	}
}

// Only a fault that may pass is made again: not a film that is not there, a
// refusal, a bad key or a timeout (the call that timed out may still hold its
// slot and its thread), and not for a caller that has given up.
func TestAPosixReadIsMadeAgainOnlyWhenItsFaultMayPass(t *testing.T) {
	for _, test := range []struct {
		name  string
		fails error
		again bool
	}{
		{"an error of the disk", syscall.EIO, true},
		{"a film that is not there", &fault{kind: ErrNotFound}, false},
		{"a refusal", syscall.EACCES, false},
		{"a folder where a film was written", syscall.EISDIR, false},
		{"no answer in time", &fault{kind: ErrTimeout, cause: "no answer in time"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			location := NewPosix(t.TempDir())
			location.Name = t.Name()
			location.pause = func(context.Context, time.Duration) {}
			attempts := 0
			_, err := readRoot(context.Background(), location, func(*os.Root) (int, error) {
				attempts++
				if attempts == 1 {
					return 0, test.fails
				}
				return attempts, nil
			}, nil)
			if test.again && (err != nil || attempts != 2) {
				t.Errorf("after %s: %d attempts, %v; want a second attempt that answers", test.name, attempts, err)
			}
			if !test.again && (err == nil || attempts != 1) {
				t.Errorf("after %s: %d attempts, %v; want one attempt that fails", test.name, attempts, err)
			}
		})
	}
}

// A caller that gives up, before the read or in the pause between two
// attempts, gets its own error, and no further attempt reaches the disk or is
// counted as a retry.
func TestAPosixReadIsNotMadeAgainForACallerThatGaveUp(t *testing.T) {
	t.Run("before the read", func(t *testing.T) {
		location, waits := blinking(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := location.Stat(ctx, "film.mkv"); !errors.Is(err, context.Canceled) {
			t.Errorf("Stat for a caller that had given up: %v, want context.Canceled", err)
		}
		if len(*waits) != 0 {
			t.Errorf("paused %d times for a caller that had given up", len(*waits))
		}
	})
	t.Run("in the pause", func(t *testing.T) {
		location := NewPosix(filepath.Join(t.TempDir(), "unmounted"))
		location.Name = t.Name()
		retries := counterValue(t, storeRetries.WithLabelValues(location.Name))
		ctx, cancel := context.WithCancel(context.Background())
		var waits int
		location.pause = func(context.Context, time.Duration) { waits++; cancel() }
		if _, err := location.Stat(ctx, "film.mkv"); !errors.Is(err, context.Canceled) {
			t.Errorf("Stat for a caller that gave up in the pause: %v, want context.Canceled", err)
		}
		if waits != 1 {
			t.Errorf("paused %d times, want once", waits)
		}
		if got := counterValue(t, storeRetries.WithLabelValues(location.Name)) - retries; got != 0 {
			t.Errorf("retries counted = %v, want none: the read was never made again", got)
		}
	})
}

// A disk read that succeeds after a transient failure logs no warning; one
// that exhausts all retries logs a single warning clearly.
func TestAPosixReadWarnsOnlyWhenRetriesAreExhausted(t *testing.T) {
	t.Run("transient unreachable succeeds without warning", func(t *testing.T) {
		warns := captureWarnings(t)
		location, _ := blinking(t)
		if _, err := location.Stat(context.Background(), "film.mkv"); err != nil {
			t.Fatalf("Stat after blink: %v", err)
		}
		if got := warns.warnings(); len(got) != 0 {
			t.Errorf("got %d warnings on transient failure that succeeded: %v", len(got), got)
		}
	})
	t.Run("transient disk error succeeds without warning", func(t *testing.T) {
		warns := captureWarnings(t)
		location := NewPosix(t.TempDir())
		location.Name = t.Name()
		location.pause = func(context.Context, time.Duration) {}
		attempts := 0
		if _, err := readRoot(context.Background(), location, func(*os.Root) (int, error) {
			attempts++
			if attempts == 1 {
				return 0, syscall.EIO
			}
			return 1, nil
		}, nil); err != nil {
			t.Fatalf("readRoot after transient EIO: %v", err)
		}
		if got := warns.warnings(); len(got) != 0 {
			t.Errorf("got %d warnings on transient EIO that succeeded: %v", len(got), got)
		}
	})
	t.Run("exhausted unreachable logs one warning", func(t *testing.T) {
		warns := captureWarnings(t)
		location := NewPosix(filepath.Join(t.TempDir(), "unmounted"))
		location.Name = t.Name()
		location.pause = func(context.Context, time.Duration) {}
		if _, err := location.Stat(context.Background(), "film.mkv"); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("Stat of permanently absent folder: %v, want ErrUnreachable", err)
		}
		got := warns.warnings()
		if len(got) != 1 || !strings.Contains(got[0], "1 in the last minute") {
			t.Errorf("warnings on exhausted retries = %v, want 1 warning reporting 1 event", got)
		}
	})
	t.Run("exhausted disk error logs one warning", func(t *testing.T) {
		warns := captureWarnings(t)
		location := NewPosix(t.TempDir())
		location.Name = t.Name()
		location.pause = func(context.Context, time.Duration) {}
		if _, err := readRoot(context.Background(), location, func(*os.Root) (int, error) {
			return 0, syscall.EIO
		}, nil); !errors.Is(err, ErrFailed) {
			t.Fatalf("readRoot of persistent EIO: %v, want ErrFailed", err)
		}
		got := warns.warnings()
		if len(got) != 1 || !strings.Contains(got[0], "1 in the last minute") {
			t.Errorf("warnings on exhausted EIO retries = %v, want 1 warning reporting 1 event", got)
		}
	})
}

// A read that the location's own bound ended while its caller still waited is
// a timeout of the location, not the caller's deadline, and is not made again.
func TestAPosixReadThatPassedItsBoundIsATimeout(t *testing.T) {
	location := NewPosix(t.TempDir())
	location.Name = t.Name()
	location.pause = func(context.Context, time.Duration) { t.Error("a read that timed out was made again") }
	_, err := readRoot(context.Background(), location, func(*os.Root) (int, error) {
		return 0, context.DeadlineExceeded
	}, nil)
	if !errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a read that passed its bound: %v, want ErrTimeout and not the caller's deadline", err)
	}
}
