//go:build integration

package playback_test

import (
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// faultyTool puts an ffmpeg on the roles' PATH that runs the real one, except
// that a run that makes a stream first runs fault (shell, which may exec the
// real one itself as "$real" "$@") while the file it returns exists. It returns
// the option that starts the roles with it, and the file.
func faultyTool(t *testing.T, fault string) (rigOption, string) {
	t.Helper()
	real := testenv.FFmpeg(t)
	dir := t.TempDir()
	flag := filepath.Join(dir, "fault")
	script := "#!/bin/bash\nreal=" + real + "\ncase \"$*\" in *\"-f hls\"*) if [ -e " + flag + " ]; then\n" + fault + "\nfi;; esac\nexec \"$real\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return func(deploy *rig) {
		deploy.env = append(deploy.env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}, flag
}

// fullSpace is faultyTool's fault of a working space that is full: the tool's
// writes fail as the plan in the flag file says (testdata/fullspace.c).
func fullSpace(t *testing.T) string {
	t.Helper()
	source, err := filepath.Abs(filepath.Join("testdata", "fullspace.c"))
	if err != nil {
		t.Fatal(err)
	}
	library := filepath.Join(t.TempDir(), "fullspace.so")
	if out, err := testenv.Command(t, "gcc", "-shared", "-fPIC", "-o", library, source, "-ldl").CombinedOutput(); err != nil {
		t.Fatalf("building the full working space: %v\n%s", err, out)
	}
	return `LD_PRELOAD=` + library + ` FULLSPACE_PLAN="$(dirname "$0")/fault" exec "$real" "$@"`
}

// workerFaults counts the jobs that failed for their worker's own fault, each
// naming the one worker that runs.
func (deploy *rig) workerFaults() int {
	deploy.t.Helper()
	return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault = 'worker'
		AND worker = (SELECT id FROM transcode_nodes WHERE roles = 'worker')`)
}

// wantNoFilmBlamed fails the check if any film is held at fault, or any job
// failed without its worker being found at fault.
func (deploy *rig) wantNoFilmBlamed() {
	deploy.t.Helper()
	if blamed := deploy.count(`SELECT count(*) FROM copy_failures`); blamed != 0 {
		deploy.t.Errorf("%d films are held at fault for a fault of the worker", blamed)
	}
	if others := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'failed' AND fault IS DISTINCT FROM 'worker'`); others != 0 {
		deploy.t.Errorf("%d jobs failed without their worker being found at fault", others)
	}
}

// wantWholeStream asks for every segment of the playback and fails the check
// unless each is sent whole: every frame of the film's own picture its length
// holds, and its sound to within a few packets of that length.
func (deploy *rig) wantWholeStream(playing converted, frameRate float64) {
	deploy.t.Helper()
	names := deploy.segmentNames(playing)
	media := fetch(deploy.t, deploy.base, playing.in("p/index.m3u8"), nil)
	var lengths []float64
	for _, line := range strings.Split(string(media.body), "\n") {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			seconds, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
			if err != nil {
				deploy.t.Fatalf("the playlist's %s: %v", line, err)
			}
			lengths = append(lengths, seconds)
		}
	}
	if len(lengths) == 0 || len(lengths) != len(names)-1 {
		deploy.t.Fatalf("the playlist lists %d lengths for %d segments", len(lengths), len(names)-1)
	}
	head := deploy.segment(playing, names[0])
	if head.status != http.StatusOK {
		deploy.t.Fatalf("%s: %d %s", names[0], head.status, head.body)
	}
	for index, name := range names[1:] {
		got := deploy.segment(playing, name)
		if got.status != http.StatusOK {
			deploy.t.Fatalf("%s: %d %s", name, got.status, got.body)
		}
		joined := append(append([]byte{}, head.body...), got.body...)
		frames := len(strings.Fields(probed(deploy.t, joined, "v:0", "packet=pts_time")))
		sound := len(strings.Fields(probed(deploy.t, joined, "a:0", "packet=pts_time")))
		wantFrames := int(math.Round(lengths[index] * frameRate))
		wantSound := int(lengths[index]*48000/1024) - 3
		if frames != wantFrames || sound < wantSound {
			deploy.t.Errorf("%s (%.3f s) was sent with %d frames and %d packets of sound, want %d frames and at least %d packets",
				name, lengths[index], frames, sound, wantFrames, wantSound)
		}
	}
}

// wantNothingStoredEmpty fails the check if the made location holds an empty file.
func (deploy *rig) wantNothingStoredEmpty() {
	deploy.t.Helper()
	err := filepath.WalkDir(deploy.madePath(), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil && info.Size() == 0 {
			deploy.t.Errorf("%s is stored empty", filepath.Base(path))
		}
		return err
	})
	if err != nil {
		deploy.t.Fatal(err)
	}
}

// A fault of the worker's own machine that stays (its working space full, its
// media tool broken, a limit on its threads) ends the playback it was making
// for, which is told so; no film is held at fault, the worker's log says it was
// the worker, and the next Play, with the fault gone, plays the whole film at
// once.
func TestAWorkersOwnFaultEndsThePlaybackAndNeverRefusesTheFilm(t *testing.T) {
	for name, fault := range map[string]func(t *testing.T) (fault, plan string){
		"its working space is full": func(t *testing.T) (string, string) { return fullSpace(t), "0 0" },
		"its media tool is broken": func(t *testing.T) (string, string) {
			return `echo "ffmpeg: error while loading shared libraries: libavdevice.so.60: cannot open shared object file: No such file or directory" >&2; exit 127`, ""
		},
		// Every thread the tool asks for is refused: the limit counts all this user's processes.
		"its threads are limited": func(t *testing.T) (string, string) { return `ulimit -u 1`, "" },
	} {
		t.Run(name, func(t *testing.T) {
			script, plan := fault(t)
			tool, flag := faultyTool(t, script)
			deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": surround(t, ".mkv", "maroon", 20)}, tool)
			request := map[string]any{"titleId": deploy.filmID("Loud Tide"), "startMs": 0, "device": mp4Browser()}
			if err := os.WriteFile(flag, []byte(plan), 0o600); err != nil {
				t.Fatal(err)
			}
			playing := deploy.playedConverted(request)
			wantRefused(t, "a segment while the worker is at fault", deploy.segmentAfterMoves(playing, "init.mp4"), http.StatusGone, "playback-ended", "play-again")
			wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0), http.StatusGone, "conversion-stopped", "play-again")
			if faults := deploy.workerFaults(); faults == 0 {
				t.Errorf("no job is recorded as failed for its worker's fault")
			}
			deploy.wantNoFilmBlamed()
			if logs := deploy.logs(); !strings.Contains(logs, "this worker, not the film") {
				t.Errorf("the worker's log does not say the worker was at fault")
			}
			deploy.wantNothingStoredEmpty()

			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			deploy.wantWholeStream(deploy.playedConverted(request), 24)
			deploy.wantNoFilmBlamed()
		})
	}
}

// A working space that is full for a moment while a film is made cuts pieces
// short, and the tool exits as if nothing happened. No such piece is stored or
// sent: the job fails as its worker's fault, a fresh one makes the pieces
// again, and the playback under way gets every segment whole.
func TestAPieceCutShortByABrieflyFullWorkingSpaceIsMadeAgainAndNeverSent(t *testing.T) {
	tool, flag := faultyTool(t, fullSpace(t))
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 100)}, tool)
	request := map[string]any{"titleId": deploy.filmID("Long Tide"), "startMs": 0, "device": mp4Browser()}
	// The first tool's writes 12 to 19 fail, among them fragments it then lists as written.
	if err := os.WriteFile(flag, []byte("12 20"), 0o600); err != nil {
		t.Fatal(err)
	}
	playing := deploy.playedConverted(request)
	deploy.wantWholeStream(playing, 24)
	if faults := deploy.workerFaults(); faults != 1 {
		t.Errorf("%d jobs failed for the worker's fault, want the one whose working space was full", faults)
	}
	deploy.wantNoFilmBlamed()
	deploy.wantNothingStoredEmpty()
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status >= 300 {
		t.Errorf("the playback did not carry on: its report is answered %d %s", got.status, got.body)
	}
}

// A media tool stopped by a signal sent to it alone, as an operator ends one
// that ran away, fails its job as the worker's fault: the playback carries on
// with a fresh job, and no film is held at fault.
func TestAMediaToolStoppedAloneIsNoFaultOfTheFilm(t *testing.T) {
	deploy := started(t, map[string][]byte{"Long Tide (2004).mkv": surround(t, ".mkv", "maroon", 150)})
	request := map[string]any{"titleId": deploy.filmID("Long Tide"), "startMs": 0, "device": mp4Browser()}
	playing := deploy.playedConverted(request)
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	// The job waits at its lead with the tool stopped; the signal is delivered when it is let go on.
	var tools []int
	servertest.WaitUntil(t, "the job's tool to wait at its lead", func() bool {
		tools = toolsOf(t, deploy.worker)
		return len(tools) == 1
	})
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGCONT} {
		if err := syscall.Kill(tools[0], signal); err != nil {
			t.Fatal(err)
		}
	}
	servertest.WaitUntil(t, "the job to fail", func() bool { return deploy.workerFaults() == 1 })
	deploy.wantWholeStream(playing, 24)
	deploy.wantNoFilmBlamed()
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status >= 300 {
		t.Errorf("the playback did not carry on: its report is answered %d %s", got.status, got.body)
	}
}

// toolsOf are the process IDs of the ffmpeg processes the worker runs.
func toolsOf(t *testing.T, worker workerHandle) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var tools []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...
		open, closing := strings.IndexByte(string(stat), '('), strings.LastIndexByte(string(stat), ')')
		if open < 0 || closing < open {
			continue
		}
		fields := strings.Fields(string(stat)[closing+1:])
		if string(stat)[open+1:closing] == "ffmpeg" && len(fields) >= 2 && fields[1] == fmt.Sprint(worker.PID()) {
			tools = append(tools, pid)
		}
	}
	return tools
}
