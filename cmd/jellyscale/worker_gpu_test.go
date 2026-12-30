package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"jellyscale/internal/transcode"
)

func TestDiscoverWorkerGPUStartupLogs(t *testing.T) {
	t.Run("usable device and profiles logs one clear line", func(t *testing.T) {
		dir := t.TempDir()
		node := filepath.Join(dir, "renderD128")
		if err := os.WriteFile(node, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		gpu := discoverWorkerGPU(context.Background(), transcode.GPUProbe{
			Dir:  dir,
			Log:  log,
			Open: func(string) error { return nil },
			Command: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "sh", "-c", "exit 0")
			},
		})
		if gpu.Device != node {
			t.Fatalf("device = %q, want %q", gpu.Device, node)
		}
		out := strings.TrimSpace(buf.String())
		if lines := strings.Count(out, "\n") + 1; out == "" || lines != 1 {
			t.Fatalf("expected 1 startup line, got %d: %s", lines, out)
		}
		for _, want := range []string{"GPU decode discovered", node, "h264", "hevc", "hevc10"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in startup log, got: %s", want, out)
			}
		}
		if strings.Contains(out, "using the CPU path") {
			t.Fatalf("usable GPU startup log mentioned CPU fallback: %s", out)
		}
	})

	t.Run("CQP-only LP encode logs actionable HuC diagnostic in one line", func(t *testing.T) {
		dir := t.TempDir()
		node := filepath.Join(dir, "renderD128")
		if err := os.WriteFile(node, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		shim := filepath.Join(bin, "ffmpeg")
		script := `#!/bin/sh
case " $* " in
  *"h264_vaapi -low_power 0"*) exit 1 ;;
  *"h264_vaapi -low_power 1 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSliceLP (8)." >&2
    exit 0 ;;
  *"h264_vaapi -low_power 1"*) exit 1 ;;
  *"tonemap_vaapi"*) exit 1 ;;
  *"scale_vaapi"*|*"-hwaccel vaapi"*) exit 0 ;;
esac
exit 1
`
		if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		gpu := discoverWorkerGPU(context.Background(), transcode.GPUProbe{
			Dir:  dir,
			Log:  log,
			Open: func(string) error { return nil },
			Command: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				return exec.CommandContext(ctx, shim, args...)
			},
		})
		if gpu.Device != node || !gpu.Caps.IsCQPOnly() {
			t.Fatalf("expected CQP-only caps on %s, got device=%q caps=%+v", node, gpu.Device, gpu.Caps)
		}
		out := strings.TrimSpace(buf.String())
		if lines := strings.Count(out, "\n") + 1; out == "" || lines != 1 {
			t.Fatalf("expected 1 startup line, got %d: %s", lines, out)
		}
		for _, want := range []string{"GPU decode discovered", "h264_vaapi", "EncSliceLP", "cqp", "CQP-only", "HuC", "scale_vaapi", "tonemap_vaapi unavailable"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in startup log, got: %s", want, out)
			}
		}
	})

	t.Run("missing render device logs one clear CPU fallback line", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		gpu := discoverWorkerGPU(context.Background(), transcode.GPUProbe{
			Dir: t.TempDir(),
			Log: log,
		})
		if gpu.Device != "" {
			t.Fatalf("expected no device, got %+v", gpu)
		}
		out := strings.TrimSpace(buf.String())
		if lines := strings.Count(out, "\n") + 1; out == "" || lines != 1 {
			t.Fatalf("expected 1 startup line, got %d: %s", lines, out)
		}
		for _, want := range []string{"no GPU render device found", "using the CPU path"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in startup log, got: %s", want, out)
			}
		}
	})

	for name, permErr := range map[string]error{"EACCES": syscall.EACCES, "EPERM": syscall.EPERM} {
		t.Run("permission denied "+name+" logs one actionable CPU fallback line", func(t *testing.T) {
			dir := t.TempDir()
			node := filepath.Join(dir, "renderD128")
			if err := os.WriteFile(node, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			gpu := discoverWorkerGPU(context.Background(), transcode.GPUProbe{
				Dir:  dir,
				Log:  log,
				Open: func(string) error { return permErr },
			})
			if gpu.Device != "" {
				t.Fatalf("expected no device, got %+v", gpu)
			}
			out := strings.TrimSpace(buf.String())
			if lines := strings.Count(out, "\n") + 1; out == "" || lines != 1 {
				t.Fatalf("expected 1 startup line, got %d: %s", lines, out)
			}
			for _, want := range []string{
				"permission denied",
				node,
				"supplementalGroups",
				"render group",
				"device plugin",
				"using the CPU path",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("expected %q in startup log, got: %s", want, out)
				}
			}
		})
	}
}
