//go:build integration

package transcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/db"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A provisional price is a guess for a source nobody measured. The real worker processes here declare no capacity of
// their own (no seam): each starts at half the CPUs it may use. A fresh 4-CPU worker starts at 2.0 and refuses the 3.2
// job machines-too-slow; a fresh 8-CPU reference machine starts at 4.0 and admits it, runs it on a real 300 s film,
// and still refuses a 4.8 core job. That a provisional sample is void, and so can never teach a worker 5.3, is proven
// in capacity_learn_test.go; this check proves the admission with a real worker and no seam.
func TestAProvisionalPriceNeverTeachesARealWorkerWhatItHolds(t *testing.T) {
	segments := t.TempDir()
	r := newRig(t, store.NewPosix(segments))
	longFilm(t)
	// The workers read the film at 4x real time, so the job runs past the 15 s its samples wait: at full speed the
	// whole 300 s film would be made before one counts.
	slowAt(t, "4")
	id := uuid.NewString()
	made, err := store.NewPosix(film(t)).Stat(context.Background(), "long.mkv")
	if err != nil {
		t.Fatal(err)
	}
	r.addFilm(t, id, made, media.Reading{}, nil)
	r.exec(t, "UPDATE media_sources SET store_key = 'long.mkv' WHERE id = $1", id)
	r.exec(t, "UPDATE readings SET length_ms = 300000 WHERE media_source_id = $1", id)

	spec := r.costSpec(t, "sdr1080")
	spec.Item, spec.Source, spec.ETag = db.CompactID(id), db.CompactID(id), made.ETag
	spec.LengthMs = 300_000
	spec = spec.Framed(1920, 1080, 40, "mpeg2video")
	if !spec.Provisional() || spec.Cost() != 3.2 {
		t.Fatalf("the job is provisional %t at %v cores, want a provisional 3.2", spec.Provisional(), spec.Cost())
	}

	// A fresh worker on 4 CPUs declares nothing: its start is 2.0, under the 3.2 the job costs, so Play refuses it
	// machines-too-slow before any job is queued.
	r.workerProcess(t, "prov-four", segments, "GOMAXPROCS=4", "JELLYSCALE_TEST_SLOTS=none")
	waitFor(t, "the 4-CPU worker to start at 2.0", 30*time.Second, func() bool { return r.rowCores(t, "prov-four") == 2 })
	admission, err := r.jobs(t).LookAt(context.Background(), spec, -1, r.user, "device-provisional")
	if err != nil {
		t.Fatal(err)
	}
	if admission.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("a fresh 4-CPU worker judged the 3.2 job %q, want %q", admission.Reason, playback.NoWorkerHoldsIt)
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", spec.Hash()); n != 0 {
		t.Errorf("%d jobs were queued for a play the 4-CPU worker cannot hold", n)
	}

	// A fresh worker on 8 CPUs starts at 4.0 and admits it, as a fresh reference machine does.
	r.workerProcess(t, "prov-eight", segments, "GOMAXPROCS=8", "JELLYSCALE_TEST_SLOTS=none")
	waitFor(t, "the 8-CPU worker to start at 4.0", 30*time.Second, func() bool { return r.rowCores(t, "prov-eight") == 4 })
	stop := r.playAs(t, spec, 0)
	defer stop()
	waitFor(t, "the provisional job to run to its end", 5*time.Minute, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'running'") == 0
	})
	if got := r.rowCores(t, "prov-eight"); got != 4 {
		t.Errorf("a provisional job taught the worker that it holds %v cores, want its start of 4", got)
	}
	// The unit test proves the void. This check proves the admission: the worker holds the 4 it started at, and a 4.8
	// core job is refused.
	fourK := r.costSpec(t, "sdr4k")
	fourK.Item, fourK.Source, fourK.ETag = db.CompactID(id), db.CompactID(id), made.ETag
	fourK.LengthMs = 300_000
	fourK = fourK.Framed(1920, 1080, 40, "vc1")
	if fourK.Cost() != 4.8 {
		t.Fatalf("the second job costs %v cores, want 4.8", fourK.Cost())
	}
	judged, err := r.jobs(t).LookAt(context.Background(), fourK, -1, r.user, "device-provisional")
	if err != nil {
		t.Fatal(err)
	}
	if judged.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("a worker that learned only its start judged the 4.8 job %q, want %q", judged.Reason, playback.NoWorkerHoldsIt)
	}
}

// longFilm writes a 300 second 720p film beside the rig's 90 second one, so that an encode runs past the 15 s a job
// waits before its samples count. It is made at full speed, with no shim in the way.
func longFilm(t *testing.T) string {
	t.Helper()
	path := filepath.Join(film(t), "long.mkv")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=24:duration=300",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=300",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "28", "-g", "240", "-c:a", "aac", path)
	return path
}
