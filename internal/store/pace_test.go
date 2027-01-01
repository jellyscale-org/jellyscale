package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// pacedFolder is a pace of rate bytes a second on a clock only its pauses move,
// over a folder holding one film of 1000 bytes.
func pacedFolder(t *testing.T, rate int64) (Store, *Pace, *time.Duration) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "film"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	pace, now, waited := NewPace(rate), time.Unix(0, 0), new(time.Duration)
	pace.now = func() time.Time { return now }
	pace.pause = func(_ context.Context, wait time.Duration) { now = now.Add(wait); *waited += wait }
	return Paced(NewPosix(dir), pace), pace, waited
}

func readFilm(t *testing.T, files Store) {
	t.Helper()
	body, _, err := files.Open(t.Context(), "film", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if read, err := io.ReadAll(body); err != nil || !bytes.Equal(read, make([]byte, 1000)) {
		t.Fatalf("read %d bytes, %v", len(read), err)
	}
}

func TestPaceHoldsEveryReadThatSharesItToOneRate(t *testing.T) {
	files, _, waited := pacedFolder(t, 100)
	readFilm(t, files)
	if _, err := files.ReadRange(t.Context(), "film", 0, 1000, ""); err != nil {
		t.Fatal(err)
	}
	if *waited != 20*time.Second {
		t.Fatalf("2000 bytes at 100 a second waited %s, want 20s", *waited)
	}
}

func TestLiftedPaceLimitsNothing(t *testing.T) {
	files, pace, waited := pacedFolder(t, 100)
	pace.Lift()
	readFilm(t, files)
	if *waited != 0 {
		t.Fatalf("a lifted pace waited %s", *waited)
	}
}

func TestPacedReadStopsWhenItsContextEnds(t *testing.T) {
	files, pace, _ := pacedFolder(t, 100)
	ctx, cancel := context.WithCancel(t.Context())
	pace.pause = func(context.Context, time.Duration) { cancel() }
	body, _, err := files.Open(ctx, "film", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if _, err := io.ReadAll(body); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after the context ended = %v, want context.Canceled", err)
	}
}

func TestSlowReadAllowanceCoversAnEightyGigabyteFilm(t *testing.T) {
	// The read alone takes 67 minutes, longer than a subtitle job's own limit.
	if got := SlowReadAllowance(80_000_000_000, 20_000_000); got != 8000*time.Second {
		t.Fatalf("allowance = %s, want twice the 4000s the read takes", got)
	}
	if got := SlowReadAllowance(80_000_000_000, 0); got != 0 {
		t.Fatalf("allowance with no limit = %s, want none", got)
	}
}
