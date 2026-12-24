package transcode

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The probe's and the rehearsal's readings, with a stub on PATH in place of ffmpeg: a pin the system refuses, a run that
// stalls and one that fails. Their reading of a real ffmpeg is the integration tier's (probe_integration_test.go).

// stubFFmpeg puts an ffmpeg on PATH that runs script.
func stubFFmpeg(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// busy spends some CPU, so the kernel counts it at its tick, and exits 0.
const busy = "i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done"

func TestARefusedPinFallsBackToOneUnpinnedProcessAndSaysSo(t *testing.T) {
	stubFFmpeg(t, busy)
	var pinned atomic.Int32
	score, how, err := probeCPU(context.Background(), []int{0, 1}, func(int, int) error {
		pinned.Add(1)
		return errors.New("operation not permitted")
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if score <= 0 {
		t.Errorf("score %v, want the unpinned run's", score)
	}
	if !strings.HasPrefix(how, probeUnpinned) || !strings.Contains(how, "operation not permitted") {
		t.Errorf("how %q, want the unpinned path and the refusal", how)
	}
	if pinned.Load() == 0 {
		t.Error("the probe never tried to pin")
	}
}

func TestAPinnedPairSaysSo(t *testing.T) {
	stubFFmpeg(t, busy)
	_, how, err := probeCPU(context.Background(), []int{0, 1}, func(int, int) error { return nil })
	if err != nil || how != probePinnedPair {
		t.Errorf("how %q, err %v; want %q", how, err, probePinnedPair)
	}
}

func TestAStalledProbeEndsAtItsDeadline(t *testing.T) {
	stubFFmpeg(t, "exec sleep 600")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := probeCPU(ctx, []int{0}, nil); err == nil {
		t.Fatal("a stalled probe returned no error")
	}
}

func TestAWorkerWhoseFFmpegFailsStartsAtTodaysStartAndSaysWhy(t *testing.T) {
	stubFFmpeg(t, "echo broken >&2; exit 1")
	var log bytes.Buffer
	w := probedWorker(nil, &log)
	w.Kernel = nil // The machine's own kernel, which runs the stub.
	cores, _ := w.heldCapacity()
	want, _ := startFigure(w.kernel().Allotment(), 0, w.kernel().Bound() != boundNone)
	if cores != want {
		t.Errorf("start %v, want today's %v", cores, want)
	}
	w.SayCapacity()
	if !strings.Contains(log.String(), "transcode capacity probe failed") {
		t.Errorf("the failed probe is not in the log: %s", log.String())
	}
}

func TestARehearsalReadsFFmpegsOwnClock(t *testing.T) {
	stubFFmpeg(t, "echo 'bench: utime=1.200s stime=0.100s rtime=0.500s' >&2")
	if speed, err := rehearse(context.Background(), 4, time.Minute); err != nil || speed != 4 {
		t.Errorf("speed %v, err %v; want 2 s of film in 0.5 s, 4 times real time", speed, err)
	}
}

func TestARehearsalCutAtItsBoundMadeItsFilmNoFasterThanThat(t *testing.T) {
	stubFFmpeg(t, "exec sleep 600")
	if speed, err := rehearse(context.Background(), 4, 200*time.Millisecond); err != nil || math.Abs(speed-10) > 1e-9 {
		t.Errorf("speed %v, err %v; want 2 s of film in the 200 ms bound, 10", speed, err)
	}
}

func TestARehearsalThatFailsOrTimesNothingReadsNothing(t *testing.T) {
	for _, script := range []string{"echo broken >&2; exit 1", "exit 0"} {
		stubFFmpeg(t, script)
		if speed, err := rehearse(context.Background(), 4, time.Minute); err == nil {
			t.Errorf("%q: speed %v and no error", script, speed)
		}
	}
}
