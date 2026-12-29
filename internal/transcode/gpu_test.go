package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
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
	dir, log := stubGPU(t, []string{"renderD128"})
	setGPUConfig(t, log, map[string]string{"GPU_SHIM_HANG": "1"})
	done := make(chan *GPUDecode, 1)
	go func() { done <- DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 100 * time.Millisecond}) }()
	select {
	case got := <-done:
		if got.Device != "" {
			t.Fatalf("a timed-out probe advertised %+v", got)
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

func TestWorkerRetriesEveryGPUFailureOnCPU(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Each failure kind gets a worker of its own: the first failure disables the
	// profile, so a later one would not retry even if it should.
	failures := map[string]error{
		"ffmpeg exited":         ffmpegExit{err: errors.New("exit status 1"), said: "Failed to decode on the device"},
		"a stall":               &stallFault{err: errors.New("no segment in 30s")},
		"an early input end":    errEndedEarly,
		"no segment was made":   errors.New("ffmpeg ended without a segment"),
		"any other job failure": errors.New("the film changed"),
	}
	for name, failed := range failures {
		t.Run(name, func(t *testing.T) {
			w := &Worker{GPU: &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeH264: true}}}
			decode := w.GPU.decodeFor(DecodeH264)
			if !decode.on() {
				t.Fatal("the job was not given a GPU decode to fail")
			}
			job := claimed{ID: 7, Spec: playback.Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080}}
			if !w.retryCPU(context.Background(), job, decode, failed, quiet) {
				t.Fatal("a failed GPU job was not retried on the CPU")
			}
			// The retry's decode is the CPU path, and so is every later job's.
			next := w.GPU.decodeFor(DecodeH264)
			if next.on() {
				t.Fatalf("the retry would decode on the GPU again: %+v", next)
			}
			if w.retryCPU(context.Background(), job, next, failed, quiet) {
				t.Fatal("a second failure on the CPU retry retried again")
			}
		})
	}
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
			results[i] = w.retryCPU(context.Background(), job, decode, ffmpegExit{err: errors.New("exit status 1"), said: "device error"}, log)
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
	if !w.retryCPU(context.Background(), job, w.GPU.decodeFor(DecodeH264), errors.New("GPU failed"), quiet) {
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
	if !pw.retryCPU(context.Background(), prepJob, prepGPU.decodeFor(DecodeH264), errors.New("GPU failed"), quiet) {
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
