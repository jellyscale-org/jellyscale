package transcode

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"jellyscale/internal/mediatool"
)

// A worker's start in reference cores (docs/engine/workers.md, "What a job costs"). A reference core is one saturated
// logical CPU of the reference machine, its SMT sibling busy too, since a worker that admission fills is saturated. The
// probe encodes a synthetic picture on one such pair of the worker's CPUs, a process pinned to each, and is scored in
// CPU-seconds per film-second. Another tenant's load on the same CPUs makes it read slow (1.03 against 0.65 on i5 CPUs
// beside a 4K re-encode), so it sets a start and never a ceiling, and the worker smooths idle readings with a rolling median of three.
const (
	// probeReference is the probe's CPU-seconds per film-second on a 7800X3D sibling pair, ffmpeg 9.1: 0.497 to 0.570
	// over six runs, their mean 0.53. Unpinned on the whole machine it read 0.69 at 16 processes (all-core clocks, other
	// load) and 0.45 at 4 (idle siblings), which is why it is pinned to one pair.
	probeReference = 0.53
	// probeFrames is the film each process encodes: 4 s at 24 fps, 2 to 4 s of wall time.
	probeFrames = 96
	// probeTimeout bounds a probe whose ffmpeg hangs: the worker then starts at the reference speed and says so.
	probeTimeout = 10 * time.Second
)

// probeArgs is the probe's ffmpeg: the engine's x264 preset, profile, CRF and x264 parameters on a 1080p testsrc2, one
// thread, nothing written. The engine's level and bitrate cap are left out: a constant-quality encode of this picture
// stays under them.
var probeArgs = []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24",
	"-frames:v", strconv.Itoa(probeFrames), "-vf", "format=yuv420p", "-c:v", "libx264", "-preset", "veryfast",
	"-profile:v", "high", "-crf", "23", "-threads", "1",
	"-x264-params", "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000", "-f", "null", "-"}

// How a probe ran, as the worker's log says it.
const (
	probePinnedPair = "pinned to an SMT sibling pair"
	probePinnedOne  = "pinned to one CPU without an SMT sibling"
	probeUnpinned   = "one process, unpinned, because pinning was refused"
)

// probeCPU runs the probe once per CPU in cpus, each process pinned to its CPU by pin, and says its CPU-seconds per
// film-second and how it ran. Where pinning is refused, as a cluster's security policy may, it runs one process unpinned
// instead: alone on a core it reads fast, at worst the reference's speed, which is today's start.
func probeCPU(ctx context.Context, cpus []int, pin func(pid, cpu int) error) (score float64, how string, err error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	score, pinErr, err := probeRun(ctx, cpus, pin)
	switch {
	case pinErr != nil:
		score, _, err = probeRun(ctx, cpus[:1], nil)
		return score, probeUnpinned + ": " + pinErr.Error(), err
	case len(cpus) > 1:
		return score, probePinnedPair, err
	}
	return score, probePinnedOne, err
}

// probeRun is one run of the probe: a process for each CPU, pinned to it when pin is set. pinErr is a refused pin, which
// ends the run.
func probeRun(ctx context.Context, cpus []int, pin func(pid, cpu int) error) (score float64, pinErr, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n := len(cpus)
	used := make([]float64, n)
	errs, pinErrs := make([]error, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			cmd := mediatool.Command(ctx, "ffmpeg", probeArgs...)
			if errs[i] = mediatool.Start(cmd); errs[i] != nil {
				return
			}
			if pin != nil {
				// Pinned as it starts: the few milliseconds before count with the rest.
				if pinErrs[i] = pin(cmd.Process.Pid, cpus[i]); pinErrs[i] != nil {
					cancel()   // The other process would run with an idle sibling: end it too.
					cmd.Wait() //nolint:errcheck
					return
				}
			}
			if errs[i] = cmd.Wait(); errs[i] != nil {
				return
			}
			used[i] = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
		})
	}
	wg.Wait()
	if pinErr = errors.Join(pinErrs...); pinErr != nil {
		return 0, pinErr, nil
	}
	if err := errors.Join(errs...); err != nil {
		return 0, nil, fmt.Errorf("the CPU probe's ffmpeg failed: %w", err)
	}
	sum := 0.0
	for _, seconds := range used {
		sum += seconds
	}
	if sum <= 0 {
		return 0, nil, errors.New("the CPU probe's ffmpeg used no CPU the system could count")
	}
	return sum / (float64(n) * probeFrames / 24), nil, nil
}

// loneCPU is how much faster than it fills a probe on a CPU with no SMT sibling reads: the reference core is a saturated
// pair, and real films cost 10 to 20% more CPU than such a probe says (docs/engine/workers.md).
const loneCPU = 1.2

// effectiveScore is a probe's score as the reference core would read it, so that readings taken two ways compare.
func effectiveScore(perFilmSecond float64, how string) float64 {
	if how == probePinnedOne {
		return perFilmSecond * loneCPU
	}
	return perFilmSecond
}

// speedAt is speedOf a probe's score, run as how says.
func speedAt(perFilmSecond float64, how string) float64 {
	return speedOf(effectiveScore(perFilmSecond, how))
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
