package transcode

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// gpuShim stands in for ffmpeg on PATH. It says which profiles decode and logs
// every call, so discovery is tested with no device and no ffmpeg installed.
const gpuShim = `printf '%s\n' "$*" >> "$GPU_SHIM_LOG"
. "$GPU_SHIM_CONF"
case " $* " in
  *"format=p010le"*) p=hevc10 ;;
  *" -f h264 "*) p=h264 ;;
  *) p=hevc ;;
esac
[ -n "$GPU_SHIM_HANG" ] && exec sleep 30
for a in "$@"; do
  if [ -n "$GPU_SHIM_BAD_DEVICE" ] && [ "$a" = "$GPU_SHIM_BAD_DEVICE" ]; then exit 1; fi
done
case "$p" in
  h264)   [ "$GPU_SHIM_H264_OK" = 1 ] ;;
  hevc)   [ "$GPU_SHIM_HEVC_OK" = 1 ] ;;
  hevc10) [ "$GPU_SHIM_HEVC10_OK" = 1 ] ;;
esac
`

// stubGPU puts the stand-in first on PATH and makes a directory with the named
// render nodes. It returns the device directory and log path; setGPUConfig
// changes what the stand-in answers.
func stubGPU(t *testing.T, nodes []string) (string, string) {
	t.Helper()
	bin := t.TempDir()
	dir := t.TempDir()
	for _, node := range nodes {
		if err := os.WriteFile(filepath.Join(dir, node), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(t.TempDir(), "calls")
	conf := log + ".conf"
	script := "#!/bin/sh\nGPU_SHIM_LOG=" + shellQuote(log) + "\nGPU_SHIM_CONF=" + shellQuote(conf) + "\n" + gpuShim
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	setGPUConfig(t, log, nil)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir, log
}

func setGPUConfig(t *testing.T, log string, values map[string]string) {
	t.Helper()
	var b strings.Builder
	for name, value := range values {
		b.WriteString(name + "=" + shellQuote(value) + "\n")
	}
	if err := os.WriteFile(log+".conf", []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gpuCalls(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestGPUDiscoveryNoDevice(t *testing.T) {
	dir, log := stubGPU(t, nil)
	got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir})
	if got.Device != "" || len(got.ProfileNames()) != 0 {
		t.Fatalf("a worker with no render node found %+v", got)
	}
	if calls := gpuCalls(t, log); len(calls) != 0 {
		t.Fatalf("a worker with no render node ran ffmpeg %d times", len(calls))
	}
}

func TestGPUDiscoveryNoUsableProfile(t *testing.T) {
	dir, log := stubGPU(t, []string{"renderD128"})
	got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir})
	if got.Device != "" || len(got.ProfileNames()) != 0 {
		t.Fatalf("a device no profile decodes on was advertised: %+v", got)
	}
	if calls := gpuCalls(t, log); len(calls) != len(decodeProfiles) {
		t.Fatalf("probed %d profiles, want %d: %q", len(calls), len(decodeProfiles), calls)
	}
}

func TestGPUDiscoveryPartialProfiles(t *testing.T) {
	dir, log := stubGPU(t, []string{"renderD129"})
	setGPUConfig(t, log, map[string]string{"GPU_SHIM_H264_OK": "1", "GPU_SHIM_HEVC10_OK": "1"})
	got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir})
	if got.Device != filepath.Join(dir, "renderD129") {
		t.Fatalf("device %q, want the render node", got.Device)
	}
	if names := got.ProfileNames(); len(names) != 2 || names[0] != "h264" || names[1] != "hevc10" {
		t.Fatalf("profiles %v, want h264 and hevc10", names)
	}
	// The profile that failed takes the CPU path; the one that passed is used.
	if d := got.decodeFor(DecodeHEVC); d.on() {
		t.Fatalf("a failed profile was still used: %+v", d)
	}
	if d := got.decodeFor(DecodeHEVC10); d.profile != DecodeHEVC10 || d.device != got.Device {
		t.Fatalf("a 10-bit HEVC job was not given the discovered decode: %+v", d)
	}
}

func TestGPUDiscoveryUsesAnotherNodeWhenTheFirstHasNoProfile(t *testing.T) {
	dir, log := stubGPU(t, []string{"renderD128", "renderD129"})
	setGPUConfig(t, log, map[string]string{"GPU_SHIM_H264_OK": "1", "GPU_SHIM_BAD_DEVICE": filepath.Join(dir, "renderD128")})
	got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir})
	if got.Device != filepath.Join(dir, "renderD129") {
		t.Fatalf("device %q, want the second render node", got.Device)
	}
}

func TestGPUDiscoveryDeadline(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	dir, callLog := stubGPU(t, []string{"renderD128"})
	setGPUConfig(t, callLog, map[string]string{"GPU_SHIM_HANG": "1"})
	done := make(chan *GPUDecode, 1)
	go func() {
		done <- DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 100 * time.Millisecond, Log: log})
	}()
	select {
	case got := <-done:
		if got.Device != "" {
			t.Fatalf("a timed-out probe advertised %+v", got)
		}
		out := buf.String()
		if !strings.Contains(out, "GPU render device probe timed out; using the CPU path") {
			t.Fatalf("expected timeout warning, got: %s", out)
		}
		if strings.Contains(out, "no usable GPU decode profile found") {
			t.Fatalf("timed-out probe misreported as no usable profile: %s", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not return at its deadline")
	}
}

func TestGPUFailureDisablesTheProfile(t *testing.T) {
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true}}
	if !gpu.disable(DecodeH264) {
		t.Fatal("the first failure did not disable the profile")
	}
	if gpu.disable(DecodeH264) {
		t.Fatal("a second disable reported that it disabled the profile again")
	}
	if d := gpu.decodeFor(DecodeH264); d.on() {
		t.Fatalf("a disabled profile was still used: %+v", d)
	}
	if d := gpu.decodeFor(DecodeHEVC10); d.profile != DecodeHEVC10 {
		t.Fatal("disabling one profile took another with it")
	}
	if names := gpu.ProfileNames(); len(names) != 1 || names[0] != "hevc10" {
		t.Fatalf("advertised profiles %v, want only hevc10", names)
	}
}

func TestWorkerRetriesGenuineGPUFaultsOnCPU(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	failures := []struct {
		name      string
		err       error
		immediate bool
	}{
		{"vaapi init", ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1 (unknown libva error)."}, true},
		{"libva error", ffmpegExit{err: errors.New("exit status 1"), said: "libva error: /usr/lib/dri/iHD_drv_video.so init failed"}, true},
		{"hwaccel setup", ffmpegExit{err: errors.New("exit status 1"), said: "Failed setup for format vaapi: hwaccel initialisation returned error."}, true},
		{"render node missing", ffmpegExit{err: errors.New("exit status 1"), said: "/dev/dri/renderD128: No such file or directory"}, true},
		{"surface creation", ffmpegExit{err: errors.New("exit status 1"), said: "vaCreateSurfaces failed: -1"}, true},
		{"a GPU stall", &stallFault{err: errors.New("no segment in 30s")}, true},
		{"hwdownload failure", ffmpegExit{err: errors.New("exit status 1"), said: "Impossible to convert between the formats supported by the filter 'Parsed_hwdownload_0'"}, false},
		{"device decode error", ffmpegExit{err: errors.New("exit status 1"), said: "Failed to decode on the device"}, false},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}}
			decode := w.GPU.decodeFor(DecodeH264)
			if !decode.on() {
				t.Fatal("the job was not given a GPU decode to fail")
			}
			job := claimed{ID: 7, Spec: playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080}}
			if !w.retryCPU(context.Background(), job, decode, tc.err, quiet) {
				t.Fatal("a genuine GPU failure was not retried on the CPU")
			}
			next := w.GPU.decodeFor(DecodeH264)
			if tc.immediate {
				if next.on() {
					t.Fatalf("init/stall fault kept profile enabled during cooldown: %+v", next)
				}
				if w.retryCPU(context.Background(), job, next, tc.err, quiet) {
					t.Fatal("a second failure on the CPU retry retried again")
				}
				return
			}
			// Non-init runtime decode errors wait for the CPU retry to succeed before disabling.
			if !next.on() {
				t.Fatalf("non-init decode fault disabled profile before CPU retry succeeded: %+v", next)
			}
			w.disableGPUProfile(decode, quiet)
			if after := w.GPU.decodeFor(DecodeH264); after.on() {
				t.Fatalf("profile remained enabled after confirmed CPU retry: %+v", after)
			}
		})
	}
}

func TestWorkerDoesNotDisableGPUForNonGPUFailures(t *testing.T) {
	// Real exit errors matching invalidData (183) and decodeMaxErrors (69).
	invalidDataExit := exec.Command("sh", "-c", "exit 183").Run()
	if exitStatus(invalidDataExit) != invalidData {
		t.Fatalf("setup exit status = %d, want %d", exitStatus(invalidDataExit), invalidData)
	}
	maxErrorsExit := exec.Command("sh", "-c", "exit 69").Run()
	if exitStatus(maxErrorsExit) != decodeMaxErrors {
		t.Fatalf("setup exit status = %d, want %d", exitStatus(maxErrorsExit), decodeMaxErrors)
	}
	const corruptVAAPIStderr = "libva info: VA-API version 1.22.0\n" +
		"[h264 @ 0x1] Failed to end picture decode issue: 1\n" +
		"[h264 @ 0x1] hardware accelerator failed to decode picture\n" +
		"[vist#0:0/h264] Error submitting packet to decoder: Invalid data found when processing input\n" +
		"[Parsed_hwdownload_0 @ 0x2] Failed to configure vaapi output\n" +
		"Decode error rate 1 exceeds maximum 0.666667\n"
	failures := map[string]error{
		"store timeout":                 fromStore("films", store.ErrTimeout),
		"store unreachable":             store.ErrUnreachable,
		"store refused":                 store.ErrRefused,
		"store interrupted":             store.ErrInterrupted,
		"store changed":                 store.ErrChanged,
		"store failed":                  store.ErrFailed,
		"store not found":               store.ErrNotFound,
		"store bad key":                 store.ErrBadKey,
		"upload error":                  &uploadError{err: store.ErrFailed},
		"store error naming vaapi":      fromStore("films", fmt.Errorf("%w: vaapi mentioned", store.ErrTimeout)),
		"pool error":                    &poolError{err: errors.New("connection lost")},
		"an early input end":            errEndedEarly,
		"wrong keyframe index":          errWrongIndex,
		"io EOF":                        io.EOF,
		"unexpected EOF":                io.ErrUnexpectedEOF,
		"files own error":               &filesOwnError{err: errors.New("corrupt input")},
		"invalid data exit status":      ffmpegExit{err: invalidDataExit, said: "vaapi mentioned"},
		"corrupt H264 VAAPI exit 69":    ffmpegExit{err: maxErrorsExit, said: corruptVAAPIStderr},
		"exit 69 without init fault":    ffmpegExit{err: maxErrorsExit, said: "hardware accelerator failed to decode picture"},
		"corrupt error rate with vaapi": ffmpegExit{err: errors.New("exit status 1"), said: "vaapi: Decode error rate 1 exceeds maximum 0.666667"},
		"benign libva info line":        ffmpegExit{err: errors.New("exit status 1"), said: "libva info: VA-API version 1.22.0\nServer returned 500 Internal Server Error"},
		"disk full with vaapi":          ffmpegExit{err: errors.New("exit status 1"), said: "libva info: VA-API version 1.22.0\nvaapi: No space left on device"},
		"read-only fs with vaapi":       ffmpegExit{err: errors.New("exit status 1"), said: "vaapi: Read-only file system"},
		"disk quota with vaapi":         ffmpegExit{err: errors.New("exit status 1"), said: "vaapi: Disk quota exceeded"},
		"too many files with vaapi":     ffmpegExit{err: errors.New("exit status 1"), said: "vaapi: Too many open files"},
		"non-GPU stall":                 &stallFault{err: errors.New("no segment in 30s"), nonGPU: true},
		"disallowed format":             ffmpegExit{err: errors.New("exit status 1"), said: notAFilm},
		"corrupt input stderr":          ffmpegExit{err: errors.New("exit status 1"), said: "Invalid data found when processing input"},
		"HTTP error stderr":             ffmpegExit{err: errors.New("exit status 1"), said: "Server returned 500 Internal Server Error"},
		"EOF stderr":                    ffmpegExit{err: errors.New("exit status 1"), said: "End of file"},
		"empty stderr":                  ffmpegExit{err: errors.New("exit status 1"), said: ""},
		"no segment was made":           errors.New("ffmpeg ended without a segment"),
		"other non-GPU failure":         errors.New("the film changed"),
		"worker scratch fault":          &workerFault{err: errors.New("scratch disk full")},
		"missing ffmpeg binary":         &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound},
		"context canceled":              context.Canceled,
		"context deadline exceeded":     context.DeadlineExceeded,
		"interrupted":                   errInterrupted,
		"draining":                      errDraining,
		"helper left":                   errHelperLeft,
		"lock lost":                     errLockLost,
		"waiting for postgres":          errWaiting,
		"no viewer":                     errNoViewer,
	}
	for name, failed := range failures {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
			spec := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080}
			gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
			w := &Worker{
				GPU:  gpu,
				live: map[int64]liveJob{7: {cost: spec.GPUCost(DecodeH264)}},
			}
			decode := gpu.decodeFor(DecodeH264)
			job := claimed{ID: 7, Spec: spec}
			if w.retryCPU(context.Background(), job, decode, failed, log) {
				t.Fatalf("non-GPU failure %v triggered a CPU retry", failed)
			}
			if !gpu.decodeFor(DecodeH264).on() {
				t.Fatalf("non-GPU failure %v disabled the GPU profile", failed)
			}
			if got := w.live[7].cost; got != spec.GPUCost(DecodeH264) {
				t.Fatalf("non-GPU failure changed live cost to %v, want GPU cost %v", got, spec.GPUCost(DecodeH264))
			}
			if logged.Len() != 0 {
				t.Fatalf("non-GPU failure logged unexpected warning: %s", logged.String())
			}
		})
	}
}

// A genuine GPU fault disables the profile only for a bounded cooldown, then
// automatically recovers across decodeFor, ProfileNames, liveGPUProfiles,
// publishGPUProfiles, and live cost tracking without restarting the worker.
func TestGPUCooldownAndAutomaticRecovery(t *testing.T) {
	var clockMu sync.Mutex
	current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	const cooldown = 2 * time.Minute
	gpu := &GPUDecode{
		Device:   "/dev/dri/renderD128",
		Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC10: true},
		Cooldown: cooldown,
		Now:      now,
	}
	w := &Worker{ID: "gpu-worker", GPU: gpu}
	spec := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, GPUDecode: DecodeH264}
	gpuFault := ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1"}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	job1 := claimed{ID: 1, Spec: spec}
	w.track(job1)
	if !w.retryCPU(context.Background(), job1, gpu.decodeFor(DecodeH264), gpuFault, quiet) {
		t.Fatal("first genuine GPU fault did not retry on CPU")
	}
	// Disabled during cooldown, while other profiles stay usable.
	if got := gpu.ProfileNames(); !slices.Equal(got, []string{"hevc10"}) {
		t.Fatalf("profiles during cooldown = %v, want [hevc10]", got)
	}
	if d := gpu.decodeFor(DecodeH264); d.on() {
		t.Fatalf("h264 remained usable during cooldown: %+v", d)
	}
	nodes := []capNode{gpuPriceNode("gpu-worker", 2, DecodeH264, DecodeHEVC10)}
	w.liveGPUProfiles(nodes)
	if !slices.Equal(nodes[0].GPU, []string{"hevc10"}) {
		t.Fatalf("liveGPUProfiles during cooldown = %v, want [hevc10]", nodes[0].GPU)
	}
	row := &gpuRowExec{}
	if err := w.publishGPUProfiles(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if got, _ := row.args[1].([]string); !slices.Equal(got, []string{"hevc10"}) {
		t.Fatalf("published profiles during cooldown = %v, want [hevc10]", got)
	}
	// New job tracked during cooldown gets CPU cost.
	job2 := claimed{ID: 2, Spec: spec}
	w.track(job2)
	if got := w.live[job2.ID].cost; got != spec.Cost() {
		t.Fatalf("job tracked during cooldown cost = %v, want CPU cost %v", got, spec.Cost())
	}

	// Just before cooldown expires: still disabled.
	advance(cooldown - time.Second)
	if d := gpu.decodeFor(DecodeH264); d.on() {
		t.Fatalf("h264 recovered before cooldown elapsed: %+v", d)
	}

	// At cooldown expiration: automatically recovered.
	advance(time.Second)
	if d := gpu.decodeFor(DecodeH264); !d.on() || d.profile != DecodeH264 {
		t.Fatalf("h264 did not recover after cooldown: %+v", d)
	}
	if got := gpu.ProfileNames(); !slices.Equal(got, []string{"h264", "hevc10"}) {
		t.Fatalf("profiles after recovery = %v, want [h264 hevc10]", got)
	}
	w.liveGPUProfiles(nodes)
	if !slices.Equal(nodes[0].GPU, []string{"h264", "hevc10"}) {
		t.Fatalf("liveGPUProfiles after recovery = %v, want [h264 hevc10]", nodes[0].GPU)
	}
	if err := w.publishGPUProfiles(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if got, _ := row.args[1].([]string); !slices.Equal(got, []string{"h264", "hevc10"}) {
		t.Fatalf("published profiles after recovery = %v, want [h264 hevc10]", got)
	}
	// New job tracked after recovery gets GPU cost again.
	job3 := claimed{ID: 3, Spec: spec}
	w.track(job3)
	if got := w.live[job3.ID].cost; got != spec.GPUCost(DecodeH264) {
		t.Fatalf("job tracked after recovery cost = %v, want GPU cost %v", got, spec.GPUCost(DecodeH264))
	}

	// A repeated genuine GPU fault after recovery cools it down again and recovers again.
	if !gpu.disable(DecodeH264) {
		t.Fatal("a repeated fault after recovery did not disable h264 again")
	}
	if d := gpu.decodeFor(DecodeH264); d.on() {
		t.Fatalf("h264 stayed enabled after repeated fault: %+v", d)
	}
	advance(cooldown)
	if d := gpu.decodeFor(DecodeH264); !d.on() {
		t.Fatalf("h264 did not recover after second cooldown: %+v", d)
	}
}

func TestRetryGPUOnCPUDoesNotReDisableAfterCooldownExpiry(t *testing.T) {
	var clockMu sync.Mutex
	current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	const cooldown = 5 * time.Minute
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	spec := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, GPUDecode: DecodeH264}
	job := claimed{ID: 21, Spec: spec}

	t.Run("immediate fault does not re-disable after cooldown expires during CPU retry", func(t *testing.T) {
		gpu := &GPUDecode{
			Device:   "/dev/dri/renderD128",
			Profiles: map[DecodeProfile]bool{DecodeH264: true},
			Cooldown: cooldown,
			Now:      now,
		}
		w := &Worker{GPU: gpu}
		initErr := ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1"}
		decode := gpu.decodeFor(DecodeH264)
		got := w.retryGPUOnCPU(context.Background(), job, decode, initErr, quiet, func() error {
			// Disabled during the CPU retry, then cooldown expires before the retry finishes.
			if gpu.decodeFor(DecodeH264).on() {
				t.Fatal("init fault did not disable h264 immediately")
			}
			advance(cooldown)
			if !gpu.decodeFor(DecodeH264).on() {
				t.Fatal("h264 did not recover when cooldown elapsed")
			}
			return nil
		})
		if got != nil {
			t.Fatalf("retryGPUOnCPU returned %v, want nil", got)
		}
		if !gpu.decodeFor(DecodeH264).on() {
			t.Fatal("completing a long CPU retry after cooldown expiry re-disabled recovered h264")
		}
	})

	t.Run("deferred fault disables only when CPU retry succeeds", func(t *testing.T) {
		gpu := &GPUDecode{
			Device:   "/dev/dri/renderD128",
			Profiles: map[DecodeProfile]bool{DecodeH264: true},
			Cooldown: cooldown,
			Now:      now,
		}
		w := &Worker{GPU: gpu}
		decodeErr := ffmpegExit{err: errors.New("exit status 1"), said: "Failed to decode on the device"}
		decode := gpu.decodeFor(DecodeH264)
		// Failing CPU retry keeps the profile enabled.
		if err := w.retryGPUOnCPU(context.Background(), job, decode, decodeErr, quiet, func() error {
			return errors.New("CPU decode also failed")
		}); err == nil {
			t.Fatal("expected CPU retry failure to propagate")
		}
		if !gpu.decodeFor(DecodeH264).on() {
			t.Fatal("failed CPU retry disabled h264 for a deferred fault")
		}
		// Succeeding CPU retry confirms the film is decodable and disables the profile for cooldown.
		if err := w.retryGPUOnCPU(context.Background(), job, decode, decodeErr, quiet, func() error {
			return nil
		}); err != nil {
			t.Fatalf("retryGPUOnCPU returned %v, want nil", err)
		}
		if gpu.decodeFor(DecodeH264).on() {
			t.Fatal("succeeding CPU retry did not disable h264 for a deferred fault")
		}
	})
}

func TestGPUDiscoveryDistinguishesMissingDeviceAndPermissionDenied(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		missing := filepath.Join(t.TempDir(), "no-dri")
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: missing, Log: log})
		if got.Device != "" {
			t.Fatalf("expected no device, got %+v", got)
		}
		out := buf.String()
		if !strings.Contains(out, "no GPU render device directory found") {
			t.Fatalf("expected missing-directory message, got: %s", out)
		}
		if strings.Contains(strings.ToLower(out), "permission denied") {
			t.Fatalf("missing directory misreported as permission denied: %s", out)
		}
	})

	t.Run("directory with no render nodes", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		dir, callLog := stubGPU(t, nil)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Log: log})
		if got.Device != "" {
			t.Fatalf("expected no device, got %+v", got)
		}
		if calls := gpuCalls(t, callLog); len(calls) != 0 {
			t.Fatalf("expected 0 ffmpeg calls, got %d", len(calls))
		}
		out := buf.String()
		if !strings.Contains(out, "no GPU render device found") {
			t.Fatalf("expected missing-device message, got: %s", out)
		}
		if strings.Contains(strings.ToLower(out), "permission denied") {
			t.Fatalf("missing render node misreported as permission denied: %s", out)
		}
	})

	for name, permErr := range map[string]error{"EACCES": syscall.EACCES, "EPERM": syscall.EPERM} {
		t.Run("permission denied "+name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			dir, callLog := stubGPU(t, []string{"renderD128"})
			got := DiscoverGPU(context.Background(), GPUProbe{
				Dir:  dir,
				Log:  log,
				Open: func(string) error { return permErr },
			})
			if got.Device != "" {
				t.Fatalf("expected no device, got %+v", got)
			}
			if calls := gpuCalls(t, callLog); len(calls) != 0 {
				t.Fatalf("expected 0 ffmpeg calls when open is denied, got %d", len(calls))
			}
			out := buf.String()
			if lines := strings.Count(strings.TrimSpace(out), "\n") + 1; strings.TrimSpace(out) == "" || lines != 1 {
				t.Fatalf("expected exactly 1 permission-denied log line, got %d: %s", lines, out)
			}
			if !strings.Contains(strings.ToLower(out), "permission denied") {
				t.Fatalf("expected permission-denied diagnostic, got: %s", out)
			}
			for _, want := range []string{"supplementalGroups", "render group", "device plugin", "using the CPU path"} {
				if !strings.Contains(out, want) {
					t.Fatalf("expected %q in permission-denied diagnostic, got: %s", want, out)
				}
			}
		})
	}

	t.Run("non-permission open error does not claim no render device found", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		dir, callLog := stubGPU(t, []string{"renderD128"})
		got := DiscoverGPU(context.Background(), GPUProbe{
			Dir:  dir,
			Log:  log,
			Open: func(string) error { return syscall.ENODEV },
		})
		if got.Device != "" {
			t.Fatalf("expected no device, got %+v", got)
		}
		if calls := gpuCalls(t, callLog); len(calls) != 0 {
			t.Fatalf("expected 0 ffmpeg calls when open fails, got %d", len(calls))
		}
		out := buf.String()
		if strings.Contains(out, "no GPU render device found") {
			t.Fatalf("ENODEV node misreported as no render device found: %s", out)
		}
		if !strings.Contains(out, "no usable GPU render device could be opened") {
			t.Fatalf("expected open-failure summary, got: %s", out)
		}
	})

	t.Run("permission denied on first node falls through to second", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		dir, callLog := stubGPU(t, []string{"renderD128", "renderD129"})
		setGPUConfig(t, callLog, map[string]string{"GPU_SHIM_H264_OK": "1"})
		deniedNode := filepath.Join(dir, "renderD128")
		got := DiscoverGPU(context.Background(), GPUProbe{
			Dir: dir,
			Log: log,
			Open: func(path string) error {
				if path == deniedNode {
					return syscall.EACCES
				}
				return nil
			},
		})
		want := filepath.Join(dir, "renderD129")
		if got.Device != want || !slices.Equal(got.ProfileNames(), []string{"h264"}) {
			t.Fatalf("got device %q profiles %v, want %q [h264]", got.Device, got.ProfileNames(), want)
		}
		out := buf.String()
		if !strings.Contains(strings.ToLower(out), "permission denied") {
			t.Fatalf("expected permission-denied warning for %s, got: %s", deniedNode, out)
		}
		if strings.Contains(out, "using the CPU path") {
			t.Fatalf("fallback to usable second node falsely logged CPU path: %s", out)
		}
	})

	t.Run("multiple denied nodes log each device with CPU path and no extra summary", func(t *testing.T) {
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		dir, _ := stubGPU(t, []string{"renderD128", "renderD129"})
		got := DiscoverGPU(context.Background(), GPUProbe{
			Dir:  dir,
			Log:  log,
			Open: func(string) error { return syscall.EACCES },
		})
		if got.Device != "" {
			t.Fatalf("expected no device, got %+v", got)
		}
		out := strings.TrimSpace(buf.String())
		if lines := strings.Count(out, "\n") + 1; out == "" || lines != 2 {
			t.Fatalf("expected 2 lines (one per denied node), got %d: %s", lines, out)
		}
		for _, want := range []string{"renderD128", "renderD129", "supplementalGroups", "using the CPU path"} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in denied-nodes output, got: %s", want, out)
			}
		}
	})
}

// Two concurrent jobs that both started with the same GPU decode profile must
// each get a CPU retry and switch back to the CPU price, even though only the
// first failure disables the profile for future jobs.
func TestConcurrentGPUFailuresEachRetryOnCPU(t *testing.T) {
	specA := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, AudioBitrate: 96_000}
	specB := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, AudioBitrate: 128_000}
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	w := &Worker{
		GPU: gpu,
		live: map[int64]liveJob{
			1: {cost: specA.GPUCost(DecodeH264)},
			2: {cost: specB.GPUCost(DecodeH264)},
		},
	}

	jobs := []struct {
		job  claimed
		want float64
	}{
		{claimed{ID: 1, Spec: specA}, specA.Cost()},
		{claimed{ID: 2, Spec: specB}, specB.Cost()},
	}
	var ready, done sync.WaitGroup
	ready.Add(len(jobs))
	release := make(chan struct{})
	results := make([]bool, len(jobs))
	logs := make([]bytes.Buffer, len(jobs))
	for i, tc := range jobs {
		done.Add(1)
		go func(i int, job claimed) {
			defer done.Done()
			log := slog.New(slog.NewTextHandler(&logs[i], &slog.HandlerOptions{Level: slog.LevelWarn}))
			decode := w.GPU.decodeFor(DecodeH264)
			if !decode.on() {
				t.Errorf("job %d was not given a GPU decode to fail", job.ID)
				ready.Done()
				return
			}
			ready.Done()
			<-release
			results[i] = w.retryCPU(context.Background(), job, decode, ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1"}, log)
		}(i, tc.job)
	}
	ready.Wait()
	close(release)
	done.Wait()

	for i, tc := range jobs {
		if !results[i] {
			t.Errorf("concurrent GPU job %d was not retried on the CPU", tc.job.ID)
		}
		if got := w.live[tc.job.ID].cost; got != tc.want {
			t.Errorf("job %d holds %v cores after retry, want the CPU price %v", tc.job.ID, got, tc.want)
		}
		if !strings.Contains(logs[i].String(), "GPU decode failed; retrying this job on the CPU") {
			t.Errorf("job %d did not log its CPU retry: %s", tc.job.ID, logs[i].String())
		}
	}
	if next := w.GPU.decodeFor(DecodeH264); next.on() {
		t.Fatalf("the profile stayed enabled for later jobs: %+v", next)
	}
}

// A GPU job that failed and is retried on the CPU holds the CPU price at once:
// liveJob is a value in the map, so editing a copy would leave the GPU price in
// the worker's ledger, busy gauge and capacity samples.
func TestRetriedGPUJobIsPricedOnTheCPU(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	spec := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080}
	w := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}},
		live: map[int64]liveJob{7: {cost: spec.GPUCost(DecodeH264)}}}
	job := claimed{ID: 7, Spec: spec}
	gpuFault := ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1"}
	if !w.retryCPU(context.Background(), job, w.GPU.decodeFor(DecodeH264), gpuFault, quiet) {
		t.Fatal("the failed GPU job was not retried")
	}
	if got := w.live[7].cost; got != spec.Cost() {
		t.Fatalf("the retried job holds %v cores, want the CPU price %v", got, spec.Cost())
	}
}

// A job tracked while its GPU profile was enabled switches back to CPU cost if
// another job disables the profile before encode resolves decode, and prepare
// jobs keep their registered-core cap on both setLiveCost and retryCPU.
func TestLiveCostUpdatesWhenProfileDisabledBeforeEncode(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	spec := playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Width: 1920, Height: 1080, GPUDecode: DecodeH264}
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	w := &Worker{GPU: gpu}
	job := claimed{ID: 11, Spec: spec}
	w.track(job)
	if got := w.live[job.ID].cost; got != spec.GPUCost(DecodeH264) {
		t.Fatalf("tracked cost = %v, want GPU cost %v", got, spec.GPUCost(DecodeH264))
	}
	gpu.disable(DecodeH264)
	w.setLiveCost(job, gpuForJob(w.GPU, DecodeProfile(job.Spec.GPUDecode), job.Start))
	if got := w.live[job.ID].cost; got != spec.Cost() {
		t.Fatalf("cost after disable before encode = %v, want CPU cost %v", got, spec.Cost())
	}

	prepGPU := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	pw := &Worker{GPU: prepGPU, Segments: resettingStore{}, Kernel: &fakeKernel{cpus: 1}, Cores: 1}
	wantCap, _ := pw.registered()
	if wantCap <= 0 || wantCap >= spec.GPUCost(DecodeH264) {
		t.Fatalf("registered cores = %v, want between 0 and GPU cost %v", wantCap, spec.GPUCost(DecodeH264))
	}
	prepJob := claimed{ID: 12, Spec: spec, Prepare: true}
	pw.track(prepJob)
	if got := pw.live[prepJob.ID].cost; got != wantCap {
		t.Fatalf("tracked prepare cost = %v, want capped %v", got, wantCap)
	}
	gpuFault := ffmpegExit{err: errors.New("exit status 1"), said: "Failed to initialise VAAPI connection: -1"}
	if !pw.retryCPU(context.Background(), prepJob, prepGPU.decodeFor(DecodeH264), gpuFault, quiet) {
		t.Fatal("failed GPU prepare job was not retried on CPU")
	}
	if got := pw.live[prepJob.ID].cost; got != wantCap {
		t.Fatalf("retried prepare cost = %v, want capped %v", got, wantCap)
	}
}

func TestWorkerDoesNotRetryAStoppedOrPreemptedJob(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	failed := ffmpegExit{err: errors.New("exit status 1"), said: "no VAAPI device"}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	other := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}}
	if other.retryCPU(stopped, claimed{}, other.GPU.decodeFor(DecodeH264), failed, quiet) {
		t.Fatal("a stopped job was retried")
	}
	w := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}}
	if w.retryCPU(context.Background(), claimed{}, gpuDecode{}, failed, quiet) {
		t.Fatal("a CPU job was retried")
	}
	if w.retryCPU(context.Background(), claimed{}, w.GPU.decodeFor(DecodeH264), errHelperLeft, quiet) {
		t.Fatal("a preempted helper was retried")
	}
	if w.retryCPU(context.Background(), claimed{}, w.GPU.decodeFor(DecodeH264), errInterrupted, quiet) {
		t.Fatal("an interrupted job was retried")
	}
	if w.retryCPU(context.Background(), claimed{}, w.GPU.decodeFor(DecodeH264), errDraining, quiet) {
		t.Fatal("a draining job was retried")
	}
	if w.retryCPU(context.Background(), claimed{}, w.GPU.decodeFor(DecodeH264), nil, quiet) {
		t.Fatal("a job that did not fail was retried")
	}
	if !w.GPU.decodeFor(DecodeH264).on() {
		t.Fatal("a non-retried failure disabled a healthy GPU profile")
	}
}

// Only the shapes whose byte parity was measured go to the GPU. A driver that
// reports a profile can still fail our hwdownload format pair on another
// chroma layout or depth, and ffmpeg exits 0 while the bytes differ.
func TestSourceProfileOnlyUsesProvedShapes(t *testing.T) {
	for _, tc := range []struct {
		name, codec, profile string
		depth                int
		want                 DecodeProfile
	}{
		{"H.264 High 8-bit", "h264", "High", 8, DecodeH264},
		{"HEVC Main 8-bit", "hevc", "Main", 8, DecodeHEVC},
		{"HEVC Main 10 10-bit", "hevc", "Main 10", 10, DecodeHEVC10},
		{"H.264 High 10", "h264", "High 10", 10, ""},
		{"H.264 High 4:2:2", "h264", "High 4:2:2", 8, ""},
		{"HEVC Main 12", "hevc", "Main 12", 12, ""},
		{"HEVC Main 4:2:2 10", "hevc", "Main 4:2:2 10", 10, ""},
		{"HEVC Main 10 at 12 bits", "hevc", "Main 10", 12, ""},
		{"AV1", "av1", "Main", 8, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			film := playback.Source{Streams: []playback.Stream{{Codec: tc.codec, Profile: tc.profile, BitDepth: tc.depth}}}
			if got := playback.VideoProfile(film.Streams[0]); got != tc.want {
				t.Fatalf("profile %q, want %q", got, tc.want)
			}
			gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true, DecodeHEVC: true, DecodeHEVC10: true}}
			if got := gpuForJob(gpu, playback.VideoProfile(film.Streams[0]), 0); (got.profile != "") != (tc.want != "") {
				t.Fatalf("job decode %+v for a source profile %q", got, tc.want)
			}
		})
	}
}

// A restart seeks with -ss before -i on device frames. Byte parity with the
// CPU path was measured at three restart points on each of two films, so a
// restart takes the same decode as a run from the start.
func TestGPUIsUsedForARestart(t *testing.T) {
	film := playback.Source{Streams: []playback.Stream{{Codec: "h264", Profile: "High", BitDepth: 8}}}
	gpu := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	for _, start := range []int{0, 5} {
		got := gpuForJob(gpu, playback.VideoProfile(film.Streams[0]), start)
		if !got.on() || got.profile != DecodeH264 || got.device != gpu.Device {
			t.Fatalf("a job from segment %d got the decode %+v, want h264 on the device", start, got)
		}
	}
	// A profile the worker never found, or one that failed, still takes the CPU
	// path at a restart: byte parity does not override discovery or retry.
	disabled := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{}}
	if got := gpuForJob(disabled, DecodeH264, 5); got.on() {
		t.Fatalf("a restart got a decode the worker never found: %+v", got)
	}
}

// A GPU stall is the device's, not the film's: the job is retried on the CPU.
func TestGPUStallIsNotCountedAgainstTheFilm(t *testing.T) {
	w := &Worker{}
	w.lockEpoch.Store(1)
	spec := playback.Spec{Item: "item", Source: "source", ETag: "etag", Width: 1920, Height: 1080, Level: 40}
	job := claimed{Spec: spec, lockEpoch: 1}
	w.made = map[string]map[int]time.Time{spec.Hash(): {0: time.Now()}}
	now := time.Now()
	if counted, _, _, _ := w.stallEvidence(job, 2, nil, gpuDecode{}, 30*time.Second, now); !counted {
		t.Fatal("the CPU job's stall was not the film's")
	}
	decode := gpuDecode{device: "/dev/dri/renderD128", profile: DecodeH264}
	if counted, _, _, _ := w.stallEvidence(job, 2, nil, decode, 30*time.Second, now); counted {
		t.Fatal("the GPU job's stall was counted against the film")
	}
}

// The options a job gets are the ones the probe proved, and nothing else.
func TestGPUDecodeArguments(t *testing.T) {
	shape := profileShape(DecodeHEVC10)
	want := []string{"-hwaccel", "vaapi", "-hwaccel_device", "/dev/dri/renderD128", "-hwaccel_output_format", "vaapi"}
	got := (gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10}).input()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("decode input %v, want %v", got, want)
	}
	if shape.download != "hwdownload,format=p010le,format=yuv420p10le" {
		t.Fatalf("10-bit download filter is %q", shape.download)
	}
	if filters := (gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10}).filters(); filters != shape.download+"," {
		t.Fatalf("picture filter prefix %q", filters)
	}
	if (gpuDecode{}).on() || (gpuDecode{}).input() != nil {
		t.Fatal("the zero value is not the CPU path")
	}
}

// bitReader reads MSB-first bits and unsigned Exp-Golomb values from an RBSP.
type bitReader struct {
	data []byte
	pos  int
}

func (r *bitReader) bit() (uint, error) {
	if r.pos >= len(r.data)*8 {
		return 0, errors.New("unexpected end of bitstream")
	}
	b := (r.data[r.pos/8] >> (7 - uint(r.pos%8))) & 1
	r.pos++
	return uint(b), nil
}

func (r *bitReader) bits(n int) (uint, error) {
	var v uint
	for range n {
		b, err := r.bit()
		if err != nil {
			return 0, err
		}
		v = (v << 1) | b
	}
	return v, nil
}

func (r *bitReader) ue() (uint, error) {
	zeros := 0
	for {
		b, err := r.bit()
		if err != nil {
			return 0, err
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, errors.New("invalid Exp-Golomb code")
		}
	}
	if zeros == 0 {
		return 0, nil
	}
	rest, err := r.bits(zeros)
	if err != nil {
		return 0, err
	}
	return (1<<uint(zeros) - 1) + rest, nil
}

func (r *bitReader) se() (int, error) {
	v, err := r.ue()
	if err != nil {
		return 0, err
	}
	if v%2 == 1 {
		return int((v + 1) / 2), nil
	}
	return -int(v / 2), nil
}

func annexBNALs(raw []byte) [][]byte {
	var starts []int
	var lens []int
	for i := 0; i < len(raw)-2; i++ {
		if raw[i] == 0 && raw[i+1] == 0 && raw[i+2] == 1 {
			if i > 0 && raw[i-1] == 0 {
				starts = append(starts, i-1)
				lens = append(lens, 4)
			} else {
				starts = append(starts, i)
				lens = append(lens, 3)
			}
		}
	}
	nals := make([][]byte, 0, len(starts))
	for i, s := range starts {
		end := len(raw)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		nals = append(nals, raw[s+lens[i]:end])
	}
	return nals
}

func stripEPB(nal []byte) []byte {
	out := make([]byte, 0, len(nal))
	zeros := 0
	for _, b := range nal {
		if zeros == 2 && b == 3 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func parseH264SPSSize(rbsp []byte) (int, int, error) {
	r := bitReader{data: rbsp}
	profileIDC, err := r.bits(8)
	if err != nil {
		return 0, 0, err
	}
	if _, err := r.bits(16); err != nil { // constraint flags + level_idc
		return 0, 0, err
	}
	if _, err := r.ue(); err != nil { // seq_parameter_set_id
		return 0, 0, err
	}
	chromaFormatIDC := uint(1)
	separateColourPlane := uint(0)
	switch profileIDC {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		if chromaFormatIDC, err = r.ue(); err != nil {
			return 0, 0, err
		}
		if chromaFormatIDC == 3 {
			if separateColourPlane, err = r.bit(); err != nil {
				return 0, 0, err
			}
		}
		if _, err := r.ue(); err != nil { // bit_depth_luma_minus8
			return 0, 0, err
		}
		if _, err := r.ue(); err != nil { // bit_depth_chroma_minus8
			return 0, 0, err
		}
		if _, err := r.bit(); err != nil { // qpprime_y_zero_transform_bypass_flag
			return 0, 0, err
		}
		scalingPresent, err := r.bit()
		if err != nil {
			return 0, 0, err
		}
		if scalingPresent == 1 {
			return 0, 0, errors.New("H.264 scaling list in probe sample unsupported by test parser")
		}
	}
	if _, err := r.ue(); err != nil { // log2_max_frame_num_minus4
		return 0, 0, err
	}
	picOrderCntType, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	if picOrderCntType == 0 {
		if _, err := r.ue(); err != nil {
			return 0, 0, err
		}
	} else if picOrderCntType == 1 {
		if _, err := r.bit(); err != nil {
			return 0, 0, err
		}
		if _, err := r.se(); err != nil {
			return 0, 0, err
		}
		if _, err := r.se(); err != nil {
			return 0, 0, err
		}
		n, err := r.ue()
		if err != nil {
			return 0, 0, err
		}
		for range n {
			if _, err := r.se(); err != nil {
				return 0, 0, err
			}
		}
	}
	if _, err := r.ue(); err != nil { // max_num_ref_frames
		return 0, 0, err
	}
	if _, err := r.bit(); err != nil { // gaps_in_frame_num_value_allowed_flag
		return 0, 0, err
	}
	picWidthInMbsMinus1, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	picHeightInMapUnitsMinus1, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	frameMbsOnly, err := r.bit()
	if err != nil {
		return 0, 0, err
	}
	if frameMbsOnly == 0 {
		if _, err := r.bit(); err != nil {
			return 0, 0, err
		}
	}
	if _, err := r.bit(); err != nil { // direct_8x8_inference_flag
		return 0, 0, err
	}
	cropFlag, err := r.bit()
	if err != nil {
		return 0, 0, err
	}
	var cropL, cropR, cropT, cropB uint
	if cropFlag == 1 {
		for _, dst := range []*uint{&cropL, &cropR, &cropT, &cropB} {
			if *dst, err = r.ue(); err != nil {
				return 0, 0, err
			}
		}
	}
	w := int((picWidthInMbsMinus1 + 1) * 16)
	h := int((2 - frameMbsOnly) * (picHeightInMapUnitsMinus1 + 1) * 16)
	subW, subH := 1, 1
	if separateColourPlane == 0 {
		switch chromaFormatIDC {
		case 1:
			subW, subH = 2, 2
		case 2:
			subW, subH = 2, 1
		}
	}
	w -= int(cropL+cropR) * subW
	h -= int(cropT+cropB) * subH * int(2-frameMbsOnly)
	return w, h, nil
}

func parseHEVCSPSSize(rbsp []byte) (int, int, error) {
	r := bitReader{data: rbsp}
	if _, err := r.bits(4); err != nil { // sps_video_parameter_set_id
		return 0, 0, err
	}
	maxSubLayersMinus1, err := r.bits(3)
	if err != nil {
		return 0, 0, err
	}
	if _, err := r.bit(); err != nil { // sps_temporal_id_nesting_flag
		return 0, 0, err
	}
	// profile_tier_level(1, maxSubLayersMinus1)
	if _, err := r.bits(96); err != nil { // general_profile_space..general_level_idc
		return 0, 0, err
	}
	subLayerProfile := make([]uint, maxSubLayersMinus1)
	subLayerLevel := make([]uint, maxSubLayersMinus1)
	for i := range maxSubLayersMinus1 {
		if subLayerProfile[i], err = r.bit(); err != nil {
			return 0, 0, err
		}
		if subLayerLevel[i], err = r.bit(); err != nil {
			return 0, 0, err
		}
	}
	if maxSubLayersMinus1 > 0 {
		if _, err := r.bits(2 * int(8-maxSubLayersMinus1)); err != nil {
			return 0, 0, err
		}
	}
	for i := range maxSubLayersMinus1 {
		if subLayerProfile[i] == 1 {
			if _, err := r.bits(88); err != nil {
				return 0, 0, err
			}
		}
		if subLayerLevel[i] == 1 {
			if _, err := r.bits(8); err != nil {
				return 0, 0, err
			}
		}
	}
	if _, err := r.ue(); err != nil { // sps_seq_parameter_set_id
		return 0, 0, err
	}
	chromaFormatIDC, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	if chromaFormatIDC == 3 {
		if _, err := r.bit(); err != nil { // separate_colour_plane_flag
			return 0, 0, err
		}
	}
	width, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	height, err := r.ue()
	if err != nil {
		return 0, 0, err
	}
	cropFlag, err := r.bit()
	if err != nil {
		return 0, 0, err
	}
	var cropL, cropR, cropT, cropB uint
	if cropFlag == 1 {
		for _, dst := range []*uint{&cropL, &cropR, &cropT, &cropB} {
			if *dst, err = r.ue(); err != nil {
				return 0, 0, err
			}
		}
	}
	subW, subH := 1, 1
	switch chromaFormatIDC {
	case 1:
		subW, subH = 2, 2
	case 2:
		subW, subH = 2, 1
	}
	return int(width) - int(cropL+cropR)*subW, int(height) - int(cropT+cropB)*subH, nil
}

func probeFrameSize(format string, raw []byte) (int, int, error) {
	for _, nal := range annexBNALs(raw) {
		switch format {
		case "h264":
			if len(nal) >= 2 && nal[0]&0x1f == 7 {
				return parseH264SPSSize(stripEPB(nal[1:]))
			}
		case "hevc":
			if len(nal) >= 3 && (nal[0]>>1)&0x3f == 33 {
				return parseHEVCSPSSize(stripEPB(nal[2:]))
			}
		default:
			return 0, 0, fmt.Errorf("unsupported format %q", format)
		}
	}
	return 0, 0, fmt.Errorf("no %s SPS found", format)
}

func TestGPUProbeSamplesMeetMinimumDimensions(t *testing.T) {
	const minWidth, minHeight = 256, 256
	if len(decodeProfiles) == 0 {
		t.Fatal("decodeProfiles is empty")
	}
	for _, shape := range decodeProfiles {
		t.Run(string(shape.name), func(t *testing.T) {
			raw, err := base64.StdEncoding.DecodeString(shape.sample)
			if err != nil {
				t.Fatalf("decode base64 sample: %v", err)
			}
			w, h, err := probeFrameSize(shape.format, raw)
			if err != nil {
				t.Fatalf("parse probe frame size: %v", err)
			}
			if w < minWidth || h < minHeight {
				t.Fatalf("probe sample %s is %dx%d, want at least %dx%d", shape.name, w, h, minWidth, minHeight)
			}
			if w%16 != 0 || h%16 != 0 {
				t.Fatalf("probe sample %s dimensions %dx%d are not macroblock-aligned", shape.name, w, h)
			}
		})
	}
}

func TestGPUProbeSampleParserReadsUndersizedFrames(t *testing.T) {
	cases := []struct {
		name, format, sample string
	}{
		{"h264 32x32", "h264", "AAAAAWdkAAqs2UlsBEAAAAMAQAAADIPEiWWAAAAAAWjr48siwAAAAWWIhAAr//72c3wlcljS6Hz5"},
		{"hevc 32x32", "hevc", "AAAAAUABDAH//wFgAAADAJAAAAMAAAMAHpWYCQAAAAFCAQEBYAAAAwCQAAADAAADAB6gQghZZWa5MrwFoCAAAAMAIAAAAwMhAAAAAUQBwXPQiQAAASgBrx2A7iOPwmA="},
		{"hevc10 32x32", "hevc", "AAAAAUABDAH//wIgAAADAJAAAAMAAAMAHpWYCQAAAAFCAQECIAAAAwCQAAADAAADAB6gQghNllZrkyvAWgIAAAMAAgAAAwAyEAAAAAFEAcFz0IkAAAEoAa8dgO4jj8Jg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := base64.StdEncoding.DecodeString(tc.sample)
			if err != nil {
				t.Fatal(err)
			}
			w, h, err := probeFrameSize(tc.format, raw)
			if err != nil {
				t.Fatal(err)
			}
			if w != 32 || h != 32 {
				t.Fatalf("parsed %dx%d, want 32x32", w, h)
			}
		})
	}
}

// TestGPUSimulatedDecoderHelper stands in for ffmpeg in
// TestGPUDiscoverySimulatedMinFrameSizeDecoder. It parses the probe file that
// DiscoverGPU wrote and rejects frames below 144x144 (or profiles named in
// GPU_SIM_FAIL_PROFILES), so no external ffmpeg binary is required.
func TestGPUSimulatedDecoderHelper(t *testing.T) {
	if os.Getenv("GPU_SIM_DECODER") != "1" {
		return
	}
	sep := slices.Index(os.Args, "--")
	if sep < 0 {
		os.Exit(2)
	}
	args := os.Args[sep+1:]
	var format, input, vf string
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "-f":
			if format == "" {
				format = args[i+1]
			}
		case "-i":
			input = args[i+1]
		case "-vf":
			vf = args[i+1]
		}
	}
	profile := format
	if strings.Contains(vf, "format=p010le") {
		profile = string(DecodeHEVC10)
	}
	if fail := os.Getenv("GPU_SIM_FAIL_PROFILES"); fail != "" {
		if slices.Contains(strings.Split(fail, ","), profile) {
			os.Exit(1)
		}
	}
	raw, err := os.ReadFile(input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read probe sample: %v\n", err)
		os.Exit(1)
	}
	w, h, err := probeFrameSize(format, raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse probe sample: %v\n", err)
		os.Exit(1)
	}
	if w < 144 || h < 144 {
		fmt.Fprintf(os.Stderr, "Hardware does not support image size %dx%d (minimum 144x144)\n", w, h)
		os.Exit(1)
	}
	os.Exit(0)
}

func simDecoderCommand(failProfiles string) func(context.Context, string, ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmdArgs := append([]string{"-test.run=^TestGPUSimulatedDecoderHelper$", "--"}, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "GPU_SIM_DECODER=1", "GPU_SIM_FAIL_PROFILES="+failProfiles)
		return cmd
	}
}

func TestGPUDiscoverySimulatedMinFrameSizeDecoder(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "renderD128")
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 30 * time.Second, Command: simDecoderCommand("")})
	if got.Device != node {
		t.Fatalf("device %q, want %q", got.Device, node)
	}
	wantAll := []string{"h264", "hevc", "hevc10"}
	if names := got.ProfileNames(); !slices.Equal(names, wantAll) {
		t.Fatalf("profiles %v, want %v", names, wantAll)
	}

	// A profile that genuinely fails decoding is still rejected while healthy
	// profiles remain enabled.
	partial := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 30 * time.Second, Command: simDecoderCommand("hevc10")})
	if partial.Device != node {
		t.Fatalf("device %q, want %q", partial.Device, node)
	}
	if names := partial.ProfileNames(); !slices.Equal(names, []string{"h264", "hevc"}) {
		t.Fatalf("profiles %v, want [h264 hevc]", names)
	}

	// When every profile fails decoding, no device is advertised.
	none := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 30 * time.Second, Command: simDecoderCommand("h264,hevc,hevc10")})
	if none.Device != "" || len(none.ProfileNames()) != 0 {
		t.Fatalf("expected no usable device when all profiles fail, got %+v", none)
	}

	// Prove the simulated decoder rejects an undersized 32x32 probe frame.
	undersized := decodeProfile{
		name:     DecodeH264,
		format:   "h264",
		sample:   "AAAAAWdkAAqs2UlsBEAAAAMAQAAADIPEiWWAAAAAAWjr48siwAAAAWWIhAAr//72c3wlcljS6Hz5",
		download: "hwdownload,format=nv12,format=yuv420p",
	}
	if probeDecode(context.Background(), simDecoderCommand(""), node, undersized, t.TempDir()) {
		t.Fatal("simulated 144x144 minimum decoder accepted a 32x32 sample")
	}
}
