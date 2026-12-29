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

// gpuForJob is the decode a job gets. Byte parity with the CPU path was measured
// both from a film's start and at three restart points on each of two films, so
// the position no longer changes the decode: a restart seeks on the device too.
func gpuForJob(gpu *GPUDecode, profile DecodeProfile, _ int) gpuDecode {
	if gpu == nil || profile == "" {
		return gpuDecode{}
	}
	return gpu.decodeFor(profile)
}

// DecodeProfile is one VAAPI decode path a worker can probe and use.
type DecodeProfile = playback.DecodeProfile

const (
	DecodeH264   = playback.DecodeH264
	DecodeHEVC   = playback.DecodeHEVC
	DecodeHEVC10 = playback.DecodeHEVC10
)

// decodeProfile is a profile's tiny sample and the frame format its decoded
// surfaces are brought back to. The samples are synthetic 256x256 single frames,
// not film content: start-up needs one decodable frame per profile, no more.
// 256x256 clears known hardware decoder minimums across Intel VAAPI (32x32),
// AMD VCN (64x64–128x128), NVIDIA NVDEC (144x144 HEVC, 128x128 VP9/AV1,
// 48x16–48x48 H.264), and nvidia-vaapi-driver's 176-row surface minimum.
type decodeProfile struct {
	name     DecodeProfile
	format   string // demuxer of the raw sample
	sample   string // base64 of the synthetic bitstream
	download string // filter that takes a decoded surface back to main memory
}

var decodeProfiles = []decodeProfile{
	{DecodeH264, "h264", "AAAAAWdkAAys2UEAhsBEAAADAAQAAAMACDxQplgAAAABaOvjyyLAAAABZYiEABX//vfJ78Cm69vetb+Tz0j8LLc+wio/blsTtO/xEbfZFkCEjyLnMQAAAwCGAIxBKs7e1DEJyoSB", "hwdownload,format=nv12,format=yuv420p"},
	{DecodeHEVC, "hevc", "AAAAAUABDAH//wFgAAADAJAAAAMAAAMAPLoCQAAAAAFCAQEBYAAAAwCQAAADAAADADygCAgEBZbqSTK8BaAgAAADACAAAAMAIQAAAAFEAcFytGJAAAABKAGvEyFig0DmaOP//RfPx/ZALViY7a74BDyl73K4BcAfJFyTAoQqQAtIhwAAAwAmoA==", "hwdownload,format=nv12,format=yuv420p"},
	{DecodeHEVC10, "hevc", "AAAAAUABDAH//wIgAAADAJAAAAMAAAMAPLoCQAAAAAFCAQECIAAAAwCQAAADAAADADygCAgEBNlupJMrwFoCAAADAAIAAAMAAhAAAAABRAHBcrRiQAAAASgBrxMhYoNA5mjj//0Xz8f2QC1YmO2u+AQ8pe9yuAXAHyRckwKEKkALSIcAAAMAJqA=", "hwdownload,format=p010le,format=yuv420p10le"},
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
// Any failure disables the profile, whatever its cause: the cause is not
// checked, and the profile comes back only on a worker restart. A job already
// stopped (a lost lease or a shutdown), or one whose helper was preempted, is
// not run a second time.
func (w *Worker) retryCPU(ctx context.Context, job claimed, decode gpuDecode, err error, log *slog.Logger) bool {
	if w.GPU == nil || !decode.on() || err == nil || ctx.Err() != nil || errors.Is(err, errHelperLeft) || errors.Is(err, errInterrupted) {
		return false
	}
	// Disabling is idempotent: a concurrent job that already started on the
	// profile still gets its own CPU retry after another job disables it.
	w.GPU.disable(decode.profile)
	// The retry runs on the CPU, so what the worker holds, its busy gauge and
	// its capacity learner must switch back to the CPU price now, not at the
	// next registration: the GPU saving did not happen for this job.
	w.setLiveCost(job, gpuDecode{})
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

// gpuProfiles is the sorted list of profiles this worker can decode now, for
// its row. A worker that found no device publishes an empty list.
func (w *Worker) gpuProfiles() []string {
	if w.GPU == nil {
		return []string{}
	}
	return w.GPU.ProfileNames()
}

// liveGPUProfiles replaces this worker's row profiles with what is usable now,
// so a profile that failed since the last row refresh is not priced at the GPU
// rate in its own claim, even before the next refresh publishes it.
func (w *Worker) liveGPUProfiles(nodes []capNode) {
	for index := range nodes {
		if nodes[index].ID == w.ID {
			nodes[index].GPU = w.gpuProfiles()
		}
	}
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

// decodeFor returns the GPU decode for a proved source profile, or the zero
// value when the worker never found it usable.
func (g *GPUDecode) decodeFor(profile DecodeProfile) gpuDecode {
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
