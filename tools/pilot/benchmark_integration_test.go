//go:build integration

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEvaluateQualityWithRealFFmpeg(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg required on PATH: %v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "Vespera.mp4")
	cmd := exec.CommandContext(context.Background(), ff,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=10:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test clip: %v\n%s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	hasVMAF, _ := detectLibVMAF(context.Background())
	opt := benchmarkOptions{SourceDir: dir, QualitySeconds: 1}
	qm := evaluateQuality(context.Background(), opt, hasVMAF, "Vespera", "sdr", data, ".mp4", 0)
	if qm.Probe == nil || qm.Probe.Codec != "h264" || qm.Probe.Width != 160 || qm.Probe.Height != 90 {
		t.Fatalf("unexpected probe: %+v", qm.Probe)
	}
	if qm.HDRCheck == nil || !qm.HDRCheck.Passed {
		t.Fatalf("expected SDR check pass, got %+v", qm.HDRCheck)
	}
	if !qm.Measured || qm.FramesCompared < 8 || qm.SSIM < 0.99 || qm.PSNR < 40 {
		t.Fatalf("expected identical clip high SSIM/PSNR with >=8 frames, got %+v (note=%s)", qm, qm.Note)
	}
}

func TestEvaluateQualityClampsWindowToShorterCapture(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg required on PATH: %v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "ShorterRef.mp4")
	// 3-second source clip, 1-second captured clip, QualitySeconds=10.
	cmd := exec.CommandContext(context.Background(), ff,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=10:duration=3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", src,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate 3s source: %v\n%s", err, out)
	}
	dist := filepath.Join(dir, "dist1s.mp4")
	cmd2 := exec.CommandContext(context.Background(), ff,
		"-y", "-hide_banner", "-loglevel", "error",
		"-t", "1", "-i", src,
		"-c", "copy", dist,
	)
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("generate 1s capture: %v\n%s", err, out)
	}
	data, err := os.ReadFile(dist)
	if err != nil {
		t.Fatal(err)
	}
	hasVMAF, _ := detectLibVMAF(context.Background())
	opt := benchmarkOptions{SourceDir: dir, QualitySeconds: 10}
	qm := evaluateQuality(context.Background(), opt, hasVMAF, "ShorterRef", "sdr", data, ".mp4", 0)
	if !qm.Measured || qm.WindowSeconds > 2 || qm.FramesCompared < 8 || qm.SSIM < 0.99 {
		t.Fatalf("expected clamped window quality success on 1s capture vs 3s source, got %+v (note=%s)", qm, qm.Note)
	}
}
