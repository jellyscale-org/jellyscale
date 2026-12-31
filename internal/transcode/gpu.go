package transcode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// defaultGPUCooldown is how long a decode profile stays disabled after a
// genuine GPU decode fault before becoming eligible again.
const (
	defaultGPUCooldown = 5 * time.Minute
	// DefaultGPUCooldown is how long a decode profile or slow GPU worker stays cooled down.
	DefaultGPUCooldown = defaultGPUCooldown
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

// decodeMaxErrors is ffmpeg's exit status when decode errors exceed its
// maximum error rate on a corrupt input stream.
const decodeMaxErrors = 69

// gpuInitFaultMarkers match ffmpeg stderr from device, driver, or hwaccel
// initialization failures that indicate the GPU path itself is broken rather
// than a corrupt input stream.
var gpuInitFaultMarkers = []string{
	"failed to initialise vaapi connection",
	"failed to initialize vaapi connection",
	"no vaapi device",
	"device creation failed",
	"failed to create specified hw device",
	"failed setup for format",
	"hwaccel initialisation returned error",
	"hwaccel initialization returned error",
	"libva error",
	"unknown libva error",
	"va display",
	"vacreatesurfaces",
	"vacreatecontext",
	"unknown hwaccel",
	"no support for codec",
	"/dev/dri/",
}

// gpuFaultMarkers match ffmpeg stderr from VAAPI device, driver, surface,
// hwaccel, or hwdownload failures. Matched case-insensitively on ffmpegExit.
var gpuFaultMarkers = []string{
	"vaapi",
	"libva error",
	"unknown libva error",
	"hwaccel",
	"hwdevice",
	"hwframe",
	"hwdownload",
	"hw_frames_ctx",
	"device creation failed",
	"failed to create specified hw device",
	"failed setup for format",
	"failed to transfer data",
	"hardware device",
	"hardware decode",
	"hardware accel",
	"hardware frame",
	"hardware surface",
	"failed to decode on the device",
	"end picture decode",
	"va display",
	"vabeginpicture",
	"varenderpicture",
	"vaendpicture",
	"vasyncsurface",
	"vacreatesurfaces",
	"vacreatecontext",
	"vaderiveimage",
	"vagetimage",
	"/dev/dri/",
}

// localFSFaults identify local scratch, filesystem, memory, or loader failures
// unrelated to the GPU device or driver.
var localFSFaults = []string{
	"no space left on device",
	"read-only file system",
	"disk quota exceeded",
	"too many open files",
	"cannot allocate memory",
	"resource temporarily unavailable",
	"error while loading shared libraries",
}

func isLocalFSFault(said string) bool {
	return hasMarker(said, localFSFaults)
}

func isCorruptInputSaid(said string) bool {
	if strings.Contains(said, "invalid data found when processing input") {
		return true
	}
	return strings.Contains(said, "decode error rate") && strings.Contains(said, "exceeds maximum")
}

func hasMarker(said string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(said, marker) {
			return true
		}
	}
	return false
}

func isStoreFailure(err error) bool {
	if IsStoreError(err) {
		return true
	}
	var upload *uploadError
	if errors.As(err, &upload) {
		return true
	}
	return errors.Is(err, store.ErrNotFound) ||
		errors.Is(err, store.ErrBadKey) ||
		errors.Is(err, store.ErrUnreachable) ||
		errors.Is(err, store.ErrTimeout) ||
		errors.Is(err, store.ErrRefused) ||
		errors.Is(err, store.ErrInterrupted) ||
		errors.Is(err, store.ErrChanged) ||
		errors.Is(err, store.ErrFailed)
}

func isNonGPUStop(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errInterrupted) ||
		errors.Is(err, errDraining) ||
		errors.Is(err, errHelperLeft) ||
		errors.Is(err, errLockLost) ||
		errors.Is(err, errWaiting)
}

// isGPUFaultCandidate reports whether err is a candidate GPU decode fault and
// whether it indicates a device/driver init failure (or non-input GPU stall)
// that should disable the profile immediately rather than waiting for the CPU
// retry to succeed.
func isGPUFaultCandidate(err error) (isFault, immediateDisable bool) {
	if err == nil || isNonGPUStop(err) || isStoreFailure(err) {
		return false, false
	}
	var pool *poolError
	if errors.As(err, &pool) {
		return false, false
	}
	if errors.Is(err, errEndedEarly) || errors.Is(err, errWrongIndex) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, false
	}
	var files *filesOwnError
	var workers *workerFault
	var start *exec.Error
	if errors.As(err, &files) || errors.As(err, &workers) || errors.As(err, &start) {
		return false, false
	}
	var stalled *stallFault
	if errors.As(err, &stalled) {
		if stalled.nonGPU {
			return false, false
		}
		return true, true
	}
	var exit ffmpegExit
	if !errors.As(err, &exit) {
		return false, false
	}
	if exitStatus(exit.err) == invalidData || strings.Contains(exit.said, notAFilm) {
		return false, false
	}
	said := strings.ToLower(exit.said)
	if isLocalFSFault(said) {
		return false, false
	}
	if hasMarker(said, gpuInitFaultMarkers) {
		return true, true
	}
	if exitStatus(exit.err) == decodeMaxErrors || isCorruptInputSaid(said) {
		return false, false
	}
	if hasMarker(said, gpuFaultMarkers) {
		return true, false
	}
	return false, false
}

// isGPUDecodeFault reports whether err is a genuine GPU decode/driver/device
// failure (or a non-input GPU stall) rather than a store, input/EOF,
// corrupt-film, local filesystem, or lifecycle/cancellation error.
func isGPUDecodeFault(err error) bool {
	ok, _ := isGPUFaultCandidate(err)
	return ok
}

func (w *Worker) disableGPUProfile(decode gpuDecode, log *slog.Logger) {
	if w.GPU == nil || !decode.on() {
		return
	}
	if w.GPU.disable(decode.profile) {
		log.Warn("GPU decode profile temporarily disabled after decode fault", "profile", decode.profile, "device", decode.device, "cooldown", w.GPU.cooldown())
	}
}

// retryCPU says whether a GPU job that failed should be run again on the CPU.
// Only genuine GPU decode faults trigger the single CPU fallback retry; init
// faults and GPU stalls disable the profile immediately for a bounded cooldown,
// while other runtime decode errors wait for the CPU retry to succeed before
// disabling so corrupt films cannot knock out a healthy GPU.
func (w *Worker) retryCPU(ctx context.Context, job claimed, decode gpuDecode, err error, log *slog.Logger) bool {
	if w.GPU == nil || !decode.on() || err == nil || ctx.Err() != nil {
		return false
	}
	isFault, immediate := isGPUFaultCandidate(err)
	if !isFault {
		return false
	}
	// Disabling is idempotent: a concurrent job that already started on the
	// profile still gets its own CPU retry after another job trips the cooldown.
	if immediate {
		w.disableGPUProfile(decode, log)
	}
	// The retry runs on the CPU, so what the worker holds, its busy gauge and
	// its capacity learner must switch back to the CPU price now, not at the
	// next registration: the GPU saving did not happen for this job.
	w.setLiveCost(job, gpuDecode{})
	log.Warn("GPU decode failed; retrying this job on the CPU", "profile", decode.profile, "device", decode.device, "error", err)
	return true
}

// retryGPUOnCPU runs runCPU when err is a genuine GPU decode fault. For
// immediate-disable faults (init failures and GPU stalls), it never calls
// disableGPUProfile again after runCPU succeeds so a long retry finishing past
// cooldown expiry cannot re-disable a recovered profile.
func (w *Worker) retryGPUOnCPU(ctx context.Context, job claimed, decode gpuDecode, err error, log *slog.Logger, runCPU func() error) error {
	_, immediate := isGPUFaultCandidate(err)
	if !w.retryCPU(ctx, job, decode, err, log) {
		return err
	}
	retryErr := runCPU()
	if retryErr == nil && !immediate {
		w.disableGPUProfile(decode, log)
	}
	return retryErr
}

// GPUDecode is what a worker found at start. The zero value is the CPU path.
// mu guards profile and encode/VPP cooldowns: a genuine GPU fault disables the
// affected capability for Cooldown (defaulting to defaultGPUCooldown) before it
// recovers.
type GPUDecode struct {
	Device                  string
	Profiles                map[DecodeProfile]bool
	Caps                    GPUCapabilities
	Cooldown                time.Duration
	Now                     func() time.Time
	Rehearse                func(ctx context.Context, device string, caps GPUCapabilities) (float64, error)
	mu                      sync.Mutex
	disabledUntil           map[DecodeProfile]time.Time
	encodeDisabledUntil     time.Time
	vppScaleDisabledUntil   time.Time
	vppToneMapDisabledUntil time.Time
	rehearsed4KSpeed        float64
	encodeBudget            int
}

func (g *GPUDecode) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GPUDecode) cooldown() time.Duration {
	if g.Cooldown > 0 {
		return g.Cooldown
	}
	return defaultGPUCooldown
}

// usableLocked reports whether profile was discovered and is not currently in
// cooldown at now. Caller must hold g.mu.
func (g *GPUDecode) usableLocked(profile DecodeProfile, now time.Time) bool {
	if !g.Profiles[profile] || g.Device == "" {
		return false
	}
	until, disabled := g.disabledUntil[profile]
	if !disabled {
		return true
	}
	if !now.Before(until) {
		delete(g.disabledUntil, profile)
		return true
	}
	return false
}

// gpuProfiles is the sorted list of profiles this worker can decode now, for
// its row. A worker that found no device publishes an empty list.
func (w *Worker) gpuProfiles() []string {
	if w.GPU == nil {
		return []string{}
	}
	return w.GPU.ProfileNames()
}

// liveGPUProfiles replaces this worker's row profiles and GPU capability flags
// with what is usable now, so a profile that failed since the last row refresh
// is not priced at the GPU rate in its own claim, even before the next refresh
// publishes it.
func (w *Worker) liveGPUProfiles(nodes []capNode) {
	flags := w.gpuCapabilityFlags()
	for index := range nodes {
		if nodes[index].ID == w.ID {
			nodes[index].GPU = w.gpuProfiles()
			classes := make(map[string]float64, len(nodes[index].Classes)+len(flags))
			for k, v := range nodes[index].Classes {
				if !strings.HasPrefix(k, gpuCapKeyPrefix) {
					classes[k] = v
				}
			}
			for k, v := range flags {
				classes[k] = v
			}
			nodes[index].Classes = classes
		}
	}
}

// ProfileNames is the sorted list of profiles currently usable (excluding any
// in cooldown), for a log, worker row, or metric.
func (g *GPUDecode) ProfileNames() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	names := make([]string, 0, len(g.Profiles))
	for profile := range g.Profiles {
		if g.usableLocked(profile, now) {
			names = append(names, string(profile))
		}
	}
	slices.Sort(names)
	return names
}

// decodeFor returns the GPU decode for a proved source profile, or the zero
// value when the worker never found it usable or it is currently in cooldown.
func (g *GPUDecode) decodeFor(profile DecodeProfile) gpuDecode {
	if profile == "" {
		return gpuDecode{}
	}
	g.mu.Lock()
	usable, device := g.usableLocked(profile, g.now()), g.Device
	g.mu.Unlock()
	if !usable || device == "" {
		return gpuDecode{}
	}
	return gpuDecode{device: device, profile: profile}
}

// disable records that a profile hit a genuine GPU decode fault, disabling it
// for a bounded cooldown before it automatically recovers. It reports whether
// this call transitioned the profile from usable to disabled.
func (g *GPUDecode) disable(profile DecodeProfile) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !g.usableLocked(profile, now) {
		return false
	}
	if g.disabledUntil == nil {
		g.disabledUntil = make(map[DecodeProfile]time.Time)
	}
	g.disabledUntil[profile] = now.Add(g.cooldown())
	return true
}

// encodeCapabilities returns the verified encode, rate-control, and VPP
// capabilities currently usable on this worker, omitting any temporarily
// disabled by a GPU fault cooldown.
func (g *GPUDecode) encodeCapabilities() GPUCapabilities {
	if g == nil || g.Device == "" {
		return GPUCapabilities{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	caps := g.Caps
	if !g.encodeDisabledUntil.IsZero() && now.Before(g.encodeDisabledUntil) {
		caps.EncodeFamily = ""
		caps.Entrypoint = EntrypointNone
		caps.RateControl = nil
	} else if !g.encodeDisabledUntil.IsZero() {
		g.encodeDisabledUntil = time.Time{}
	}
	if !g.vppScaleDisabledUntil.IsZero() && now.Before(g.vppScaleDisabledUntil) {
		caps.VPPScale = false
	} else if !g.vppScaleDisabledUntil.IsZero() {
		g.vppScaleDisabledUntil = time.Time{}
	}
	if !g.vppToneMapDisabledUntil.IsZero() && now.Before(g.vppToneMapDisabledUntil) {
		caps.VPPToneMap = false
	} else if !g.vppToneMapDisabledUntil.IsZero() {
		g.vppToneMapDisabledUntil = time.Time{}
	}
	return caps
}

func (g *GPUDecode) disableEncode() bool {
	if g == nil || g.Device == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if g.Caps.EncodeFamily == "" || (!g.encodeDisabledUntil.IsZero() && now.Before(g.encodeDisabledUntil)) {
		return false
	}
	g.encodeDisabledUntil = now.Add(g.cooldown())
	return true
}

func (g *GPUDecode) disableVPPScale() bool {
	if g == nil || g.Device == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !g.Caps.VPPScale || (!g.vppScaleDisabledUntil.IsZero() && now.Before(g.vppScaleDisabledUntil)) {
		return false
	}
	g.vppScaleDisabledUntil = now.Add(g.cooldown())
	return true
}

func (g *GPUDecode) disableVPPToneMap() bool {
	if g == nil || g.Device == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !g.Caps.VPPToneMap || (!g.vppToneMapDisabledUntil.IsZero() && now.Before(g.vppToneMapDisabledUntil)) {
		return false
	}
	g.vppToneMapDisabledUntil = now.Add(g.cooldown())
	return true
}

// gpuEncodeFaultMarkers match ffmpeg stderr from VAAPI encode, VPP, or
// hwupload failures.
var gpuEncodeFaultMarkers = []string{
	"h264_vaapi",
	"vaentrypoint",
	"no usable encoding",
	"failed to encode",
	"error encoding",
	"hwupload",
	"failed to upload",
	"tonemap_vaapi",
	"scale_vaapi",
}

// classifyGPUEncodeFault reports whether err on a GPU-encoded job is a genuine
// GPU fault (rather than corrupt input, store, or cancellation) and names the
// failing stage ("tonemap", "scale", "encode", "decode", or "").
func classifyGPUEncodeFault(err error, decodeOn bool) string {
	if err == nil || isNonGPUStop(err) || isStoreFailure(err) {
		return ""
	}
	var stalled *stallFault
	if errors.As(err, &stalled) {
		if stalled.nonGPU {
			return ""
		}
		return "encode"
	}
	var exit ffmpegExit
	if !errors.As(err, &exit) {
		return ""
	}
	if exitStatus(exit.err) == invalidData || strings.Contains(exit.said, notAFilm) {
		return ""
	}
	said := strings.ToLower(exit.said)
	if isLocalFSFault(said) {
		return ""
	}
	switch {
	case strings.Contains(said, "no mastering display"):
		// Missing source HDR metadata must not disable a healthy GPU VPP filter;
		// signal it separately so the job fails cleanly on this GPU spec hash
		// without touching copy_failures and Play/escalation fall back to CPU.
		return "no_mastering_display"
	case strings.Contains(said, "tonemap_vaapi"):
		return "tonemap"
	case strings.Contains(said, "scale_vaapi"):
		return "scale"
	case hasMarker(said, gpuEncodeFaultMarkers), hasMarker(said, gpuInitFaultMarkers):
		return "encode"
	case decodeOn && hasMarker(said, gpuFaultMarkers):
		if exitStatus(exit.err) == decodeMaxErrors || isCorruptInputSaid(said) {
			return ""
		}
		return "decode"
	}
	return ""
}

// disableGPUEncodeStage cools down the GPU capability matching stage and
// returns true when it transitioned from usable to disabled.
func (w *Worker) disableGPUEncodeStage(stage string, log *slog.Logger) {
	if w.GPU == nil {
		return
	}
	switch stage {
	case "tonemap":
		if w.GPU.disableVPPToneMap() {
			log.Warn("GPU VPP tone-map temporarily disabled after fault", "device", w.GPU.Device, "cooldown", w.GPU.cooldown())
		}
	case "scale":
		if w.GPU.disableVPPScale() {
			log.Warn("GPU VPP scale temporarily disabled after fault", "device", w.GPU.Device, "cooldown", w.GPU.cooldown())
		}
	case "encode":
		if w.GPU.disableEncode() {
			log.Warn("GPU H.264 encode temporarily disabled after fault", "device", w.GPU.Device, "cooldown", w.GPU.cooldown())
		}
	}
}

// retryGPUEncodeDecodeOnCPU retries a GPU-encoded job whose hardware decode
// failed using CPU decode and the same GPU encoder. It switches live cost and
// pure-GPU learning isolation back to hybrid CPU-decode pricing before runCPU
// starts so concurrent CPU capacity learning samples are voided during the retry.
func (w *Worker) retryGPUEncodeDecodeOnCPU(job claimed, decode gpuDecode, err error, log *slog.Logger, runCPU func() error) error {
	log.Warn("GPU decode failed on GPU-encoded job; retrying with CPU decode and the same GPU encoder", "profile", decode.profile, "device", decode.device, "error", err)
	w.setLiveCost(job, gpuDecode{})
	retryErr := runCPU()
	if retryErr == nil {
		w.disableGPUProfile(decode, log)
		return nil
	}
	switch encStage := classifyGPUEncodeFault(retryErr, false); encStage {
	case "no_mastering_display":
		return errors.New("tonemap_vaapi requires mastering display metadata missing from this source")
	case "tonemap", "scale", "encode":
		w.disableGPUEncodeStage(encStage, log)
		return &workerFault{err: retryErr}
	}
	return retryErr
}

// GPUProbe holds the seams of start-up discovery. Zero values read /dev/dri,
// open render nodes read-write, log to slog.Default, and bound the whole probe
// to a few seconds.
type GPUProbe struct {
	Dir     string
	Timeout time.Duration
	Command func(ctx context.Context, name string, args ...string) *exec.Cmd
	Open    func(path string) error
	Log     *slog.Logger
}

func openRenderNode(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM)
}

// gpuPermissionHint tells operators the portable ways to grant UID 1000
// read-write access to /dev/dri/renderD*.
const gpuPermissionHint = "check supplementalGroups, render group permissions, or device plugin"

type deniedNode struct {
	path string
	err  error
}

// DiscoverGPU finds a render node and the decode profiles that pass a real
// ffmpeg decode of their sample on it. It never fails: a worker with no usable
// device keeps the CPU path, and the deadline keeps registration quick.
func DiscoverGPU(ctx context.Context, probe GPUProbe) *GPUDecode {
	log := probe.Log
	if log == nil {
		log = slog.Default()
	}
	dir := probe.Dir
	if dir == "" {
		dir = "/dev/dri"
	}
	timeout := probe.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return &GPUDecode{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			log.Info("no GPU render device directory found; using the CPU path", "dir", dir)
		case isPermissionError(err):
			log.Warn("GPU render device directory permission denied; "+gpuPermissionHint+"; using the CPU path", "dir", dir, "error", err)
		default:
			log.Warn("reading GPU render device directory failed; using the CPU path", "dir", dir, "error", err)
		}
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
		log.Info("no GPU render device found; using the CPU path", "dir", dir)
		return &GPUDecode{}
	}
	openNode := probe.Open
	if openNode == nil {
		openNode = openRenderNode
	}
	command := probe.Command
	if command == nil {
		command = mediatool.Command
	}
	var scratch string
	defer func() {
		if scratch != "" {
			os.RemoveAll(scratch)
		}
	}()
	probed, openFailed := 0, 0
	var denied []deniedNode
	logDenied := func(cpuFallback bool) {
		msg := "GPU render device permission denied; " + gpuPermissionHint
		if cpuFallback {
			msg += "; using the CPU path"
		}
		for _, d := range denied {
			log.Warn(msg, "device", d.path, "error", d.err)
		}
		denied = nil
	}
	for _, node := range nodes {
		if bounded.Err() != nil {
			break
		}
		if err := openNode(node); err != nil {
			switch {
			case isPermissionError(err):
				denied = append(denied, deniedNode{path: node, err: err})
			case errors.Is(err, os.ErrNotExist):
				log.Info("GPU render device is not present", "device", node)
			default:
				openFailed++
				log.Warn("GPU render device could not be opened", "device", node, "error", err)
			}
			continue
		}
		if scratch == "" {
			scratch, err = os.MkdirTemp("", "jellyscale-gpu-probe-")
			if err != nil {
				if ctx.Err() == nil {
					logDenied(false)
					log.Warn("creating temporary folder for GPU probe failed; using the CPU path", "error", err)
				}
				return &GPUDecode{}
			}
		}
		probed++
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
			logDenied(false)
			// Give encode/RC/VPP capability probing its own bounded budget so
			// decode probing cannot silently truncate capability discovery.
			capCtx, capCancel := context.WithTimeout(ctx, timeout)
			caps, _ := probeCapabilities(capCtx, command, node, scratch, log)
			capCancel()
			return &GPUDecode{Device: node, Profiles: profiles, Caps: caps}
		}
	}
	if ctx.Err() == nil {
		switch {
		case probed == 0 && len(denied) > 0 && openFailed == 0 && bounded.Err() == nil:
			logDenied(true)
		case bounded.Err() != nil:
			logDenied(false)
			log.Warn("GPU render device probe timed out; using the CPU path", "dir", dir, "probed_devices", probed)
		case probed == 0 && openFailed > 0:
			logDenied(false)
			log.Warn("no usable GPU render device could be opened; using the CPU path", "dir", dir, "failed_devices", openFailed)
		case probed == 0:
			logDenied(false)
			log.Info("no GPU render device found; using the CPU path", "dir", dir)
		default:
			logDenied(false)
			log.Info("no usable GPU decode profile found; using the CPU path", "dir", dir, "probed_devices", probed)
		}
	}
	return &GPUDecode{}
}

// probeDecode writes one sample and asks ffmpeg to decode a frame from it on
// the device through the same hwdownload and format pair a job would use.
func probeDecode(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd, device string, shape decodeProfile, dir string) bool {
	file, ok := writeProbeSample(shape, dir)
	if !ok {
		return false
	}
	args := []string{"-nostdin", "-v", "error",
		"-hwaccel", "vaapi", "-hwaccel_device", device, "-hwaccel_output_format", "vaapi",
		"-f", shape.format, "-i", file,
		"-vf", shape.download, "-frames:v", "1", "-f", "null", "-"}
	return command(ctx, "ffmpeg", args...).Run() == nil
}
