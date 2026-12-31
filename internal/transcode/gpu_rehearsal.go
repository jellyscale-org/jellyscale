package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"jellyscale/internal/mediatool"
)

const (
	// gpuEncodeBudgetDefault is the conservative GPU session unit budget used
	// when a worker advertises h264_vaapi without a calibrated gpu_enc_budget
	// (mixed-version replicas or a failed startup rehearsal): 1 concurrent 4K
	// stream (2 units) or 2 concurrent 1080p streams (1 unit each).
	gpuEncodeBudgetDefault = 2
	// maxGPUEncodeBudget caps the session budget derived from a synthetic
	// rehearsal so unexpectedly fast runs never over-promise unbounded concurrency.
	maxGPUEncodeBudget = 16
	// gpuRehearsalFrames is 2 s of 24 fps video for the GPU pipeline rehearsal.
	gpuRehearsalFrames = 48
	// gpuRehearsalTimeout bounds the GPU pipeline rehearsal so startup stays fast.
	gpuRehearsalTimeout = 10 * time.Second
	// gpuRehearsalToFilm converts synthetic testsrc2 4K GPU pipeline throughput
	// into realistic high-bitrate film throughput. On Intel UHD 630, synthetic
	// 4K -> 1080p ran at 4.47-4.68x while a 60 Mbps 4K remux ran at 2.40x.
	gpuRehearsalToFilm = 0.50
	// gpuScaleOnlyFactor discounts a 4K scale_vaapi+h264_vaapi rehearsal when
	// tonemap_vaapi cannot be exercised on generated testsrc2 (which omits
	// mastering display metadata SEI required by FFmpeg 9.1's tonemap_vaapi).
	gpuScaleOnlyFactor = 0.85
	// gpuHDTo4KFactor converts a 1080p-only pipeline rehearsal (when scale_vaapi
	// is unavailable) into a conservative 4K-equivalent speed multiplier.
	gpuHDTo4KFactor = 0.35
)

// gpuBudgetFromSpeed derives a worker's sustainable GPU encode session unit
// budget (2 units per 4K<=30fps stream, 1 unit per 1080p<=30fps stream) from
// its rehearsed 4K-equivalent real-time speed multiplier. Returns 0 when speed
// is missing or invalid so callers fall back to gpuEncodeBudgetDefault.
func gpuBudgetFromSpeed(speed float64) int {
	if !(speed > 0 && !math.IsInf(speed, 0)) {
		return 0
	}
	realSpeed := speed * gpuRehearsalToFilm
	units := int(math.Floor(realSpeed * 2.0 / admissionBound))
	if units < 1 {
		return 1
	}
	return min(units, maxGPUEncodeBudget)
}

// gpuRehearsalArgs builds the ffmpeg command arguments for a brief bounded GPU
// pipeline rehearsal on device using the best available verified pipeline
// (4K->1080p scale_vaapi+h264_vaapi when scale_vaapi is available, else
// 1080p->1080p h264_vaapi). Returns ok=false when no GPU encode entrypoint is
// available.
func gpuRehearsalArgs(device string, caps GPUCapabilities) (args []string, factor float64, ok bool) {
	if device == "" || caps.EncodeFamily != encodeFamilyH264VAAPI || caps.Entrypoint == EntrypointNone {
		return nil, 0, false
	}
	var rcArg string
	switch {
	case caps.HasRateControl(RateControlVBR):
		rcArg = "VBR"
	case caps.HasRateControl(RateControlCBR):
		rcArg = "CBR"
	case caps.HasRateControl(RateControlQVBR):
		rcArg = "QVBR"
	case caps.HasRateControl(RateControlCQP):
		rcArg = "CQP"
	default:
		return nil, 0, false
	}
	lowPower, bframes := "0", "2"
	if caps.Entrypoint == EntrypointEncSliceLP {
		lowPower, bframes = "1", "0"
	}
	src := "testsrc2=size=1920x1080:rate=24"
	vf := "format=nv12,hwupload"
	factor = gpuHDTo4KFactor
	if caps.VPPScale {
		src = "testsrc2=size=3840x2160:rate=24"
		vf = "format=nv12,hwupload,scale_vaapi=w=1920:h=1080:format=nv12"
		factor = gpuScaleOnlyFactor
	}
	args = []string{
		"-nostdin", "-hide_banner", "-nostats", "-benchmark", "-v", "info",
		"-init_hw_device", "vaapi=va:" + device, "-filter_hw_device", "va",
		"-f", "lavfi", "-i", src, "-frames:v", strconv.Itoa(gpuRehearsalFrames),
		"-vf", vf,
		"-c:v", encodeFamilyH264VAAPI, "-low_power", lowPower, "-profile:v", "high",
		"-bf", bframes, "-idr_interval", "0", "-rc_mode", rcArg,
	}
	if rcArg == "CQP" {
		args = append(args, "-qp", "24")
	} else if rcArg == "QVBR" {
		args = append(args, "-global_quality", strconv.Itoa(vaapiQVBRQuality), "-b:v", "8M", "-maxrate", "8M", "-bufsize", "8M")
	} else {
		args = append(args, "-b:v", "8M", "-maxrate", "8M", "-bufsize", "16M")
	}
	return append(args, "-f", "null", "-"), factor, true
}

// rehearseGPU runs the bounded GPU pipeline rehearsal and returns the
// conservative 4K-equivalent real-time speed multiplier (film-s / wall-s).
func rehearseGPU(parent context.Context, device string, caps GPUCapabilities, timeout time.Duration) (float64, error) {
	args, factor, ok := gpuRehearsalArgs(device, caps)
	if !ok {
		return 0, nil
	}
	if timeout <= 0 {
		timeout = gpuRehearsalTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	res, err := mediatool.Run(ctx, "ffmpeg", args, mediatool.Options{OfTranscode: true})
	film := float64(gpuRehearsalFrames) / 24.0
	switch {
	case parent.Err() != nil:
		return 0, fmt.Errorf("the GPU pipeline rehearsal was cut off: %w", parent.Err())
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return 0, fmt.Errorf("the GPU pipeline rehearsal timed out after %s", timeout)
	case err != nil:
		return 0, fmt.Errorf("the GPU pipeline rehearsal's ffmpeg failed: %w", err)
	}
	match := benchTime.FindSubmatch(res.Stderr)
	if match == nil {
		return 0, errors.New("the GPU pipeline rehearsal's ffmpeg said nothing of the time it took")
	}
	seconds, err := strconv.ParseFloat(string(match[1]), 64)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("the GPU pipeline rehearsal's ffmpeg said it took %q seconds", match[1])
	}
	return (film / seconds) * factor, nil
}

func (g *GPUDecode) hasCalibratedBudget() bool {
	if g == nil || g.Device == "" {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.encodeBudget > 0
}

func (g *GPUDecode) rehearsedBudget() (speed float64, budget int) {
	if g == nil {
		return 0, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rehearsed4KSpeed, g.encodeBudget
}

// rehearsePipelineSample runs the bounded GPU pipeline rehearsal and returns
// the measured 4K-equivalent speed and derived budget without committing them,
// so idle reprobes can discard readings disturbed by concurrent work.
func (g *GPUDecode) rehearsePipelineSample(ctx context.Context, log *slog.Logger) (speed float64, budget int, err error) {
	if g == nil || g.Device == "" {
		return 0, 0, nil
	}
	caps := g.encodeCapabilities()
	if caps.EncodeFamily != encodeFamilyH264VAAPI || caps.Entrypoint == EntrypointNone {
		return 0, 0, nil
	}
	fn := g.Rehearse
	if fn == nil {
		fn = func(ctx context.Context, device string, caps GPUCapabilities) (float64, error) {
			return rehearseGPU(ctx, device, caps, gpuRehearsalTimeout)
		}
	}
	speed, err = fn(ctx, g.Device, caps)
	if err != nil {
		if log != nil {
			log.Warn("GPU pipeline rehearsal failed; using conservative default encode budget", "device", g.Device, "default_budget", gpuEncodeBudgetDefault, "error", err)
		}
		return 0, 0, err
	}
	budget = gpuBudgetFromSpeed(speed)
	return speed, budget, nil
}

func (g *GPUDecode) commitRehearsal(speed float64, budget int, log *slog.Logger) bool {
	if g == nil || budget <= 0 {
		return false
	}
	caps := g.encodeCapabilities()
	g.mu.Lock()
	changed := speed > g.rehearsed4KSpeed || budget > g.encodeBudget
	if speed > g.rehearsed4KSpeed {
		g.rehearsed4KSpeed = speed
	}
	if budget > g.encodeBudget {
		g.encodeBudget = budget
	}
	keptSpeed, keptBudget := g.rehearsed4KSpeed, g.encodeBudget
	g.mu.Unlock()
	if log != nil && changed {
		log.Info("GPU pipeline rehearsal calibrated encode budget",
			"device", g.Device, "entrypoint", string(caps.Entrypoint),
			"gpu_4k_speed", keptSpeed, "gpu_enc_budget", keptBudget)
	}
	return changed
}

// rehearsePipeline runs the bounded GPU pipeline rehearsal and records the
// measured 4K-equivalent speed and derived session budget. It is fail-safe:
// errors and timeouts leave gpu_enc_budget unset so callers use
// gpuEncodeBudgetDefault and idle reprobes can retry later.
func (g *GPUDecode) rehearsePipeline(ctx context.Context, log *slog.Logger) bool {
	speed, budget, err := g.rehearsePipelineSample(ctx, log)
	if err != nil || budget <= 0 {
		return false
	}
	return g.commitRehearsal(speed, budget, log)
}
