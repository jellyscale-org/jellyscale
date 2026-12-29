//go:build integration

package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

// highFilm gives the rig a film in the one H.264 shape the probe proved: the
// rig's own film is made with ultrafast, which is Constrained Baseline and so
// would never be decoded on a GPU. The test asserts the stored profile before
// relying on it.
func highFilm(t *testing.T, r *rig) {
	t.Helper()
	const name = "gpu-high.mkv"
	path := filepath.Join(film(t), name)
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-crf", "28", "-g", "240",
		"-c:a", "aac", path)
	source := r.useFile(t, name)
	found := ""
	for _, stream := range source.Streams {
		if stream.Codec == "h264" {
			found = stream.Profile
		}
	}
	if found != "High" {
		t.Fatalf("the fixture's stored profile is %q, want High", found)
	}
	r.spec.SourceCodec = "h264"
	r.spec.GPUDecode = playback.DecodeH264
	r.spec.Level = 40
	r.spec.SourceHeight = 720
	r.hash = r.spec.Hash()
}

// A rig job whose worker believes it has a render device proves two things at
// once: the device reaches the ffmpeg command through encode, and a job that
// fails with GPU decode on is retried on the CPU and still serves its segment.
// The device does not exist, so the first decode always fails; the profile is
// then disabled and the retry makes the segment in software. Removing the
// decode at the call in encode leaves no device in the log, and removing the
// retry leaves no segment to fetch; each fails this test.
func TestRigGPUJobRetriesOnCPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	var logged lockedBuffer
	r.worker(t, func(w *Worker) {
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	})
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(11), 0); err != nil {
		t.Fatalf("the retried job made no segment: %v", err)
	}
	log := logged.String()
	if !strings.Contains(log, "/dev/dri/renderD999") || !strings.Contains(log, "GPU decode failed; retrying this job on the CPU") {
		t.Fatalf("the device never reached a gpu job, or the job was not retried on the CPU: %s", log)
	}
}

// Two jobs that start concurrently on the same GPU decode profile and both fail
// at the device must each retry on the CPU and serve their segments, while
// disabling the profile for subsequent jobs. A FIFO barrier keeps both GPU
// ffmpeg calls active together before either exits, so the second failure
// always happens after the first could already have disabled the profile.
func TestRigConcurrentGPUJobsEachRetryOnCPU(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	realFFmpeg := testenv.FFmpeg(t)
	bin := t.TempDir()
	gate := filepath.Join(bin, "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *"-hwaccel_device"*)
    if mkdir %s 2>/dev/null; then
      read _ < %s
    else
      echo go > %s
    fi
    exit 1
    ;;
esac
exec %s "$@"
`, shellQuote(gate+".first"), shellQuote(gate), shellQuote(gate), shellQuote(realFFmpeg))
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logged lockedBuffer
	var gpu *GPUDecode
	r.worker(t, func(w *Worker) {
		w.Slots = 4
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gpu = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.GPU = gpu
	})
	j := r.jobs(t)

	specA := r.spec
	specA.AudioBitrate = 96_000
	specB := r.spec
	specB.AudioBitrate = 128_000
	reqs := []struct {
		psid string
		spec playback.Spec
	}{
		{psid(21), specA},
		{psid(22), specB},
	}
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for i, req := range reqs {
		wg.Add(1)
		go func(i int, psid string, s playback.Spec) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			hash := s.Hash()
			if err := j.Watch(ctx, r.viewer(psid), hash, 0); err != nil {
				errs[i] = err
				return
			}
			body, err := bytesOf(j.Segment(ctx, s, hash, r.viewer(psid), 0, 0))
			if err == nil && len(body) == 0 {
				err = errors.New("empty segment")
			}
			errs[i] = err
		}(i, req.psid, req.spec)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("viewer %d failed after concurrent GPU decode failure: %v", i+1, err)
		}
	}
	if names := gpu.ProfileNames(); len(names) != 0 {
		t.Errorf("profiles left enabled after GPU failures: %v", names)
	}
	if got := strings.Count(logged.String(), "GPU decode failed; retrying this job on the CPU"); got != len(reqs) {
		t.Errorf("logged %d CPU retries, want %d: %s", got, len(reqs), logged.String())
	}
}

// A stall on a GPU job is the device's, not the film's. The worker's own
// evidence is seeded so that the same stall with the CPU decode would be
// counted: passing gpuDecode{} at the stallEvidence call in encode then puts
// a row in conversion_stalls and fails this test.
func TestRigGPUStallIsNotCountedAgainstTheFilm(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	// Hangs only the GPU ffmpeg, so a job that reaches decode stalls and one
	// that does not runs to the end. Real ffmpeg answers the CPU retry.
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *"-hwaccel_device"*) exec sleep 60 ;;
esac
exec %s "$@"
`, shellQuote(testenv.FFmpeg(t)))
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.worker(t, func(w *Worker) {
		w.Stall = time.Second
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
		w.made = map[string]map[int]time.Time{r.spec.Hash(): {1: time.Now()}}
	})
	j := r.jobs(t)
	if _, err := r.fetch(t, j, psid(12), 0); err != nil {
		t.Fatalf("the job retried after the GPU stall made no segment: %v", err)
	}
	if n := r.count(t, "SELECT count(*) FROM conversion_stalls"); n != 0 {
		t.Fatalf("%d stalls counted against the film; a GPU stall is the device's", n)
	}
}

// A GPU job that stood still is run again on the CPU, and one that stands still there at the segment the GPU run did has
// failed at it twice. It ends as nobody's, as a fresh job's second stall does, and none is made for the viewer who
// waited, which would stand still at it a third time. Every ffmpeg here hangs, so both runs of the one job stand still at
// the start; without the rule the job ends as the worker's fault to be made again, and a second one makes the third stall.
func TestRigAGPUJobThatStandsStillAtTheSameSegmentOnItsCPURetryGetsNoFreshJob(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logged lockedBuffer
	r.worker(t, func(w *Worker) {
		w.Log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		w.Stall = time.Second
		w.GPU = &GPUDecode{Device: "/dev/dri/renderD999", Profiles: map[DecodeProfile]bool{DecodeH264: true}}
	})
	j := r.jobs(t)
	_, err := r.fetch(t, j, psid(13), 0)
	var failed FailedError
	if !errors.As(err, &failed) || !strings.Contains(failed.Reason, "no segment") {
		t.Fatalf("got %v", err)
	}
	if got := strings.Count(logged.String(), "GPU decode failed; retrying this job on the CPU"); got != 1 {
		t.Errorf("the job was retried on the CPU %d times, want its GPU stall retried once: %s", got, logged.String())
	}
	if jobs := r.count(t, "SELECT count(*) FROM transcode_jobs"); jobs != 1 {
		t.Errorf("%d jobs ran, want the one whose GPU run and CPU retry both stood still", jobs)
	}
	if ended := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault IS NULL AND NOT again"); ended != 1 {
		t.Errorf("%d jobs ended as nobody's fault with no fresh job, want the one that stood still twice", ended)
	}
}
