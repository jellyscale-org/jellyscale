//go:build integration

package transcode

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A helper whose ffmpeg is stopped while its worker lives is given up as a stall, the film's own job makes its chunk,
// and the viewer goes on: a helper's failure is never a playback's end. The stall is counted against the film where
// the film's own stalls are. The stall limit is a seam of 8 s, longer than a healthy 4 s segment at real time; the
// input is paced at real time so the stop lands while the helper has work to do.
func TestAStoppedHelperIsGivenUpAndTheViewerGoesOn(t *testing.T) {
	slow(t)
	r := newRig(t, nil)
	// A re-encode made for a device: a stall is counted against the film only for one of those.
	spec := r.costSpec(t, "sdr1080")
	spec = spec.Framed(spec.Width, spec.Height, 40, "h264")
	r.spec, r.hash = spec, spec.Hash()
	logs := &logBuffer{}
	start := func() func() {
		return r.worker(t, func(w *Worker) {
			w.Cores, w.Slots, w.ChunkSegments = 4, 2, 4
			w.HelpBelow, w.Stall = 2, 8*time.Second
			w.Log = logs.logger()
		})
	}
	stopA, stopB := start(), start()
	j := r.jobs(t)
	played := r.playInBackground(t, j, psid(0))
	waitFor(t, "the film's own job and two helpers", 60*time.Second, func() bool {
		return len(running(r.jobsOf(t, r.hash))) == 3 && r.helperRows(t, "running") == 2
	})

	// A helper whose ffmpeg the check can find: a helper is claimed before its ffmpeg starts, and a worker runs its
	// jobs one beside another, so the one furthest ahead that runs an ffmpeg now is the one to stop.
	victim := job{}
	pid := 0
	waitFor(t, "a helper's ffmpeg", 60*time.Second, func() bool {
		for _, each := range r.jobsOf(t, r.hash) {
			if each.State != "running" || !r.isHelper(t, each.ID) {
				continue
			}
			found, ok := r.ffmpegAtStart(t, strconv.Itoa(each.Start))
			if ok && (victim.ID == 0 || each.Start > victim.Start) {
				victim, pid = each, found
			}
		}
		return victim.ID != 0
	})
	if victim.ID == 0 {
		t.Fatalf("no helper runs an ffmpeg the check can find: %+v", r.jobsOf(t, r.hash))
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGCONT) }) //nolint:errcheck
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stopping the helper's ffmpeg: %v", err)
	}
	waitFor(t, "the helper to be given up as a stall", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND state = 'failed'", victim.ID) == 1
	})
	if got := r.count(t, "SELECT COALESCE(sum(attempts), 0) FROM conversion_stalls WHERE start_ms = $1", victim.Start*4*1000); got != 1 {
		t.Errorf("the helper's stall at segment %d counts %d against the film, want one", victim.Start, got)
	}
	if lines := strings.Count(logs.String(), "made no progress"); lines == 0 {
		t.Error("the worker logged no line for the helper's stall")
	}
	if n := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE id = $1 AND state = 'running'", victim.ID); n != 0 {
		t.Error("the stalled helper still runs")
	}
	select {
	case <-played:
	case <-time.After(150 * time.Second):
		t.Fatalf("the viewer never got the whole film: %+v", r.jobsOf(t, r.hash))
	}
	for n := 0; n < filmSegments; n++ {
		if !r.stored(n) {
			t.Errorf("segment %d was never made", n)
		}
	}
	stopA()
	stopB()
}

// ffmpegAtStart is the pid of the ffmpeg this rig runs for the segment, from the kernel's own record.
func (r *rig) ffmpegAtStart(t *testing.T, segment string) (int, bool) {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil || len(raw) == 0 || !strings.Contains(string(raw), r.scratch) {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if !strings.Contains(args[0], "ffmpeg") {
			continue
		}
		for i, arg := range args {
			if arg == "-start_number" && i+1 < len(args) && args[i+1] == segment {
				return pid, true
			}
		}
	}
	return 0, false
}
