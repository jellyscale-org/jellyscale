//go:build integration

package transcode

import (
	"context"
	"math"
	"os"
	"testing"

	"jellyscale/internal/testenv"
)

// The start-up probe runs the pinned ffmpeg and counts the CPU it took from the kernel. What it reads depends on the
// machine, so only that it reads something a speed can be made of is asserted; the speed's arithmetic is the unit tier's.
func TestTheProbeRunsFFmpegAndCountsItsCPU(t *testing.T) {
	testenv.FFmpeg(t)
	perFilmSecond, how, err := (&osKernel{}).Probe(context.Background())
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if perFilmSecond <= 0 || math.IsInf(perFilmSecond, 0) || math.IsNaN(perFilmSecond) {
		t.Fatalf("probe read %v CPU-seconds per film-second, want a positive figure", perFilmSecond)
	}
	if how != probePinnedPair && how != probePinnedOne {
		t.Errorf("ran %q, want it pinned on a host that allows it", how)
	}
	if speed := speedOf(perFilmSecond); speed <= 0 || speed > 1 {
		t.Errorf("speed %v from %v, want in (0, 1]", speed, perFilmSecond)
	}
}

// The rehearsal's tone map is one the pinned ffmpeg runs, and it times it. How fast depends on the machine.
func TestTheRehearsalRunsFFmpegAndTimesIt(t *testing.T) {
	testenv.FFmpeg(t)
	speed, err := (&osKernel{}).Rehearse(context.Background())
	if err != nil {
		t.Fatalf("rehearse: %v", err)
	}
	if speed <= 0 || math.IsInf(speed, 0) || math.IsNaN(speed) {
		t.Fatalf("the rehearsal read %v times real time, want a positive figure", speed)
	}
}

func TestTheProbeFailsWithoutFFmpeg(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, _, err := (&osKernel{}).Probe(context.Background()); err == nil {
		t.Fatal("a probe with no ffmpeg on PATH succeeded")
	}
}

func TestTheKernelReadsAProcesssCPU(t *testing.T) {
	// Spend some CPU, so the count is above zero at the kernel's tick.
	for sum, i := 0, 0; i < 200_000_000; i++ {
		sum += i
		_ = sum
	}
	if seconds, ok := (&osKernel{}).CPU(os.Getpid()); !ok || seconds <= 0 {
		t.Fatalf("CPU of this process: %v, %v; want a positive figure", seconds, ok)
	}
	if _, ok := (&osKernel{}).CPU(math.MaxInt32); ok {
		t.Error("CPU of no process was read")
	}
}
