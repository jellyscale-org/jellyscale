// Picture-quality and media verification helpers for `tools/pilot benchmark`.
// Always probes fetched segment bytes with ffprobe when available; computes
// SSIM, PSNR, and (when libvmaf is compiled into local ffmpeg) VMAF against a
// bounded source window when --source-dir or --source-map provides the source.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type mediaProbeInfo struct {
	Codec          string  `json:"codec"`
	Profile        string  `json:"profile,omitempty"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	PixFmt         string  `json:"pixFmt,omitempty"`
	ColorSpace     string  `json:"colorSpace,omitempty"`
	ColorTransfer  string  `json:"colorTransfer,omitempty"`
	ColorPrimaries string  `json:"colorPrimaries,omitempty"`
	BitRateBps     int64   `json:"bitRateBps,omitempty"`
	DurationSec    float64 `json:"durationSec,omitempty"`
}

type qualityMetrics struct {
	Probe         *mediaProbeInfo `json:"probe,omitempty"`
	Measured      bool            `json:"measured"`
	WindowSeconds int             `json:"windowSeconds,omitempty"`
	SSIM          float64         `json:"ssim,omitempty"`
	PSNR          float64         `json:"psnr,omitempty"`
	VMAF          *float64        `json:"vmaf,omitempty"`
	LibVMAFUsed   bool            `json:"libvmafUsed,omitempty"`
	Note          string          `json:"note,omitempty"`
}

// detectLibVMAF checks whether the local ffmpeg binary includes the libvmaf filter.
func detectLibVMAF(ctx context.Context) (bool, string) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return false, "ffmpeg not found on PATH; picture-quality checks unavailable"
	}
	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-filters").CombinedOutput()
	if err != nil {
		return false, "failed to inspect ffmpeg filters; assuming libvmaf unavailable"
	}
	if strings.Contains(string(out), " libvmaf ") {
		return true, "libvmaf available; SSIM, PSNR, and VMAF enabled when source media is supplied"
	}
	return false, "libvmaf not present in local ffmpeg; falling back to SSIM and PSNR when source media is supplied"
}

// parseFFProbeOutput parses `ffprobe -print_format json -show_format -show_streams` output.
func parseFFProbeOutput(data []byte) (*mediaProbeInfo, error) {
	var parsed struct {
		Format struct {
			BitRate  string `json:"bit_rate"`
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType      string `json:"codec_type"`
			CodecName      string `json:"codec_name"`
			Profile        string `json:"profile"`
			Width          int    `json:"width"`
			Height         int    `json:"height"`
			PixFmt         string `json:"pix_fmt"`
			ColorSpace     string `json:"color_space"`
			ColorTransfer  string `json:"color_transfer"`
			ColorPrimaries string `json:"color_primaries"`
			BitRate        string `json:"bit_rate"`
			Duration       string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	for _, s := range parsed.Streams {
		if s.CodecType != "video" {
			continue
		}
		info := &mediaProbeInfo{
			Codec:          s.CodecName,
			Profile:        s.Profile,
			Width:          s.Width,
			Height:         s.Height,
			PixFmt:         s.PixFmt,
			ColorSpace:     s.ColorSpace,
			ColorTransfer:  s.ColorTransfer,
			ColorPrimaries: s.ColorPrimaries,
		}
		if br, err := strconv.ParseInt(s.BitRate, 10, 64); err == nil && br > 0 {
			info.BitRateBps = br
		} else if br, err := strconv.ParseInt(parsed.Format.BitRate, 10, 64); err == nil && br > 0 {
			info.BitRateBps = br
		}
		if d, err := strconv.ParseFloat(s.Duration, 64); err == nil && d > 0 {
			info.DurationSec = d
		} else if d, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && d > 0 {
			info.DurationSec = d
		}
		return info, nil
	}
	return nil, fmt.Errorf("ffprobe output contained no video stream")
}

var (
	ssimAllRe   = regexp.MustCompile(`All:([0-9]+(?:\.[0-9]+)?)`)
	psnrAvgRe   = regexp.MustCompile(`average:([0-9]+(?:\.[0-9]+)?|inf)`)
	vmafScoreRe = regexp.MustCompile(`VMAF score:\s*([0-9]+(?:\.[0-9]+)?)`)
)

// parseSSIMOutput extracts the aggregate SSIM score from ffmpeg's ssim filter output.
func parseSSIMOutput(text string) (float64, bool) {
	matches := ssimAllRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return 0, false
	}
	val, err := strconv.ParseFloat(matches[len(matches)-1][1], 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

// parsePSNROutput extracts the aggregate average PSNR (dB) from ffmpeg's psnr filter output.
func parsePSNROutput(text string) (float64, bool) {
	matches := psnrAvgRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return 0, false
	}
	raw := matches[len(matches)-1][1]
	if raw == "inf" {
		return 100.0, true
	}
	val, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

// parseVMAFOutput extracts the VMAF score from libvmaf JSON or stderr text.
func parseVMAFOutput(text string) (float64, bool) {
	var parsed struct {
		PooledMetrics struct {
			VMAF struct {
				Mean float64 `json:"mean"`
			} `json:"vmaf"`
		} `json:"pooled_metrics"`
	}
	if strings.HasPrefix(strings.TrimSpace(text), "{") && json.Unmarshal([]byte(text), &parsed) == nil {
		if parsed.PooledMetrics.VMAF.Mean > 0 {
			return parsed.PooledMetrics.VMAF.Mean, true
		}
	}
	matches := vmafScoreRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return 0, false
	}
	val, err := strconv.ParseFloat(matches[len(matches)-1][1], 64)
	if err != nil {
		return 0, false
	}
	return val, true
}

func probeMediaBytes(ctx context.Context, sample []byte, suffix string) (*mediaProbeInfo, error) {
	if len(sample) == 0 {
		return nil, fmt.Errorf("no sample bytes captured")
	}
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil, fmt.Errorf("ffprobe not found on PATH")
	}
	tmp, err := os.CreateTemp("", "jellyscale-probe-*"+suffix)
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(sample); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, bin,
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		tmpPath,
	).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}
	return parseFFProbeOutput(out)
}

func resolveSourceFile(opt benchmarkOptions, titleName string) string {
	if opt.SourceMap != nil {
		if mapped, ok := opt.SourceMap[titleName]; ok {
			if filepath.IsAbs(mapped) {
				if _, err := os.Stat(mapped); err == nil {
					return mapped
				}
			} else if opt.SourceDir != "" {
				candidate := filepath.Join(opt.SourceDir, mapped)
				if _, err := os.Stat(candidate); err == nil {
					return candidate
				}
			}
		}
	}
	if opt.SourceDir == "" || titleName == "" {
		return ""
	}
	lower := strings.ToLower(titleName)
	var found string
	_ = filepath.WalkDir(opt.SourceDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		switch ext {
		case ".mkv", ".mp4", ".mov", ".m4v", ".ts", ".webm":
		default:
			return nil
		}
		base := strings.ToLower(strings.TrimSuffix(d.Name(), filepath.Ext(d.Name())))
		if base == lower || strings.Contains(base, lower) {
			found = path
		}
		return nil
	})
	return found
}

// evaluateQuality probes captured media bytes and, when a matching source file is
// accessible locally, computes SSIM, PSNR, and (if available) VMAF over a bounded window.
func evaluateQuality(ctx context.Context, opt benchmarkOptions, hasVMAF bool, titleName string, captured []byte, suffix string, startOffsetSec float64) *qualityMetrics {
	if len(captured) == 0 {
		return &qualityMetrics{Note: "no media bytes captured for quality inspection"}
	}
	qm := &qualityMetrics{}
	if probe, err := probeMediaBytes(ctx, captured, suffix); err == nil {
		qm.Probe = probe
	} else {
		qm.Note = err.Error()
		return qm
	}
	srcPath := resolveSourceFile(opt, titleName)
	if srcPath == "" {
		if opt.SourceDir != "" || len(opt.SourceMap) > 0 {
			qm.Note = "matching source file not found under --source-dir/--source-map; skipped SSIM/PSNR/VMAF"
		} else {
			qm.Note = "probe only (--source-dir not supplied; SSIM/PSNR/VMAF skipped)"
		}
		return qm
	}
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		qm.Note = "ffmpeg not found on PATH; skipped SSIM/PSNR/VMAF"
		return qm
	}
	tmp, err := os.CreateTemp("", "jellyscale-distorted-*"+suffix)
	if err != nil {
		qm.Note = err.Error()
		return qm
	}
	distPath := tmp.Name()
	defer os.Remove(distPath)
	if _, err := tmp.Write(captured); err != nil {
		tmp.Close()
		qm.Note = err.Error()
		return qm
	}
	if err := tmp.Close(); err != nil {
		qm.Note = err.Error()
		return qm
	}

	window := opt.QualitySeconds
	if window <= 0 {
		window = 10
	}
	qm.WindowSeconds = window
	wStr := strconv.Itoa(window)
	scale := ""
	if qm.Probe.Width > 0 && qm.Probe.Height > 0 {
		scale = fmt.Sprintf("scale=%d:%d:flags=bicubic,", qm.Probe.Width, qm.Probe.Height)
	}
	var filterGraph string
	if hasVMAF {
		filterGraph = fmt.Sprintf("[0:v]setpts=PTS-STARTPTS,split=3[d1][d2][d3];[1:v]%ssetpts=PTS-STARTPTS,split=3[r1][r2][r3];[d1][r1]ssim[os];[d2][r2]psnr[op];[d3][r3]libvmaf[ov]", scale)
	} else {
		filterGraph = fmt.Sprintf("[0:v]setpts=PTS-STARTPTS,split=2[d1][d2];[1:v]%ssetpts=PTS-STARTPTS,split=2[r1][r2];[d1][r1]ssim[os];[d2][r2]psnr[op]", scale)
	}
	args := []string{
		"-hide_banner", "-nostats",
		"-t", wStr, "-i", distPath,
		"-ss", fmt.Sprintf("%.3f", startOffsetSec), "-t", wStr, "-i", srcPath,
		"-filter_complex", filterGraph,
		"-map", "[os]", "-f", "null", "-",
		"-map", "[op]", "-f", "null", "-",
	}
	if hasVMAF {
		args = append(args, "-map", "[ov]", "-f", "null", "-")
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		qm.Note = fmt.Sprintf("ffmpeg quality comparison failed: %v", err)
		return qm
	}
	outText := stderr.String()
	ssim, ssimOK := parseSSIMOutput(outText)
	psnr, psnrOK := parsePSNROutput(outText)
	if !ssimOK && !psnrOK {
		qm.Note = "ffmpeg completed without SSIM/PSNR summary lines"
		return qm
	}
	qm.SSIM = ssim
	qm.PSNR = psnr
	qm.Measured = true
	if hasVMAF {
		if vmaf, ok := parseVMAFOutput(outText); ok {
			qm.VMAF = &vmaf
			qm.LibVMAFUsed = true
		} else {
			qm.Note = "libvmaf filter present but no VMAF score emitted; recorded SSIM and PSNR"
		}
	} else {
		qm.Note = "libvmaf unavailable in local ffmpeg; recorded SSIM and PSNR"
	}
	return qm
}
