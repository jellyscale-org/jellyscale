//go:build integration

package transcode

// A worker process killed with SIGKILL while its chapter-picture job has ffmpeg
// running leaves no such ffmpeg process. The worker is this test binary run again (workerProcess), so the
// kill is real. The ffmpeg here is a stand-in that notes its pid and waits, and
// only the processes whose parent is the killed worker are counted, so another
// task's ffmpeg on the machine neither passes nor fails the test.

import (
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

func TestAKilledWorkerLeavesNoFfmpegOfItsChapterPictureJob(t *testing.T) {
	r := newRig(t, nil)
	r.track(t)
	made := filmVersion(t)
	r.addFilm(t, uuid.NewString(), made, media.Reading{Picture: &media.Picture{Index: 0}}, []byte(`[{"startMs":0,"name":"a"}]`))

	held := testenv.Hold(t, "ffmpeg") // The job's ffmpeg never ends of itself.
	worker := r.workerProcess(t, "w1", t.TempDir(), "JELLYSCALE_TEST_CHAPTERS=1", held.Env())

	var running []int
	waitFor(t, "the chapter job's ffmpeg", 60*time.Second, func() bool {
		running = held.ChildrenOf(worker.Process.Pid)
		return len(running) > 0
	})
	if err := worker.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testenv.GoneWithin(t, time.Second, running...)
}
