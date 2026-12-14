//go:build integration

package transcode

import (
	"log/slog"
	"strings"
	"testing"
)

// A rig job whose worker believes it has a render device proves two things at
// once: the device reaches the ffmpeg command through encode, and a job that
// fails with GPU decode on is retried on the CPU and still serves its segment.
// The device does not exist, so the first decode always fails; the profile is
// then disabled and the retry makes the segment in software.
func TestRigGPUJobRetriesOnCPU(t *testing.T) {
	r := newRig(t, nil)
	r.useFile(t, "film.mkv")
	r.spec.SourceCodec = "h264"
	r.spec.Level = 40
	r.spec.SourceHeight = 720
	r.hash = r.spec.Hash()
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
