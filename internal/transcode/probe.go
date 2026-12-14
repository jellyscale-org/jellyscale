package transcode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"jellyscale/internal/mediatool"
)

// A worker's start in reference cores (docs/engine/workers.md, "What a job costs"). A reference core is one saturated
// logical CPU of the reference machine, its SMT sibling busy too, since a worker that admission fills is saturated. The
// probe encodes a synthetic picture once per CPU the worker may use, all at once, so that siblings are busy as they are
// under load, and is scored in CPU-seconds per film-second. Another tenant's load on the same CPUs makes it read slow
// (1.03 against 0.65 on three i5 CPUs beside a 4K re-encode), so it sets a start and never a ceiling.
const (
	// probeReference is the probe's CPU-seconds per film-second on the reference machine with a sibling pair saturated:
	// 0.497 to 0.570 over six runs on a 7800X3D, ffmpeg 9.1, their mean 0.53. On an i5-10500T it read 0.87 on
	// two sibling pairs, where the hard 4K HDR and 1080p re-encodes cost 1.76 and 1.70 times the reference's.
	probeReference = 0.53
	// probeFrames is the film each process encodes: 4 s at 24 fps, about 2 to 3 s of wall time on either machine.
	probeFrames = 96
	// probeMostProcesses bounds the processes and their memory on a large machine (shortcut: a machine of more CPUs is
	// probed on 16 of them, unsaturated, so it reads faster; its speed is capped at the reference's anyway).
	probeMostProcesses = 16
	probeTimeout       = 30 * time.Second
)

// probeArgs is the probe's ffmpeg: the engine's own x264 settings on a 1080p testsrc2, one thread, nothing written.
var probeArgs = []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24",
	"-frames:v", strconv.Itoa(probeFrames), "-vf", "format=yuv420p", "-c:v", "libx264", "-preset", "veryfast",
	"-profile:v", "high", "-crf", "23", "-threads", "1",
	"-x264-params", "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000", "-f", "null", "-"}

// probeCPU runs the probe on cpus CPUs and says its CPU-seconds per film-second.
func probeCPU(ctx context.Context, cpus float64) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	n := min(max(int(math.Ceil(cpus)), 1), probeMostProcesses)
	used := make([]float64, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			cmd := mediatool.Command(ctx, "ffmpeg", probeArgs...)
			if errs[i] = mediatool.Start(cmd); errs[i] != nil {
				return
			}
			if errs[i] = cmd.Wait(); errs[i] != nil {
				return
			}
			used[i] = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return 0, fmt.Errorf("the CPU probe's ffmpeg failed: %w", err)
	}
	sum := 0.0
	for _, seconds := range used {
		sum += seconds
	}
	if sum <= 0 {
		return 0, errors.New("the CPU probe's ffmpeg used no CPU the system could count")
	}
	return sum / (float64(n) * probeFrames / 24), nil
}

// speedOf is reference cores per CPU from a probe's CPU-seconds per film-second: never above one, so a CPU faster than
// the reference, or the reference itself read a little fast, keeps today's start; one within the dead band counts as one.
func speedOf(perFilmSecond float64) float64 {
	speed := probeReference / perFilmSecond
	if speed >= 1-deadBand {
		return 1
	}
	return speed
}
