//go:build integration

package transcode

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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

// stallShim hangs only the GPU ffmpeg, so a job that reaches decode stalls and
// one that does not runs to the end. Real ffmpeg answers the CPU retry.
const stallShim = `#!/bin/sh
case " $* " in
  *"-hwaccel_device"*) exec sleep 60 ;;
esac
exec "$GPU_TEST_FFMPEG" "$@"
`

// A stall on a GPU job is the device's, not the film's. The worker's own
// evidence is seeded so that the same stall with the CPU decode would be
// counted: passing gpuDecode{} at the stallEvidence call in encode then puts
// a row in conversion_stalls and fails this test.
func TestRigGPUStallIsNotCountedAgainstTheFilm(t *testing.T) {
	r := newRig(t, nil)
	highFilm(t, r)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(stallShim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPU_TEST_FFMPEG", testenv.FFmpeg(t))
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
