// Command qualify benchmarks CPU libx264 against VAAPI H.264 encode (and
// optional GPU scaling/tone-mapping) to gate hardware encode adoption.
// It supports both generated synthetic test clips and operator-supplied cinema
// HDR/SDR clips, and measures encode speed, CPU cost, bitrate cap compliance
// (playback.CapHolds), HLS 4s segment alignment, restart splice PTS drift,
// init.mp4 parity, reorderFrames, and VMAF/SSIM/PSNR/luma when available.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	var cfg Config
	var hdr bool
	var outPath string
	var asJSON bool

	flag.StringVar(&cfg.Device, "device", "", "VAAPI render device path (e.g. /dev/dri/renderD128); empty auto-discovers")
	flag.StringVar(&cfg.Clip, "clip", "", "Path to input cinema HDR/SDR clip; empty generates a synthetic clip")
	flag.BoolVar(&hdr, "hdr", false, "When generating a synthetic clip, produce a 10-bit HDR10 PQ source")
	flag.IntVar(&cfg.DurationSec, "duration", 12, "Duration in seconds for generated clips (minimum 8)")
	flag.IntVar(&cfg.Width, "width", 1920, "Target output width (0 keeps source width up to 1920)")
	flag.IntVar(&cfg.Height, "height", 1080, "Target output height (0 keeps source height up to 1080)")
	flag.Int64Var(&cfg.BitrateCap, "max-bitrate", 0, "Encoder bitrate ceiling in bps (0 uses Jellyscale's 6 * width * height SDR ceiling; CapHolds is evaluated against 1.25x viewer cap)")
	flag.Int64Var(&cfg.TargetBitrate, "target-bitrate", 0, "Optional VAAPI target average bitrate (-b:v) in bps for VBR/CBR/QVBR (0 matches max-bitrate)")
	flag.StringVar(&cfg.RCMode, "rc-mode", "VBR", "VAAPI rate-control mode: VBR, CBR, CQP, ICQ, or QVBR")
	flag.BoolVar(&cfg.LowPower, "low-power", false, "Use VAAPI low-power entrypoint (EncSliceLP)")
	flag.IntVar(&cfg.QP, "qp", 24, "Constant QP value when -rc-mode=CQP")
	flag.IntVar(&cfg.GlobalQuality, "global-quality", 24, "Quality target (-global_quality) when -rc-mode=ICQ or QVBR")
	flag.IntVar(&cfg.BFrames, "bframes", 2, "Fixed B-frame count for closed-GOP restart alignment")
	flag.BoolVar(&cfg.GPUToneMap, "gpu-tonemap", false, "Use tonemap_vaapi instead of software zscale/hable for HDR inputs")
	flag.BoolVar(&cfg.SkipCPU, "skip-cpu", false, "Skip the libx264 reference run")
	flag.BoolVar(&cfg.SkipVAAPI, "skip-vaapi", false, "Skip the VAAPI encode run")
	flag.IntVar(&cfg.SpliceSegment, "splice-segment", 1, "Segment index to restart and check splice parity against")
	flag.StringVar(&cfg.ScratchDir, "scratch", "", "Working directory for temporary outputs (outside the repo)")
	flag.BoolVar(&cfg.KeepScratch, "keep-scratch", false, "Keep temporary encoded files after finishing")
	flag.StringVar(&cfg.FFmpeg, "ffmpeg", "ffmpeg", "Path to ffmpeg binary")
	flag.StringVar(&cfg.FFprobe, "ffprobe", "ffprobe", "Path to ffprobe binary")
	flag.StringVar(&outPath, "out", "", "Write full JSON report to this path")
	flag.BoolVar(&asJSON, "json", false, "Print JSON report to stdout instead of human summary")
	flag.Parse()

	cfg.SyntheticHDR = hdr

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	report, err := Run(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "qualify: %v\n", err)
		os.Exit(1)
	}

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "qualify: encode report: %v\n", err)
		os.Exit(1)
	}
	if outPath != "" {
		if err := os.WriteFile(outPath, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "qualify: write report %s: %v\n", outPath, err)
			os.Exit(1)
		}
	}
	if asJSON {
		fmt.Println(string(raw))
		return
	}
	fmt.Print(formatSummary(report))
}
