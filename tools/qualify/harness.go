package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

const (
	segmentSeconds      = 4
	segmentAlignTolSec  = 0.10
	spliceDriftTolMs    = 1.0
	hlsOutputTSOffset   = 100
	hlsSegmentOptions   = "use_editlist=0:avoid_negative_ts=disabled:movflags=+frag_discont"
	toneMapSoftwareTail = ",tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv:p=bt709"
)

func transferOrPQ(transfer string) string {
	if transfer == "arib-std-b67" {
		return "arib-std-b67"
	}
	return "smpte2084"
}

func softwareToneMapFilter(transfer string) string {
	return "zscale=t=linear:primariesin=bt2020:transferin=" + transferOrPQ(transfer) + ":matrixin=bt2020nc:rangein=tv:npl=100" + toneMapSoftwareTail
}

// Config controls one hardware-vs-CPU qualification run.
type Config struct {
	Device        string
	Clip          string
	SyntheticHDR  bool
	DurationSec   int
	Width         int
	Height        int
	BitrateCap    int64
	TargetBitrate int64
	RCMode        string
	LowPower      bool
	QP            int
	GlobalQuality int
	BFrames       int
	GPUToneMap    bool
	SkipCPU       bool
	SkipVAAPI     bool
	SpliceSegment int
	ScratchDir    string
	KeepScratch   bool
	FFmpeg        string
	FFprobe       string
}

// ClipInfo describes the source clip fed to both pipelines.
type ClipInfo struct {
	Path        string  `json:"path"`
	Synthetic   bool    `json:"synthetic"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	FPS         float64 `json:"fps"`
	DurationSec float64 `json:"durationSec"`
	HDR         bool    `json:"hdr"`
	Transfer    string  `json:"transfer,omitempty"`
}

// SegmentMetric records one HLS fMP4 segment's measured duration and bitrate.
type SegmentMetric struct {
	Index       int     `json:"index"`
	DurationSec float64 `json:"durationSec"`
	Bytes       int64   `json:"bytes"`
	BitrateBps  int64   `json:"bitrateBps"`
	FirstPTS    float64 `json:"firstPts,omitempty"`
}

// PipelineResult captures performance, compliance, splice, and quality metrics
// for one encoder pipeline.
type PipelineResult struct {
	Name                  string          `json:"name"`
	EncodeSpeedX          float64         `json:"encodeSpeedX"`
	EncodeFPS             float64         `json:"encodeFps"`
	CPUSecPerFilmSec      float64         `json:"cpuSecPerFilmSec"`
	FilmDurationSec       float64         `json:"filmDurationSec"`
	WallDurationSec       float64         `json:"wallDurationSec"`
	AvgBitrateBps         int64           `json:"avgBitrateBps"`
	PeakSegmentBitrateBps int64           `json:"peakSegmentBitrateBps"`
	BitrateCapBps         int64           `json:"bitrateCapBps"`
	ViewerCapBps          int64           `json:"viewerCapBps"`
	CapHoldsAvg           bool            `json:"capHoldsAvg"`
	CapHoldsPeak          bool            `json:"capHoldsPeak"`
	Segments              []SegmentMetric `json:"segments"`
	SegmentAlignmentOK    bool            `json:"segmentAlignmentOk"`
	MaxSegmentDriftSec    float64         `json:"maxSegmentDriftSec"`
	ReorderFrames         int             `json:"reorderFrames"`
	InitSHA256            string          `json:"initSha256"`
	RestartInitSHA256     string          `json:"restartInitSha256"`
	InitParity            bool            `json:"initParity"`
	SplicePTSDriftMs      float64         `json:"splicePtsDriftMs"`
	SpliceOK              bool            `json:"spliceOk"`
	HasVMAF               bool            `json:"hasVmaf"`
	VMAFMean              float64         `json:"vmafMean,omitempty"`
	VMAFP05               float64         `json:"vmafP05,omitempty"`
	SSIM                  float64         `json:"ssim,omitempty"`
	PSNR                  float64         `json:"psnr,omitempty"`
	PSNRInfinite          bool            `json:"psnrInfinite,omitempty"`
	MeanLuma              float64         `json:"meanLuma,omitempty"`
	QualityError          string          `json:"qualityError,omitempty"`
	Error                 string          `json:"error,omitempty"`
}

// DeviceCapabilities summarizes the render node probed before running VAAPI.
type DeviceCapabilities struct {
	Device      string   `json:"device"`
	Decode      []string `json:"decode"`
	Encode      string   `json:"encode,omitempty"`
	Entrypoint  string   `json:"entrypoint,omitempty"`
	RateControl []string `json:"rateControl,omitempty"`
	VPP         []string `json:"vpp,omitempty"`
	Note        string   `json:"note,omitempty"`
}

// Report is the complete structured output of one qualification run.
type Report struct {
	Timestamp     time.Time           `json:"timestamp"`
	Clip          ClipInfo            `json:"clip"`
	Device        *DeviceCapabilities `json:"device,omitempty"`
	TargetW       int                 `json:"targetWidth"`
	TargetH       int                 `json:"targetHeight"`
	BitrateCap    int64               `json:"bitrateCapBps"`
	TargetBitrate int64               `json:"targetBitrateBps,omitempty"`
	ViewerCap     int64               `json:"viewerCapBps"`
	RCMode        string              `json:"rcMode"`
	GlobalQuality int                 `json:"globalQuality,omitempty"`
	LowPower      bool                `json:"lowPower"`
	GPUToneMap    bool                `json:"gpuToneMap"`
	Pipelines     []PipelineResult    `json:"pipelines"`
}

// Run executes the qualification harness and returns the structured Report.
func Run(ctx context.Context, cfg Config) (Report, error) {
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.FFprobe == "" {
		cfg.FFprobe = "ffprobe"
	}
	if cfg.DurationSec <= 0 {
		cfg.DurationSec = 12
	}
	if cfg.DurationSec < segmentSeconds*2 {
		return Report{}, fmt.Errorf("duration must be at least %ds for restart splice verification", segmentSeconds*2)
	}
	if cfg.SpliceSegment < 1 {
		cfg.SpliceSegment = 1
	}
	if cfg.BFrames < 0 {
		cfg.BFrames = 0
	}
	cfg.RCMode = strings.ToUpper(strings.TrimSpace(cfg.RCMode))
	if cfg.RCMode == "" {
		cfg.RCMode = "VBR"
	}
	switch cfg.RCMode {
	case "VBR", "CBR", "CQP", "ICQ", "QVBR":
	default:
		return Report{}, fmt.Errorf("unsupported rc-mode %q (want VBR, CBR, CQP, ICQ, or QVBR)", cfg.RCMode)
	}
	if cfg.QP <= 0 {
		cfg.QP = 24
	}
	if cfg.GlobalQuality <= 0 {
		cfg.GlobalQuality = 24
	}

	scratchBase := cfg.ScratchDir
	if scratchBase != "" {
		if err := os.MkdirAll(scratchBase, 0o755); err != nil {
			return Report{}, err
		}
	}
	scratch, err := os.MkdirTemp(scratchBase, "jellyscale-qualify-")
	if err != nil {
		return Report{}, err
	}
	if !cfg.KeepScratch {
		defer os.RemoveAll(scratch)
	}

	clipPath := cfg.Clip
	synthetic := false
	if clipPath == "" {
		synthetic = true
		clipPath = filepath.Join(scratch, "source.mkv")
		if err := generateClip(ctx, cfg, clipPath); err != nil {
			return Report{}, fmt.Errorf("generate synthetic clip: %w", err)
		}
	}
	clip, err := probeClip(ctx, cfg.FFprobe, clipPath)
	if err != nil {
		return Report{}, fmt.Errorf("probe clip: %w", err)
	}
	clip.Synthetic = synthetic

	targetW, targetH := targetSize(clip.Width, clip.Height, cfg.Width, cfg.Height)
	bitrateCap := cfg.BitrateCap
	if bitrateCap <= 0 {
		bitrateCap = int64(targetW) * int64(targetH) * playback.SDRBitsPerPixel
	}
	viewerCap := viewerCapForCeiling(bitrateCap)
	targetBitrate := cfg.TargetBitrate
	if targetBitrate <= 0 || targetBitrate > bitrateCap {
		targetBitrate = bitrateCap
	}
	globalQuality := 0
	if cfg.RCMode == "ICQ" || cfg.RCMode == "QVBR" {
		globalQuality = cfg.GlobalQuality
	}

	report := Report{
		Timestamp:     time.Now().UTC(),
		Clip:          clip,
		TargetW:       targetW,
		TargetH:       targetH,
		BitrateCap:    bitrateCap,
		TargetBitrate: targetBitrate,
		ViewerCap:     viewerCap,
		RCMode:        cfg.RCMode,
		GlobalQuality: globalQuality,
		LowPower:      cfg.LowPower,
		GPUToneMap:    cfg.GPUToneMap,
	}

	hasVMAF := detectLibVMAF(ctx, cfg.FFmpeg)
	refDir := filepath.Join(scratch, "ref")
	refY4M, refErr := buildReferenceFrames(ctx, cfg, clip, targetW, targetH, refDir)
	if refErr != nil {
		return Report{}, fmt.Errorf("build reference frames: %w", refErr)
	}

	if !cfg.SkipCPU {
		res := runEncodePipeline(ctx, cfg, clip, targetW, targetH, bitrateCap, "cpu-libx264", "", false, refY4M, hasVMAF, filepath.Join(scratch, "cpu"))
		report.Pipelines = append(report.Pipelines, res)
	}

	if !cfg.SkipVAAPI {
		device := cfg.Device
		var devCaps *DeviceCapabilities
		probeDir := ""
		if device != "" {
			if symDir, err := os.MkdirTemp(scratch, "device-probe-"); err == nil {
				base := filepath.Base(device)
				if !strings.HasPrefix(base, "renderD") {
					base = "renderD0"
				}
				if err := os.Symlink(device, filepath.Join(symDir, base)); err == nil {
					probeDir = symDir
				}
			}
		}
		if device == "" || probeDir != "" {
			gpu := transcode.DiscoverGPU(ctx, transcode.GPUProbe{Dir: probeDir})
			if device == "" {
				device = gpu.Device
			}
			if gpu.Device != "" {
				devCaps = &DeviceCapabilities{
					Device:      device,
					Decode:      gpu.ProfileNames(),
					Encode:      gpu.Caps.EncodeFamily,
					Entrypoint:  string(gpu.Caps.Entrypoint),
					RateControl: gpu.Caps.RateControlNames(),
					VPP:         gpu.Caps.VPPNames(),
					Note:        gpu.Caps.DiagnosticNote(),
				}
			}
		}
		report.Device = devCaps
		if device == "" {
			report.Pipelines = append(report.Pipelines, PipelineResult{
				Name:          "vaapi-h264",
				BitrateCapBps: bitrateCap,
				ViewerCapBps:  viewerCap,
				Error:         "no usable VAAPI render device discovered",
			})
		} else {
			res := runEncodePipeline(ctx, cfg, clip, targetW, targetH, bitrateCap, "vaapi-h264", device, true, refY4M, hasVMAF, filepath.Join(scratch, "vaapi"))
			report.Pipelines = append(report.Pipelines, res)
		}
	}

	return report, nil
}

func targetSize(srcW, srcH, maxW, maxH int) (int, int) {
	if maxW <= 0 {
		maxW = 1920
	}
	if maxH <= 0 {
		maxH = 1080
	}
	w, h := srcW, srcH
	if w > maxW || h > maxH {
		scale := min(float64(maxW)/float64(srcW), float64(maxH)/float64(srcH))
		w = int(math.Floor(float64(srcW) * scale))
		h = int(math.Floor(float64(srcH) * scale))
	}
	w &^= 1
	h &^= 1
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	return w, h
}

func generateClip(ctx context.Context, cfg Config, outPath string) error {
	srcSize := "1920x1080"
	args := []string{"-nostdin", "-v", "error", "-y"}
	if cfg.SyntheticHDR {
		srcSize = "3840x2160"
		args = append(args,
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=24:duration=%d", srcSize, cfg.DurationSec),
			"-vf", "format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
			"-c:v", "libx265", "-preset", "ultrafast", "-crf", "22",
			"-x265-params", "log-level=error:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,50):max-cll=1000,400",
			"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc",
			outPath,
		)
	} else {
		args = append(args,
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=24:duration=%d", srcSize, cfg.DurationSec),
			"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-crf", "18",
			"-pix_fmt", "yuv420p",
			outPath,
		)
	}
	cmd := exec.CommandContext(ctx, cfg.FFmpeg, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func probeClip(ctx context.Context, ffprobe, path string) (ClipInfo, error) {
	args := []string{
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,r_frame_rate,color_transfer",
		"-show_entries", "format=duration",
		"-of", "json",
		path,
	}
	cmd := exec.CommandContext(ctx, ffprobe, args...)
	out, err := cmd.Output()
	if err != nil {
		return ClipInfo{}, err
	}
	var parsed struct {
		Streams []struct {
			Width         int    `json:"width"`
			Height        int    `json:"height"`
			RFrameRate    string `json:"r_frame_rate"`
			ColorTransfer string `json:"color_transfer"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return ClipInfo{}, err
	}
	if len(parsed.Streams) == 0 {
		return ClipInfo{}, errors.New("no video stream found in clip")
	}
	st := parsed.Streams[0]
	dur, _ := strconv.ParseFloat(parsed.Format.Duration, 64)
	fps := parseRational(st.RFrameRate)
	hdr := st.ColorTransfer == "smpte2084" || st.ColorTransfer == "arib-std-b67"
	return ClipInfo{
		Path:        path,
		Width:       st.Width,
		Height:      st.Height,
		FPS:         fps,
		DurationSec: dur,
		HDR:         hdr,
		Transfer:    st.ColorTransfer,
	}, nil
}

func parseRational(s string) float64 {
	numStr, denStr, ok := strings.Cut(s, "/")
	if !ok {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	num, err1 := strconv.ParseFloat(numStr, 64)
	den, err2 := strconv.ParseFloat(denStr, 64)
	if err1 != nil || err2 != nil || den == 0 {
		return 0
	}
	return num / den
}

func buildReferenceFrames(ctx context.Context, cfg Config, clip ClipInfo, targetW, targetH int, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	outPath := filepath.Join(dir, "ref.y4m")
	vf := fmt.Sprintf("scale=%d:%d:flags=bicubic,setsar=1", targetW, targetH)
	if clip.HDR {
		vf += "," + softwareToneMapFilter(clip.Transfer)
	}
	vf += ",format=yuv420p"
	cmd := exec.CommandContext(ctx, cfg.FFmpeg,
		"-nostdin", "-v", "error", "-y",
		"-i", clip.Path,
		"-map", "0:v:0", "-an",
		"-vf", vf,
		"-f", "yuv4mpegpipe",
		outPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return outPath, nil
}

func buildCPUArgs(clip ClipInfo, targetW, targetH int, bitrateCap int64, bframes int, startSec float64, startNum int, outDir string) []string {
	args := []string{"-nostdin", "-v", "error", "-y"}
	if startSec > 0 {
		args = append(args, "-copyts", "-ss", fmt.Sprintf("%.6f", startSec))
	}
	args = append(args, "-i", clip.Path, "-map", "0:v:0", "-an")
	vf := fmt.Sprintf("scale=%d:%d:flags=bicubic,setsar=1", targetW, targetH)
	if clip.HDR {
		vf += "," + softwareToneMapFilter(clip.Transfer)
	}
	vf += ",format=yuv420p"
	args = append(args, "-vf", vf)
	args = append(args,
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-level", "51",
		"-crf", "23",
		"-maxrate", strconv.FormatInt(bitrateCap, 10),
		"-bufsize", strconv.FormatInt(bitrateCap*2, 10),
		"-x264-params", fmt.Sprintf("bframes=%d:b-adapt=0:open-gop=0:scenecut=0", bframes),
		"-forced-idr", "1",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSeconds),
	)
	return append(args, hlsOutputArgs(startNum, outDir)...)
}

func buildVAAPIArgs(cfg Config, clip ClipInfo, device string, targetW, targetH int, bitrateCap int64, startSec float64, startNum int, outDir string) []string {
	args := []string{
		"-nostdin", "-v", "error", "-y",
		"-init_hw_device", "vaapi=va:" + device,
		"-filter_hw_device", "va",
	}
	if startSec > 0 {
		args = append(args, "-copyts", "-ss", fmt.Sprintf("%.6f", startSec))
	}
	args = append(args, "-i", clip.Path, "-map", "0:v:0", "-an")

	var vf string
	switch {
	case clip.HDR && cfg.GPUToneMap:
		vf = fmt.Sprintf("format=p010le,setparams=color_primaries=bt2020:color_trc=%s:colorspace=bt2020nc,hwupload,tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,scale_vaapi=w=%d:h=%d:format=nv12,setsar=1", transferOrPQ(clip.Transfer), targetW, targetH)
	case clip.HDR:
		vf = fmt.Sprintf("scale=%d:%d:flags=bicubic,setsar=1,%s,format=nv12,hwupload", targetW, targetH, softwareToneMapFilter(clip.Transfer))
	default:
		vf = fmt.Sprintf("format=nv12,hwupload,scale_vaapi=w=%d:h=%d:format=nv12,setsar=1", targetW, targetH)
	}
	args = append(args, "-vf", vf)

	lowPower := "0"
	if cfg.LowPower {
		lowPower = "1"
	}
	args = append(args,
		"-c:v", "h264_vaapi",
		"-low_power", lowPower,
		"-profile:v", "high",
		"-bf", strconv.Itoa(cfg.BFrames),
		"-idr_interval", "0",
		"-rc_mode", cfg.RCMode,
	)
	targetBitrate := cfg.TargetBitrate
	if targetBitrate <= 0 || targetBitrate > bitrateCap {
		targetBitrate = bitrateCap
	}
	globalQuality := cfg.GlobalQuality
	if globalQuality <= 0 {
		globalQuality = 24
	}
	switch cfg.RCMode {
	case "CQP":
		args = append(args, "-qp", strconv.Itoa(cfg.QP))
	case "ICQ":
		args = append(args, "-global_quality", strconv.Itoa(globalQuality))
	case "QVBR":
		args = append(args,
			"-global_quality", strconv.Itoa(globalQuality),
			"-b:v", strconv.FormatInt(targetBitrate, 10),
			"-maxrate", strconv.FormatInt(bitrateCap, 10),
			"-bufsize", strconv.FormatInt(bitrateCap*2, 10),
		)
	default:
		args = append(args,
			"-b:v", strconv.FormatInt(targetBitrate, 10),
			"-maxrate", strconv.FormatInt(bitrateCap, 10),
			"-bufsize", strconv.FormatInt(bitrateCap*2, 10),
		)
	}
	args = append(args, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSeconds))
	return append(args, hlsOutputArgs(startNum, outDir)...)
}

func hlsOutputArgs(startNum int, outDir string) []string {
	return []string{
		"-output_ts_offset", strconv.Itoa(hlsOutputTSOffset),
		"-f", "hls",
		"-hls_time", strconv.Itoa(segmentSeconds),
		"-hls_list_size", "0",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(outDir, "seg_%d.m4s"),
		"-hls_segment_options", hlsSegmentOptions,
		"-start_number", strconv.Itoa(startNum),
		filepath.Join(outDir, "index.m3u8"),
	}
}

func runEncodePipeline(ctx context.Context, cfg Config, clip ClipInfo, targetW, targetH int, bitrateCap int64, name, device string, vaapi bool, refY4M string, hasVMAF bool, dir string) PipelineResult {
	viewerCap := viewerCapForCeiling(bitrateCap)
	res := PipelineResult{
		Name:            name,
		BitrateCapBps:   bitrateCap,
		ViewerCapBps:    viewerCap,
		FilmDurationSec: clip.DurationSec,
		HasVMAF:         hasVMAF,
	}
	fullDir := filepath.Join(dir, "full")
	restartDir := filepath.Join(dir, "restart")
	if err := os.MkdirAll(fullDir, 0o755); err != nil {
		res.Error = err.Error()
		return res
	}
	if err := os.MkdirAll(restartDir, 0o755); err != nil {
		res.Error = err.Error()
		return res
	}

	var args []string
	if vaapi {
		args = buildVAAPIArgs(cfg, clip, device, targetW, targetH, bitrateCap, 0, 0, fullDir)
	} else {
		args = buildCPUArgs(clip, targetW, targetH, bitrateCap, cfg.BFrames, 0, 0, fullDir)
	}

	began := time.Now()
	cmd := exec.CommandContext(ctx, cfg.FFmpeg, args...)
	out, err := cmd.CombinedOutput()
	wall := time.Since(began)
	if err != nil {
		res.Error = fmt.Sprintf("encode failed: %v: %s", err, strings.TrimSpace(string(out)))
		return res
	}
	res.WallDurationSec = wall.Seconds()
	if wall > 0 && clip.DurationSec > 0 {
		res.EncodeSpeedX = clip.DurationSec / wall.Seconds()
		res.EncodeFPS = (clip.DurationSec * clip.FPS) / wall.Seconds()
	}
	if cmd.ProcessState != nil && clip.DurationSec > 0 {
		cpuSec := (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
		res.CPUSecPerFilmSec = cpuSec / clip.DurationSec
	}

	playlistRaw, err := os.ReadFile(filepath.Join(fullDir, "index.m3u8"))
	if err != nil {
		res.Error = fmt.Sprintf("read playlist: %v", err)
		return res
	}
	durations, err := parsePlaylist(string(playlistRaw))
	if err != nil {
		res.Error = fmt.Sprintf("parse playlist: %v", err)
		return res
	}
	res.Segments = make([]SegmentMetric, 0, len(durations))
	for i, dur := range durations {
		segPath := filepath.Join(fullDir, fmt.Sprintf("seg_%d.m4s", i))
		info, statErr := os.Stat(segPath)
		if statErr != nil {
			res.Error = fmt.Sprintf("stat segment %d: %v", i, statErr)
			return res
		}
		var br int64
		if dur > 0 {
			br = int64(math.Round(float64(info.Size()*8) / dur))
		}
		pts, _ := probeFirstPTS(ctx, cfg.FFprobe, filepath.Join(fullDir, "init.mp4"), segPath, dir)
		res.Segments = append(res.Segments, SegmentMetric{
			Index:       i,
			DurationSec: dur,
			Bytes:       info.Size(),
			BitrateBps:  br,
			FirstPTS:    pts,
		})
	}
	res.AvgBitrateBps, res.PeakSegmentBitrateBps, res.CapHoldsAvg, res.CapHoldsPeak = checkBitrateCap(viewerCap, res.Segments)
	res.SegmentAlignmentOK, res.MaxSegmentDriftSec = checkSegmentAlignment(durations, float64(segmentSeconds), segmentAlignTolSec)

	initHash, err := fileSHA256(filepath.Join(fullDir, "init.mp4"))
	if err != nil {
		res.Error = fmt.Sprintf("hash init.mp4: %v", err)
		return res
	}
	res.InitSHA256 = initHash

	if len(res.Segments) > 0 {
		reorder, err := probeReorderFrames(ctx, cfg.FFprobe, filepath.Join(fullDir, "init.mp4"), filepath.Join(fullDir, "seg_0.m4s"), dir)
		if err == nil {
			res.ReorderFrames = reorder
		}
	}

	// Restart splice check at cfg.SpliceSegment.
	spliceIdx := cfg.SpliceSegment
	if spliceIdx < len(res.Segments) {
		restartStart := float64(spliceIdx * segmentSeconds)
		var restartArgs []string
		if vaapi {
			restartArgs = buildVAAPIArgs(cfg, clip, device, targetW, targetH, bitrateCap, restartStart, spliceIdx, restartDir)
		} else {
			restartArgs = buildCPUArgs(clip, targetW, targetH, bitrateCap, cfg.BFrames, restartStart, spliceIdx, restartDir)
		}
		rcmd := exec.CommandContext(ctx, cfg.FFmpeg, restartArgs...)
		if rout, rerr := rcmd.CombinedOutput(); rerr != nil {
			res.Error = fmt.Sprintf("restart encode failed: %v: %s", rerr, strings.TrimSpace(string(rout)))
			return res
		}
		if rh, herr := fileSHA256(filepath.Join(restartDir, "init.mp4")); herr == nil {
			res.RestartInitSHA256 = rh
			res.InitParity = res.InitSHA256 == res.RestartInitSHA256
		}
		restartedSeg := filepath.Join(restartDir, fmt.Sprintf("seg_%d.m4s", spliceIdx))
		if restartPTS, perr := probeFirstPTS(ctx, cfg.FFprobe, filepath.Join(restartDir, "init.mp4"), restartedSeg, dir); perr == nil {
			res.SplicePTSDriftMs = math.Abs(restartPTS-res.Segments[spliceIdx].FirstPTS) * 1000.0
			res.SpliceOK = res.InitParity && res.SplicePTSDriftMs <= spliceDriftTolMs
		}
	}

	measureQuality(ctx, cfg, fullDir, refY4M, hasVMAF, &res)
	sanitizeMetrics(&res)
	return res
}

func probeCombinedFragment(ctx context.Context, ffprobe, initPath, segPath, tmpDir string, args ...string) ([]byte, error) {
	combined := filepath.Join(tmpDir, "probe_combined.mp4")
	initData, err := os.ReadFile(initPath)
	if err != nil {
		return nil, err
	}
	segData, err := os.ReadFile(segPath)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(combined, append(initData, segData...), 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(combined)
	fullArgs := append([]string{"-v", "error"}, args...)
	fullArgs = append(fullArgs, combined)
	return exec.CommandContext(ctx, ffprobe, fullArgs...).Output()
}

func probeFirstPTS(ctx context.Context, ffprobe, initPath, segPath, tmpDir string) (float64, error) {
	out, err := probeCombinedFragment(ctx, ffprobe, initPath, segPath, tmpDir,
		"-select_streams", "v:0",
		"-read_intervals", "%+#1",
		"-show_entries", "packet=pts_time",
		"-of", "csv=p=0",
	)
	if err != nil {
		return 0, err
	}
	return parseFirstPTS(string(out))
}

func probeReorderFrames(ctx context.Context, ffprobe, initPath, segPath, tmpDir string) (int, error) {
	out, err := probeCombinedFragment(ctx, ffprobe, initPath, segPath, tmpDir,
		"-select_streams", "v:0",
		"-show_entries", "stream=has_b_frames",
		"-of", "csv=p=0",
	)
	if err != nil {
		return 0, err
	}
	return parseHasBFrames(string(out))
}

func buildQualityFilter(hasVMAF bool) string {
	if hasVMAF {
		return "[0:v]setpts=PTS-STARTPTS,signalstats,metadata=mode=print:file=-,split=3[d1][d2][d3];[1:v]setpts=PTS-STARTPTS,split=3[r1][r2][r3];[d1][r1]ssim;[d2][r2]psnr;[d3][r3]libvmaf=log_fmt=json:log_path=vmaf.json:n_subsample=5"
	}
	return "[0:v]setpts=PTS-STARTPTS,signalstats,metadata=mode=print:file=-,split=2[d1][d2];[1:v]setpts=PTS-STARTPTS,split=2[r1][r2];[d1][r1]ssim;[d2][r2]psnr"
}

func measureQuality(ctx context.Context, cfg Config, hlsDir, refY4M string, hasVMAF bool, res *PipelineResult) {
	playlist := filepath.Join(hlsDir, "index.m3u8")
	vmafPath := filepath.Join(hlsDir, "vmaf.json")

	filter := buildQualityFilter(hasVMAF)
	cmd := exec.CommandContext(ctx, cfg.FFmpeg,
		"-nostdin", "-hide_banner", "-v", "info",
		"-allowed_extensions", "ALL",
		"-i", playlist,
		"-i", refY4M,
		"-filter_complex", filter,
		"-f", "null", "-",
	)
	cmd.Dir = hlsDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		res.QualityError = fmt.Sprintf("quality measurement failed: %v: %s", err, strings.TrimSpace(stderr.String()))
		return
	}
	if ssim, ok := parseSSIMLine(stderr.String()); ok {
		res.SSIM = ssim
	}
	if psnr, ok := parsePSNRLine(stderr.String()); ok {
		res.PSNR = psnr
	}
	if luma, ok := parseMeanLuma(stdout.String()); ok {
		res.MeanLuma = luma
	}
	if hasVMAF {
		if raw, err := os.ReadFile(vmafPath); err == nil {
			if mean, p05, perr := parseVMAFJSON(raw); perr == nil {
				res.VMAFMean = mean
				res.VMAFP05 = p05
			} else {
				res.QualityError = fmt.Sprintf("parse vmaf JSON: %v", perr)
			}
		} else {
			res.QualityError = fmt.Sprintf("read vmaf JSON: %v", err)
		}
	}
}

func sanitizeMetrics(res *PipelineResult) {
	if math.IsInf(res.PSNR, 0) || math.IsNaN(res.PSNR) {
		if math.IsInf(res.PSNR, 1) {
			res.PSNRInfinite = true
		}
		res.PSNR = 0
	}
	if math.IsInf(res.SSIM, 0) || math.IsNaN(res.SSIM) {
		res.SSIM = 0
	}
	if math.IsInf(res.MeanLuma, 0) || math.IsNaN(res.MeanLuma) {
		res.MeanLuma = 0
	}
	if math.IsInf(res.VMAFMean, 0) || math.IsNaN(res.VMAFMean) {
		res.VMAFMean = 0
	}
	if math.IsInf(res.VMAFP05, 0) || math.IsNaN(res.VMAFP05) {
		res.VMAFP05 = 0
	}
}

func detectLibVMAF(ctx context.Context, ffmpeg string) bool {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), " libvmaf ")
}

func fileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Pure parsing and checking helpers (unit-tested without ffmpeg or GPU).

func parsePlaylist(text string) ([]float64, error) {
	var durations []float64
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "#EXTINF:")
		if !ok {
			continue
		}
		valStr, _, _ := strings.Cut(rest, ",")
		val, err := strconv.ParseFloat(strings.TrimSpace(valStr), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid EXTINF %q: %w", line, err)
		}
		durations = append(durations, val)
	}
	if len(durations) == 0 {
		return nil, errors.New("playlist contained no EXTINF entries")
	}
	return durations, nil
}

func checkSegmentAlignment(durations []float64, targetSec, tolSec float64) (bool, float64) {
	if len(durations) == 0 {
		return false, 0
	}
	// Exclude the trailing segment because clip end rarely lands on a 4s grid.
	checkCount := len(durations)
	if checkCount > 1 {
		checkCount--
	}
	maxDrift := 0.0
	for i := 0; i < checkCount; i++ {
		drift := math.Abs(durations[i] - targetSec)
		if drift > maxDrift {
			maxDrift = drift
		}
	}
	return maxDrift <= tolSec, maxDrift
}

// viewerCapForCeiling returns the viewer bitrate cap that holds an encoder
// ceiling with Jellyscale's 25% CapHolds headroom (matching internal/spec).
func viewerCapForCeiling(ceiling int64) int64 {
	ceiling = min(ceiling, playback.Unlimited)
	return (ceiling*125 + 99) / 100
}

func checkBitrateCap(viewerCap int64, segments []SegmentMetric) (avg, peak int64, avgOK, peakOK bool) {
	var totalBytes int64
	var totalDur float64
	for _, seg := range segments {
		totalBytes += seg.Bytes
		totalDur += seg.DurationSec
		if seg.BitrateBps > peak {
			peak = seg.BitrateBps
		}
	}
	if totalDur > 0 {
		avg = int64(math.Round(float64(totalBytes*8) / totalDur))
	}
	return avg, peak, playback.CapHolds(viewerCap, avg), playback.CapHolds(viewerCap, peak)
}

func parseVMAFJSON(data []byte) (mean, p05 float64, err error) {
	var doc struct {
		Frames []struct {
			Metrics struct {
				VMAF float64 `json:"vmaf"`
			} `json:"metrics"`
		} `json:"frames"`
		PooledMetrics struct {
			VMAF struct {
				Mean float64 `json:"mean"`
			} `json:"vmaf"`
		} `json:"pooled_metrics"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return 0, 0, err
	}
	if len(doc.Frames) == 0 {
		return 0, 0, errors.New("no frames in VMAF JSON")
	}
	scores := make([]float64, 0, len(doc.Frames))
	sum := 0.0
	for _, f := range doc.Frames {
		scores = append(scores, f.Metrics.VMAF)
		sum += f.Metrics.VMAF
	}
	slices.Sort(scores)
	mean = doc.PooledMetrics.VMAF.Mean
	if mean == 0 {
		mean = sum / float64(len(scores))
	}
	idx := int(math.Floor(0.05 * float64(len(scores)-1)))
	if idx < 0 {
		idx = 0
	}
	return mean, scores[idx], nil
}

var (
	ssimRe = regexp.MustCompile(`All:([0-9]+(?:\.[0-9]+)?)`)
	psnrRe = regexp.MustCompile(`average:([0-9]+(?:\.[0-9]+)?|inf)`)
	yavgRe = regexp.MustCompile(`lavfi\.signalstats\.YAVG=([0-9]+(?:\.[0-9]+)?)`)
)

func parseSSIMLine(stderr string) (float64, bool) {
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(line, "SSIM") {
			continue
		}
		if m := ssimRe.FindStringSubmatch(line); len(m) == 2 {
			v, err := strconv.ParseFloat(m[1], 64)
			return v, err == nil
		}
	}
	return 0, false
}

func parsePSNRLine(stderr string) (float64, bool) {
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(line, "PSNR") {
			continue
		}
		if m := psnrRe.FindStringSubmatch(line); len(m) == 2 {
			if m[1] == "inf" {
				return math.Inf(1), true
			}
			v, err := strconv.ParseFloat(m[1], 64)
			return v, err == nil
		}
	}
	return 0, false
}

func parseMeanLuma(metadataText string) (float64, bool) {
	sum, count := 0.0, 0
	for _, m := range yavgRe.FindAllStringSubmatch(metadataText, -1) {
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			continue
		}
		sum += v
		count++
	}
	if count == 0 {
		return 0, false
	}
	return sum / float64(count), true
}

func parseHasBFrames(stdout string) (int, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return 0, errors.New("empty has_b_frames output")
	}
	line, _, _ := strings.Cut(trimmed, "\n")
	return strconv.Atoi(strings.TrimSpace(line))
}

func parseFirstPTS(stdout string) (float64, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return 0, errors.New("empty pts_time output")
	}
	line, _, _ := strings.Cut(trimmed, "\n")
	return strconv.ParseFloat(strings.TrimSpace(line), 64)
}

func formatSummary(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Qualification report (%s)\n", r.Timestamp.Format(time.RFC3339))
	fmt.Fprintf(&b, "Clip: %s (%dx%d %.2ffps %.2fs hdr=%t synthetic=%t)\n",
		r.Clip.Path, r.Clip.Width, r.Clip.Height, r.Clip.FPS, r.Clip.DurationSec, r.Clip.HDR, r.Clip.Synthetic)
	targetStr := ""
	if r.TargetBitrate > 0 && r.TargetBitrate != r.BitrateCap {
		targetStr = fmt.Sprintf(" target=%.2f Mbps", float64(r.TargetBitrate)/1e6)
	}
	qualityStr := ""
	if r.GlobalQuality > 0 {
		qualityStr = fmt.Sprintf(" quality=%d", r.GlobalQuality)
	}
	fmt.Fprintf(&b, "Target: %dx%d ceiling=%.2f Mbps%s viewerCap=%.2f Mbps rc=%s%s low_power=%t gpu_tonemap=%t\n",
		r.TargetW, r.TargetH, float64(r.BitrateCap)/1e6, targetStr, float64(r.ViewerCap)/1e6, r.RCMode, qualityStr, r.LowPower, r.GPUToneMap)
	if r.Device != nil {
		fmt.Fprintf(&b, "Device: %s decode=%v encode=%s entrypoint=%s rc=%v vpp=%v\n",
			r.Device.Device, r.Device.Decode, r.Device.Encode, r.Device.Entrypoint, r.Device.RateControl, r.Device.VPP)
		if r.Device.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", r.Device.Note)
		}
	}
	for _, p := range r.Pipelines {
		if p.Error != "" {
			fmt.Fprintf(&b, "\n[%s] ERROR: %s\n", p.Name, p.Error)
			continue
		}
		fmt.Fprintf(&b, "\n[%s]\n", p.Name)
		fmt.Fprintf(&b, "  speed=%.2fx (%.1f fps) cpu=%.3f cpu-s/film-s\n", p.EncodeSpeedX, p.EncodeFPS, p.CPUSecPerFilmSec)
		fmt.Fprintf(&b, "  bitrate avg=%.2f Mbps (capHolds=%t) peak=%.2f Mbps (capHolds=%t)\n",
			float64(p.AvgBitrateBps)/1e6, p.CapHoldsAvg, float64(p.PeakSegmentBitrateBps)/1e6, p.CapHoldsPeak)
		fmt.Fprintf(&b, "  segments=%d alignOK=%t maxDrift=%.3fs reorderFrames=%d\n",
			len(p.Segments), p.SegmentAlignmentOK, p.MaxSegmentDriftSec, p.ReorderFrames)
		fmt.Fprintf(&b, "  spliceOK=%t initParity=%t ptsDrift=%.3fms\n",
			p.SpliceOK, p.InitParity, p.SplicePTSDriftMs)
		psnrStr := fmt.Sprintf("%.2f", p.PSNR)
		if p.PSNRInfinite {
			psnrStr = "inf"
		}
		if p.QualityError != "" {
			fmt.Fprintf(&b, "  quality ERROR: %s\n", p.QualityError)
		} else if p.HasVMAF {
			fmt.Fprintf(&b, "  quality vmaf=%.2f (p05=%.2f) ssim=%.4f psnr=%s meanLuma=%.2f\n",
				p.VMAFMean, p.VMAFP05, p.SSIM, psnrStr, p.MeanLuma)
		} else {
			fmt.Fprintf(&b, "  quality ssim=%.4f psnr=%s meanLuma=%.2f (libvmaf unavailable)\n",
				p.SSIM, psnrStr, p.MeanLuma)
		}
	}
	return b.String()
}
