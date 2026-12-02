//go:build integration

package transcode

// A worker process killed with SIGKILL while two chapter-picture jobs
// (chapterSlots) each have ffmpeg running leaves none of those ffmpeg
// processes. The worker is this test binary run again (workerProcess), so the
// kill is real. The ffmpeg here is a stand-in that notes its pid and waits, and
// only the processes whose parent is the killed worker are counted, so another
// task's ffmpeg on the machine neither passes nor fails the test.

import (
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

func TestAKilledWorkerLeavesNoFfmpegOfItsChapterPictureJobs(t *testing.T) {
	r := newRig(t, nil)
	r.track(t)
	made := filmVersion(t)
	for range chapterSlots + 1 { // One more than the slots, so a job waits.
		id := uuid.NewString()
		r.addFilm(t, id, made, media.Reading{Picture: media.MediaStream{Type: "Video"}}, []byte(`[{"StartMs":0,"Name":"a"}]`))
	}

	held := testenv.Hold(t, "ffmpeg") // The jobs' ffmpeg never ends of itself.
	worker := r.workerProcess(t, "w1", t.TempDir(), "JELLYSCALE_TEST_CHAPTERS=1", held.Env())
	if err := library.EnqueueChapterImages(t.Context(), r.pool, true); err != nil {
		t.Fatal(err)
	}

	var running []int
	waitFor(t, "an ffmpeg for each of the chapter jobs the worker has slots for", 60*time.Second, func() bool {
		running = held.ChildrenOf(worker.Process.Pid)
		return len(running) >= chapterSlots
	})
	if len(running) != chapterSlots {
		t.Fatalf("%d ffmpeg running under the worker, want chapterSlots (%d)", len(running), chapterSlots)
	}
	if err := worker.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testenv.GoneWithin(t, time.Second, running...)
}
