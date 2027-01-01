package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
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

// A timer wakes late, and what was read takes time to pass on. Lost each time,
// that would hold a reader well under its rate.
func TestPaceMakesUpALateReader(t *testing.T) {
	files, pace, _ := pacedFolder(t, 1000)
	now, late := time.Unix(0, 0), 50*time.Millisecond
	pace.now = func() time.Time { return now }
	pace.pause = func(_ context.Context, wait time.Duration) { now = now.Add(wait + late) }
	readFilm(t, files)
	if took := now.Sub(time.Unix(0, 0)); took != time.Second+late {
		t.Fatalf("1000 bytes at 1000 a second took %s, want the second and one late wake-up", took)
	}
}

func TestPaceSavesUpNoTimeNothingWasRead(t *testing.T) {
	files, pace, waited := pacedFolder(t, 100)
	now := time.Unix(0, 0)
	pace.now = func() time.Time { return now }
	pace.pause = func(_ context.Context, wait time.Duration) { now = now.Add(wait); *waited += wait }
	readFilm(t, files)
	now = now.Add(time.Hour)
	readFilm(t, files)
	if *waited != 20*time.Second {
		t.Fatalf("2000 bytes an hour apart at 100 a second waited %s, want 20s", *waited)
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

func TestAHeldPaceStopsItsReadersWhereTheyAre(t *testing.T) {
	for name, release := range map[string]func(*Pace, context.CancelFunc){
		"released":              func(pace *Pace, _ context.CancelFunc) { pace.Hold(false) },
		"lifted for a viewer":   func(pace *Pace, _ context.CancelFunc) { pace.Lift() },
		"the reader is stopped": func(_ *Pace, stop context.CancelFunc) { stop() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				pace := NewPace(0) // A hold needs no limit.
				pace.Hold(true)
				went := make(chan error, 1)
				go func() { went <- pace.wait(ctx, 1) }()
				synctest.Wait()
				select {
				case err := <-went:
					t.Fatalf("a held reader went on: %v", err)
				default:
				}
				release(pace, stop)
				<-went
			})
		})
	}
}

// Once someone waits for the read, nothing holds it again.
func TestALiftedPaceCannotBeHeld(t *testing.T) {
	pace := NewPace(100)
	pace.Lift()
	pace.Hold(true)
	if pace.Held() {
		t.Fatal("a lifted pace was held")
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

// A disk that takes over 10 seconds for one call counts as not answering, so a
// wait for the limit must not be part of a call, however long it is. This one is
// 11 seconds of real time, against the disk store's own bound.
func TestAWaitForTheLimitDoesNotCountAsTheDiskNotAnswering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "film"), make([]byte, 1100), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := Paced(NewPosix(dir), NewPace(100)).ReadRange(t.Context(), "film", 0, 1100, "")
	if err != nil || len(read) != 1100 {
		t.Fatalf("read %d bytes, %v", len(read), err)
	}
}
