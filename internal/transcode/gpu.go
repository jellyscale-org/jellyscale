package transcode

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
)

// sourceDepth is the picture's bit depth as it was read, or 8 when the film
// does not say, which is the only shape the probe samples cover.
func sourceDepth(film playback.Source, codec string) int {
	for _, stream := range film.Streams {
		if stream.Codec == codec {
			if stream.BitDepth >= 10 {
				return 10
			}
			return 8
		}
	}
	return 8
}

// DecodeProfile is one VAAPI decode path a worker can probe and use.
type DecodeProfile string

const (
	DecodeH264   DecodeProfile = "h264"
	DecodeHEVC   DecodeProfile = "hevc"
	DecodeHEVC10 DecodeProfile = "hevc10"
)

// decodeProfile is a profile's tiny sample and the frame format its decoded
// surfaces are brought back to. The samples are synthetic 32x32 single frames,
// not film content: start-up needs one decodable frame per profile, no more.
type decodeProfile struct {
	name     DecodeProfile
	format   string // demuxer of the raw sample
	sample   string // base64 of the synthetic bitstream
	download string // filter that takes a decoded surface back to main memory
}

var decodeProfiles = []decodeProfile{
	{DecodeH264, "h264", "AAAAAWdkAAqs2UlsBEAAAAMAQAAADIPEiWWAAAAAAWjr48siwAAAAWWIhAAr//72c3wlcljS6Hz5", "hwdownload,format=nv12,format=yuv420p"},
	{DecodeHEVC, "hevc", "AAAAAUABDAH//wFgAAADAJAAAAMAAAMAHpWYCQAAAAFCAQEBYAAAAwCQAAADAAADAB6gQghZZWa5MrwFoCAAAAMAIAAAAwMhAAAAAUQBwXPQiQAAASgBrx2A7iOPwmA=", "hwdownload,format=nv12,format=yuv420p"},
	{DecodeHEVC10, "hevc", "AAAAAUABDAH//wIgAAADAJAAAAMAAAMAHpWYCQAAAAFCAQECIAAAAwCQAAADAAADAB6gQghNllZrkyvAWgIAAAMAAgAAAwAyEAAAAAFEAcFz0IkAAAEoAa8dgO4jj8Jg", "hwdownload,format=p010le,format=yuv420p10le"},
}

func profileShape(profile DecodeProfile) decodeProfile {
	for _, shape := range decodeProfiles {
		if shape.name == profile {
			return shape
		}
	}
	return decodeProfile{}
}

// gpuDecode is the decode one job is given. Its zero value is the CPU path.
type gpuDecode struct {
	device  string
	profile DecodeProfile
}

func (d gpuDecode) on() bool { return d.device != "" && d.profile != "" }

// input is the per-input ffmpeg option that decodes on the device.
func (d gpuDecode) input() []string {
	if !d.on() {
		return nil
	}
	return []string{"-hwaccel", "vaapi", "-hwaccel_device", d.device, "-hwaccel_output_format", "vaapi"}
}

// filters is the prefix of the picture chain that downloads and converts the
// frames, with the comma that joins it to what follows.
func (d gpuDecode) filters() string {
	if !d.on() {
		return ""
	}
	return profileShape(d.profile).download + ","
}

// retryCPU says whether a GPU job that failed should be run again on the CPU.
// The profile is disabled on the first such failure, so neither this job again
// nor any later one uses it before a restart. A job already stopped (a lost
// lease or a shutdown) is not run a second time.
func (w *Worker) retryCPU(ctx context.Context, decode gpuDecode, err error, log *slog.Logger) bool {
	var exited ffmpegExit
	if w.GPU == nil || !decode.on() || !errors.As(err, &exited) || ctx.Err() != nil {
		return false
	}
	if !w.GPU.disable(decode.profile) {
		return false
	}
	log.Warn("GPU decode failed; retrying this job on the CPU", "profile", decode.profile, "device", decode.device, "error", err)
	return true
}

// GPUDecode is what a worker found at start. The zero value is the CPU path.
// mu guards the profiles: a runtime failure disables one for the process's life.
type GPUDecode struct {
	Device   string
	Profiles map[DecodeProfile]bool
	mu       sync.Mutex
}

// ProfileNames is the sorted list of profiles still usable, for a log or a metric.
func (g *GPUDecode) ProfileNames() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	names := make([]string, 0, len(g.Profiles))
	for profile := range g.Profiles {
		names = append(names, string(profile))
	}
	slices.Sort(names)
	return names
}

// decodeFor returns the GPU decode for a source codec and bit depth, or the
// zero value when either the codec, its depth or a usable profile is missing.
func (g *GPUDecode) decodeFor(codec string, bitDepth int) gpuDecode {
	var profile DecodeProfile
	switch codec {
	case "h264":
		if bitDepth <= 8 {
			profile = DecodeH264
		}
	case "hevc":
		if bitDepth >= 10 {
			profile = DecodeHEVC10
		} else {
			profile = DecodeHEVC
		}
	}
	if profile == "" {
		return gpuDecode{}
	}
	g.mu.Lock()
	usable, device := g.Profiles[profile], g.Device
	g.mu.Unlock()
	if !usable || device == "" {
		return gpuDecode{}
	}
	return gpuDecode{device: device, profile: profile}
}

// disable records that a profile failed on this worker, so no later job uses
// it before a restart. It reports whether this was the failure that disabled it.
func (g *GPUDecode) disable(profile DecodeProfile) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.Profiles[profile] {
		return false
	}
	delete(g.Profiles, profile)
	return true
}

// GPUProbe holds the seams of start-up discovery. Zero values read /dev/dri and
// bound the whole probe to a few seconds.
type GPUProbe struct {
	Dir     string
	Timeout time.Duration
	Command func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// DiscoverGPU finds a render node and the decode profiles that pass a real
// ffmpeg decode of their sample on it. It never fails: a worker with no usable
// device keeps the CPU path, and the deadline keeps registration quick.
func DiscoverGPU(ctx context.Context, probe GPUProbe) *GPUDecode {
	dir := probe.Dir
	if dir == "" {
		dir = "/dev/dri"
	}
	timeout := probe.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return &GPUDecode{}
	}
	var nodes []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "renderD") {
			nodes = append(nodes, filepath.Join(dir, entry.Name()))
		}
	}
	slices.Sort(nodes)
	if len(nodes) == 0 {
		return &GPUDecode{}
	}
	command := probe.Command
	if command == nil {
		command = mediatool.Command
	}
	scratch, err := os.MkdirTemp("", "jellyscale-gpu-probe-")
	if err != nil {
		return &GPUDecode{}
	}
	defer os.RemoveAll(scratch)
	for _, node := range nodes {
		profiles := make(map[DecodeProfile]bool)
		for _, shape := range decodeProfiles {
			if bounded.Err() != nil {
				break
			}
			if probeDecode(bounded, command, node, shape, scratch) {
				profiles[shape.name] = true
			}
		}
		if len(profiles) > 0 {
			return &GPUDecode{Device: node, Profiles: profiles}
		}
		if bounded.Err() != nil {
			break
		}
	}
	return &GPUDecode{}
}

// probeDecode writes one sample and asks ffmpeg to decode a frame from it on
// the device through the same hwdownload and format pair a job would use.
func probeDecode(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, dir string) bool {
	sample, err := base64.StdEncoding.DecodeString(shape.sample)
	if err != nil {
		return false
	}
	file := filepath.Join(dir, string(shape.name)+"."+shape.format)
	if err := os.WriteFile(file, sample, 0o600); err != nil {
		return false
	}
	args := []string{"-nostdin", "-v", "error",
		"-hwaccel", "vaapi", "-hwaccel_device", device, "-hwaccel_output_format", "vaapi",
		"-f", shape.format, "-i", file,
		"-vf", shape.download, "-frames:v", "1", "-f", "null", "-"}
	return command(ctx, "ffmpeg", args...).Run() == nil
}
