package transcode

import (
	"context"
	"encoding/base64"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// EncodeEntrypoint names the verified VAAPI H.264 encode entrypoint.
type EncodeEntrypoint string

const (
	EntrypointNone       EncodeEntrypoint = ""
	EntrypointEncSlice   EncodeEntrypoint = "EncSlice"
	EntrypointEncSliceLP EncodeEntrypoint = "EncSliceLP"
)

// RateControlMode names a verified hardware encoder rate-control mode.
type RateControlMode string

const (
	RateControlQVBR RateControlMode = "qvbr"
	RateControlVBR  RateControlMode = "vbr"
	RateControlCBR  RateControlMode = "cbr"
	RateControlCQP  RateControlMode = "cqp"
)

// GPU capability flags stored in transcode_nodes.class_cores alongside the
// numeric capacity ratings. Storing them as float64 values (1) keeps the
// JSONB column strictly backward-compatible with older replicas that decode
// class_cores into map[string]float64.
const (
	gpuCapKeyPrefix     = "gpu_"
	gpuEncH264VAAPIFull = "gpu_enc_h264_vaapi_full"
	gpuEncH264VAAPILP   = "gpu_enc_h264_vaapi_lp"
	gpuRCQVBRKey        = "gpu_rc_qvbr"
	gpuRCVBRKey         = "gpu_rc_vbr"
	gpuRCCBRKey         = "gpu_rc_cbr"
	gpuRCCQPKey         = "gpu_rc_cqp"
	gpuVPPScaleKey      = "gpu_vpp_scale"
	gpuVPPToneMapKey    = "gpu_vpp_tonemap"
	gpu4KSpeedKey       = "gpu_4k_speed"
	gpuEncBudgetKey     = "gpu_enc_budget"
)

const encodeFamilyH264VAAPI = "h264_vaapi"

// GPUCapabilities holds the verified hardware encode, VPP, and rate-control
// capabilities discovered by probing a render node at start-up.
type GPUCapabilities struct {
	EncodeFamily string
	Entrypoint   EncodeEntrypoint
	RateControl  []RateControlMode
	VPPScale     bool
	VPPToneMap   bool
}

// HasRateControl reports whether mode was verified during probing.
func (c GPUCapabilities) HasRateControl(mode RateControlMode) bool {
	return slices.Contains(c.RateControl, mode)
}

// SupportsBitrateControl reports whether the node verified a hardware encode
// entrypoint with bitrate-controlled rate control (QVBR, VBR, or CBR).
func (c GPUCapabilities) SupportsBitrateControl() bool {
	return c.EncodeFamily != "" && (c.HasRateControl(RateControlQVBR) || c.HasRateControl(RateControlVBR) || c.HasRateControl(RateControlCBR))
}

// IsCQPOnly reports whether hardware encode is available only in CQP mode,
// with no verified VBR or CBR bitrate control.
func (c GPUCapabilities) IsCQPOnly() bool {
	return c.EncodeFamily != "" && c.HasRateControl(RateControlCQP) && !c.SupportsBitrateControl()
}

// RateControlNames returns the verified rate-control modes as strings.
func (c GPUCapabilities) RateControlNames() []string {
	out := make([]string, 0, len(c.RateControl))
	for _, mode := range c.RateControl {
		out = append(out, string(mode))
	}
	return out
}

// VPPNames returns the verified VPP filters as strings.
func (c GPUCapabilities) VPPNames() []string {
	out := make([]string, 0, 2)
	if c.VPPScale {
		out = append(out, "scale_vaapi")
	}
	if c.VPPToneMap {
		out = append(out, "tonemap_vaapi")
	}
	return out
}

// DiagnosticNote returns an actionable operator message when hardware encode,
// bitrate control, or VPP capabilities are missing or restricted.
func (c GPUCapabilities) DiagnosticNote() string {
	var notes []string
	switch {
	case c.EncodeFamily == "":
		notes = append(notes, "no verified h264_vaapi encode entrypoint; decode-only and CPU encode")
	case c.IsCQPOnly():
		notes = append(notes, "h264_vaapi is CQP-only (no verified QVBR/VBR/CBR bitrate control; Intel HuC firmware may be missing or unloaded); ineligible for bitrate-capped hardware encode, eligible for decode and uncapped/CPU encode")
	case !c.SupportsBitrateControl():
		notes = append(notes, "h264_vaapi has no verified bitrate control; ineligible for bitrate-capped hardware encode")
	}
	if !c.VPPScale {
		notes = append(notes, "VPP scale_vaapi unavailable")
	}
	if !c.VPPToneMap {
		notes = append(notes, "VPP tonemap_vaapi unavailable")
	}
	return strings.Join(notes, "; ")
}

// ToFlags encodes verified capabilities as numeric flags for class_cores.
// Always returns a non-nil map so JSON marshaling produces "{}" instead of "null".
func (c GPUCapabilities) ToFlags() map[string]float64 {
	flags := make(map[string]float64)
	if c.EncodeFamily == encodeFamilyH264VAAPI {
		switch c.Entrypoint {
		case EntrypointEncSlice:
			flags[gpuEncH264VAAPIFull] = 1
		case EntrypointEncSliceLP:
			flags[gpuEncH264VAAPILP] = 1
		}
	}
	for _, mode := range c.RateControl {
		switch mode {
		case RateControlQVBR:
			flags[gpuRCQVBRKey] = 1
		case RateControlVBR:
			flags[gpuRCVBRKey] = 1
		case RateControlCBR:
			flags[gpuRCCBRKey] = 1
		case RateControlCQP:
			flags[gpuRCCQPKey] = 1
		}
	}
	if c.VPPScale {
		flags[gpuVPPScaleKey] = 1
	}
	if c.VPPToneMap {
		flags[gpuVPPToneMapKey] = 1
	}
	return flags
}

// gpuCapabilitiesFromClasses decodes verified GPU capability flags from
// transcode_nodes.class_cores. Old worker rows without gpu_* keys yield the
// zero value (decode-only / CPU encode).
func gpuCapabilitiesFromClasses(classes map[string]float64) GPUCapabilities {
	var caps GPUCapabilities
	switch {
	case classes[gpuEncH264VAAPIFull] > 0:
		caps.EncodeFamily = encodeFamilyH264VAAPI
		caps.Entrypoint = EntrypointEncSlice
	case classes[gpuEncH264VAAPILP] > 0:
		caps.EncodeFamily = encodeFamilyH264VAAPI
		caps.Entrypoint = EntrypointEncSliceLP
	}
	for _, mode := range []struct {
		key  string
		mode RateControlMode
	}{
		{gpuRCQVBRKey, RateControlQVBR},
		{gpuRCVBRKey, RateControlVBR},
		{gpuRCCBRKey, RateControlCBR},
		{gpuRCCQPKey, RateControlCQP},
	} {
		if classes[mode.key] > 0 {
			caps.RateControl = append(caps.RateControl, mode.mode)
		}
	}
	caps.VPPScale = classes[gpuVPPScaleKey] > 0
	caps.VPPToneMap = classes[gpuVPPToneMapKey] > 0
	return caps
}

func (g *GPUDecode) capabilityFlags() map[string]float64 {
	if g == nil || g.Device == "" {
		return map[string]float64{}
	}
	caps := g.encodeCapabilities()
	flags := caps.ToFlags()
	if caps.EncodeFamily != "" {
		g.mu.Lock()
		if g.rehearsed4KSpeed > 0 {
			flags[gpu4KSpeedKey] = g.rehearsed4KSpeed
		}
		if g.encodeBudget > 0 {
			flags[gpuEncBudgetKey] = float64(g.encodeBudget)
		}
		g.mu.Unlock()
	}
	return flags
}

func (w *Worker) gpuCapabilityFlags() map[string]float64 {
	if w.GPU == nil {
		return map[string]float64{}
	}
	return w.GPU.capabilityFlags()
}

func writeProbeSample(shape decodeProfile, dir string) (string, bool) {
	file := filepath.Join(dir, string(shape.name)+"."+shape.format)
	if _, err := os.Stat(file); err == nil {
		return file, true
	}
	sample, err := base64.StdEncoding.DecodeString(shape.sample)
	if err != nil {
		return "", false
	}
	if err := os.WriteFile(file, sample, 0o600); err != nil {
		return "", false
	}
	return file, true
}

// probeCapabilities probes hardware encode (h264_vaapi full EncSlice vs LP
// EncSliceLP), rate-control modes (QVBR, VBR, CBR, CQP), and VPP filters
// (scale_vaapi, tonemap_vaapi) on device using synthetic frames. It returns
// timedOut=true when ctx expired before probing completed.
func probeCapabilities(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device, dir string, log *slog.Logger) (GPUCapabilities, bool) {
	var caps GPUCapabilities
	timedOut := false
	h264Shape := profileShape(DecodeH264)
	h264File, h264OK := writeProbeSample(h264Shape, dir)
	if h264OK && ctx.Err() == nil {
		full := probeEncodeEntrypoint(ctx, command, device, h264Shape, h264File, EntrypointEncSlice)
		chosen := full
		// Fall back to probing LP only when full EncSlice did not verify
		// bitrate-controlled encode (VBR or CBR).
		if !chosen.SupportsBitrateControl() && ctx.Err() == nil {
			lp := probeEncodeEntrypoint(ctx, command, device, h264Shape, h264File, EntrypointEncSliceLP)
			if lp.SupportsBitrateControl() || (chosen.EncodeFamily == "" && lp.EncodeFamily != "") {
				chosen = lp
			}
		}
		caps.EncodeFamily = chosen.EncodeFamily
		caps.Entrypoint = chosen.Entrypoint
		caps.RateControl = chosen.RateControl
	}
	if h264OK && ctx.Err() == nil {
		caps.VPPScale = probeVPPScale(ctx, command, device, h264Shape, h264File)
	}
	if ctx.Err() == nil {
		// tonemap_vaapi requires mastering display metadata SEI on PQ input
		// frames; reuse a tiny synthetic HDR10 frame carrying it so capable
		// GPUs are not falsely marked tonemap_vaapi unavailable.
		if hevc10File, ok := writeProbeSample(toneMapProbeSample, dir); ok {
			caps.VPPToneMap = probeVPPToneMap(ctx, command, device, toneMapProbeSample, hevc10File)
		}
	}
	if ctx.Err() != nil {
		timedOut = true
		if log != nil {
			log.Warn("GPU capability probe timed out; advertising partial capabilities",
				"device", device,
				"encode", caps.EncodeFamily,
				"entrypoint", string(caps.Entrypoint),
				"rate_control", caps.RateControlNames(),
				"vpp", caps.VPPNames())
		}
	}
	return caps, timedOut
}

var (
	rcModeRe            = regexp.MustCompile(`(?i)rc mode:\s*([a-z]+)`)
	entrypointFatalList = []string{
		"no usable encoding entrypoint",
		"function not implemented",
		"failed to initialise vaapi",
		"failed to initialize vaapi",
		"no vaapi device",
		"device creation failed",
	}
)

func probeEncodeEntrypoint(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, file string, requested EncodeEntrypoint) GPUCapabilities {
	var result GPUCapabilities
	lowPower := "0"
	if requested == EntrypointEncSliceLP {
		lowPower = "1"
	}
	for _, rc := range []struct {
		mode RateControlMode
		arg  string
	}{
		{RateControlVBR, "VBR"},
		{RateControlQVBR, "QVBR"},
		{RateControlCBR, "CBR"},
		{RateControlCQP, "CQP"},
	} {
		if ctx.Err() != nil {
			break
		}
		actual, fatalEntrypoint, ok := probeEncodeMode(ctx, command, device, shape, file, requested, lowPower, rc.mode, rc.arg)
		if !ok {
			// Skip redundant RC probes only when the entrypoint itself is
			// absent; a mode-specific unimplemented error after another mode
			// succeeded must not abort probing the remaining modes.
			if fatalEntrypoint && result.EncodeFamily == "" {
				break
			}
			continue
		}
		if result.EncodeFamily == "" {
			result.EncodeFamily = encodeFamilyH264VAAPI
			result.Entrypoint = actual
		}
		if !slices.Contains(result.RateControl, rc.mode) {
			result.RateControl = append(result.RateControl, rc.mode)
		}
	}
	return result
}

func probeEncodeMode(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, file string, requested EncodeEntrypoint, lowPower string, mode RateControlMode, rcArg string) (entrypoint EncodeEntrypoint, fatalEntrypoint bool, ok bool) {
	args := []string{
		"-nostdin", "-v", "verbose",
		"-init_hw_device", "vaapi=va:" + device, "-filter_hw_device", "va",
		"-f", shape.format, "-i", file,
		"-vf", "format=nv12,hwupload",
		"-c:v", encodeFamilyH264VAAPI, "-low_power", lowPower, "-rc_mode", rcArg,
	}
	if mode == RateControlCQP {
		args = append(args, "-qp", "24")
	} else if mode == RateControlQVBR {
		args = append(args, "-global_quality", strconv.Itoa(vaapiQVBRQuality), "-b:v", "1M", "-maxrate", "1M", "-bufsize", "1M")
	} else {
		args = append(args, "-b:v", "1M", "-maxrate", "1M", "-bufsize", "2M")
	}
	args = append(args, "-frames:v", "1", "-f", "null", "-")
	out, err := command(ctx, "ffmpeg", args...).CombinedOutput()
	said := strings.ToLower(string(out))
	if err != nil {
		return EntrypointNone, hasMarker(said, entrypointFatalList), false
	}
	// Verify FFmpeg's reported rate-control mode and reject explicit CQP
	// fallbacks. Benign lines like "Driver does not support some wanted packed
	// headers" or "Driver does not support BLBRC." must never reject a healthy
	// bitrate-controlled encoder.
	if match := rcModeRe.FindStringSubmatch(said); len(match) == 2 {
		if !strings.EqualFold(match[1], rcArg) {
			return EntrypointNone, false, false
		}
	}
	if mode != RateControlCQP {
		unsupportedRC := "does not support " + strings.ToLower(rcArg) + " rc mode"
		if strings.Contains(said, "assuming cqp only") ||
			strings.Contains(said, unsupportedRC) ||
			strings.Contains(said, "falling back to cqp") ||
			strings.Contains(said, "using cqp") {
			return EntrypointNone, false, false
		}
	}
	switch {
	case strings.Contains(said, "vaentrypointencslicelp"):
		return EntrypointEncSliceLP, false, true
	case strings.Contains(said, "vaentrypointencslice"):
		return EntrypointEncSlice, false, true
	default:
		return requested, false, true
	}
}

func probeVPPScale(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, file string) bool {
	args := []string{
		"-nostdin", "-v", "error",
		"-init_hw_device", "vaapi=va:" + device, "-filter_hw_device", "va",
		"-f", shape.format, "-i", file,
		"-vf", "format=nv12,hwupload,scale_vaapi=w=128:h=128:format=nv12",
		"-frames:v", "1", "-f", "null", "-",
	}
	return command(ctx, "ffmpeg", args...).Run() == nil
}

// toneMapProbeSample is a synthetic 256x256 single-frame 10-bit HEVC PQ sample
// carrying static HDR10 mastering display and content light level SEI.
// FFmpeg's tonemap_vaapi rejects frames without mastering display metadata.
var toneMapProbeSample = decodeProfile{
	name:   "hevc10-tonemap",
	format: "hevc",
	sample: "AAAAAUABDAH//wIgAAADAJAAAAMAAAMAPJWUCQAAAAFCAQECIAAAAwCQAAADAAADADygCAgEBNllZUpMLwFqEiASCAAAAwAIAAADAMBAAAAAAUQBwHPBiQAAAU4BkAQD6AGQgAAAAU4BiRgzwobEHUwLuITQPoA9E0BCAJiWgAAAAwAygAAAASgBrHRBIVERDg2f/u9VpWDWjxIWDUy/IBY1MhCaGeQcGFAanACNgAAAAwJyAAAI+AAAFnA=",
}

func probeVPPToneMap(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, file string) bool {
	args := []string{
		"-nostdin", "-v", "error",
		"-init_hw_device", "vaapi=va:" + device, "-filter_hw_device", "va",
		"-f", shape.format, "-i", file,
		"-vf", "format=p010le,hwupload,tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709",
		"-frames:v", "1", "-f", "null", "-",
	}
	return command(ctx, "ffmpeg", args...).Run() == nil
}
