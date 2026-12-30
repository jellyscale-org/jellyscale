// Picture-quality and media verification helpers for `tools/pilot benchmark`.
// Always probes fetched segment bytes with ffprobe when available, checks HDR
// preservation tags separately from SDR quality scores, tone-maps HDR sources
// to a common SDR reference before SSIM/PSNR/VMAF comparison, and validates
// temporal alignment and compared frame counts so degenerate clips never pass.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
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
	BitDepth       int     `json:"bitDepth,omitempty"`
	ColorSpace     string  `json:"colorSpace,omitempty"`
	ColorTransfer  string  `json:"colorTransfer,omitempty"`
	ColorPrimaries string  `json:"colorPrimaries,omitempty"`
	BitRateBps     int64   `json:"bitRateBps,omitempty"`
	DurationSec    float64 `json:"durationSec,omitempty"`
	FrameCount     int     `json:"frameCount,omitempty"`
}

// hdrPreservationCheck validates probed color/bit-depth metadata against the
// declared shown range (e.g., hdr10, hlg, sdr).
type hdrPreservationCheck struct {
	ExpectedRange  string   `json:"expectedRange"`
	ActualRange    string   `json:"actualRange"`
	BitDepth       int      `json:"bitDepth,omitempty"`
	ColorPrimaries string   `json:"colorPrimaries,omitempty"`
	ColorTransfer  string   `json:"colorTransfer,omitempty"`
	ColorSpace     string   `json:"colorSpace,omitempty"`
	Passed         bool     `json:"passed"`
	Mismatches     []string `json:"mismatches,omitempty"`
}

type qualityMetrics struct {
	Probe               *mediaProbeInfo       `json:"probe,omitempty"`
	HDRCheck            *hdrPreservationCheck `json:"hdrCheck,omitempty"`
	Measured            bool                  `json:"measured"`
	WindowSeconds       int                   `json:"windowSeconds,omitempty"`
	ToneMappedReference bool                  `json:"toneMappedReference,omitempty"`
	AlignedOffsetSec    float64               `json:"alignedOffsetSec,omitempty"`
	RefFrames           int                   `json:"refFrames,omitempty"`
	DistFrames          int                   `json:"distFrames,omitempty"`
	FramesCompared      int                   `json:"framesCompared,omitempty"`
	SSIM                float64               `json:"ssim,omitempty"`
	PSNR                float64               `json:"psnr,omitempty"`
	VMAF                *float64              `json:"vmaf,omitempty"`
	LibVMAFUsed         bool                  `json:"libvmafUsed,omitempty"`
	Note                string                `json:"note,omitempty"`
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

func detectTonemapFilters(ctx context.Context) bool {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return false
	}
	out, err := exec.CommandContext(ctx, bin, "-hide_banner", "-filters").CombinedOutput()
	if err != nil {
		return false
	}
	text := string(out)
	return strings.Contains(text, " zscale ") && strings.Contains(text, " tonemap ")
}

func bitDepthFromPixFmt(pixFmt string) int {
	switch {
	case strings.Contains(pixFmt, "12"):
		return 12
	case strings.Contains(pixFmt, "10"), strings.Contains(pixFmt, "p010"):
		return 10
	case pixFmt != "":
		return 8
	default:
		return 0
	}
}

func isHDRTransfer(transfer string) bool {
	switch strings.ToLower(transfer) {
	case "smpte2084", "arib-std-b67":
		return true
	default:
		return false
	}
}

// evaluateHDRPreservation checks probed color tags and bit depth against the
// range the server claimed to show (pb.How.Picture.Shown).
func evaluateHDRPreservation(probe *mediaProbeInfo, expectedShown string) *hdrPreservationCheck {
	if probe == nil {
		return nil
	}
	exp := strings.ToLower(strings.TrimSpace(expectedShown))
	if exp == "" {
		exp = "unknown"
	}
	actual := "sdr"
	switch strings.ToLower(probe.ColorTransfer) {
	case "smpte2084":
		actual = "hdr10"
	case "arib-std-b67":
		actual = "hlg"
	}
	chk := &hdrPreservationCheck{
		ExpectedRange:  exp,
		ActualRange:    actual,
		BitDepth:       probe.BitDepth,
		ColorPrimaries: probe.ColorPrimaries,
		ColorTransfer:  probe.ColorTransfer,
		ColorSpace:     probe.ColorSpace,
		Passed:         true,
	}
	switch exp {
	case "hdr10", "hdr10-plus", "dolby-vision":
		if probe.ColorTransfer != "smpte2084" {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("color_transfer=%q (want smpte2084)", probe.ColorTransfer))
		}
		if probe.ColorPrimaries != "bt2020" {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("color_primaries=%q (want bt2020)", probe.ColorPrimaries))
		}
		if probe.ColorSpace != "bt2020nc" && probe.ColorSpace != "bt2020c" {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("color_space=%q (want bt2020nc)", probe.ColorSpace))
		}
		if probe.BitDepth < 10 {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("bit_depth=%d (want >= 10)", probe.BitDepth))
		}
	case "hlg":
		if probe.ColorTransfer != "arib-std-b67" {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("color_transfer=%q (want arib-std-b67)", probe.ColorTransfer))
		}
		if probe.ColorPrimaries != "bt2020" {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("color_primaries=%q (want bt2020)", probe.ColorPrimaries))
		}
		if probe.BitDepth < 10 {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("bit_depth=%d (want >= 10)", probe.BitDepth))
		}
	case "sdr":
		if isHDRTransfer(probe.ColorTransfer) {
			chk.Mismatches = append(chk.Mismatches, fmt.Sprintf("expected SDR but got HDR color_transfer=%q", probe.ColorTransfer))
		}
	}
	chk.Passed = len(chk.Mismatches) == 0
	return chk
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
			NbReadFrames   string `json:"nb_read_frames"`
			NbFrames       string `json:"nb_frames"`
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
			BitDepth:       bitDepthFromPixFmt(s.PixFmt),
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
		if fc, err := strconv.Atoi(s.NbReadFrames); err == nil && fc > 0 {
			info.FrameCount = fc
		} else if fc, err := strconv.Atoi(s.NbFrames); err == nil && fc > 0 {
			info.FrameCount = fc
		}
		return info, nil
	}
	return nil, fmt.Errorf("ffprobe output contained no video stream")
}

var (
	ssimAllRe   = regexp.MustCompile(`All:([0-9]+(?:\.[0-9]+)?)`)
	psnrAvgRe   = regexp.MustCompile(`average:([0-9]+(?:\.[0-9]+)?|inf)`)
	vmafScoreRe = regexp.MustCompile(`VMAF score:\s*([0-9]+(?:\.[0-9]+)?)`)
	frameStatRe = regexp.MustCompile(`(?m)^n:([0-9]+)\s`)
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

// validateFrameAlignment checks that both reference and distorted clips decoded
// enough frames and matched within tolerance so degenerate/misaligned inputs
// cannot produce a passing picture-quality score.
func validateFrameAlignment(refFrames, distFrames, minFrames int) error {
	if minFrames <= 0 {
		minFrames = 2
	}
	if refFrames == 0 || distFrames == 0 {
		return fmt.Errorf("frame count check failed: ref=%d dist=%d (both must be > 0)", refFrames, distFrames)
	}
	if refFrames < minFrames || distFrames < minFrames {
		return fmt.Errorf("insufficient frames for quality check: ref=%d dist=%d (want >= %d)", refFrames, distFrames, minFrames)
	}
	diff := int(math.Abs(float64(refFrames - distFrames)))
	maxDiff := max(2, int(math.Ceil(0.05*float64(max(refFrames, distFrames)))))
	if diff > maxDiff {
		return fmt.Errorf("temporal alignment / frame count mismatch: ref=%d dist=%d (diff=%d > allowed=%d)", refFrames, distFrames, diff, maxDiff)
	}
	return nil
}

func probeMediaFile(ctx context.Context, path string, countFrames bool) (*mediaProbeInfo, error) {
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil, fmt.Errorf("ffprobe not found on PATH")
	}
	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
	}
	if countFrames {
		args = append(args, "-select_streams", "v:0", "-count_frames")
	}
	args = append(args, path)
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}
	return parseFFProbeOutput(out)
}

func probeMediaBytes(ctx context.Context, sample []byte, suffix string) (*mediaProbeInfo, error) {
	if len(sample) == 0 {
		return nil, fmt.Errorf("no sample bytes captured")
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
	return probeMediaFile(ctx, tmpPath, false)
}

// probePacketTimestampMs inspects the first decodable video packet timestamp
// in sample using ffprobe so direct-file seek accuracy uses real media PTS
// instead of circular byte-offset math.
func probePacketTimestampMs(ctx context.Context, sample []byte, suffix string) (int64, bool) {
	if len(sample) == 0 {
		return 0, false
	}
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		return 0, false
	}
	tmp, err := os.CreateTemp("", "jellyscale-pts-*"+suffix)
	if err != nil {
		return 0, false
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(sample); err != nil {
		tmp.Close()
		return 0, false
	}
	if err := tmp.Close(); err != nil {
		return 0, false
	}
	out, err := exec.CommandContext(ctx, bin,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time",
		"-read_intervals", "%+#1",
		"-of", "csv=p=0",
		tmpPath,
	).Output()
	if err != nil {
		return 0, false
	}
	line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	line = strings.TrimRight(line, ",")
	if line == "" || line == "N/A" {
		return 0, false
	}
	sec, err := strconv.ParseFloat(line, 64)
	if err != nil || math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 {
		return 0, false
	}
	return int64(math.Round(sec * 1000)), true
}

func resolveSourceFile(opt benchmarkOptions, titleName string) string {
	if opt.SourceMap != nil {
		if mapped, ok := opt.SourceMap[titleName]; ok {
			if filepath.IsAbs(mapped) {
				if _, err := os.Stat(mapped); err == nil {
					return mapped
				}
			} else {
				if opt.SourceDir != "" {
					candidate := filepath.Join(opt.SourceDir, mapped)
					if _, err := os.Stat(candidate); err == nil {
						return candidate
					}
				}
				if _, err := os.Stat(mapped); err == nil {
					return mapped
				}
			}
		}
	}
	if opt.SourceDir == "" || titleName == "" {
		return ""
	}
	lower := strings.ToLower(titleName)
	var found string
	wordRe := regexp.MustCompile(`(^|[^a-z0-9])` + regexp.QuoteMeta(lower) + `([^a-z0-9]|$)`)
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
		if base == lower || wordRe.MatchString(base) {
			found = path
		}
		return nil
	})
	return found
}

// buildQualityFilterGraph constructs the ffmpeg filtergraph comparing distorted
// input [0:v] against reference input [1:v]. When toneMapRef is true, the HDR
// reference is mapped into linear light and Hable-tonemapped to BT.709 SDR so
// HDR-to-SDR transcodes are compared against a common SDR reference.
func buildQualityFilterGraph(width, height int, toneMapRef, hasVMAF bool) string {
	refPrep := ""
	if width > 0 && height > 0 {
		refPrep += fmt.Sprintf("scale=%d:%d:flags=bicubic,", width, height)
	}
	if toneMapRef {
		refPrep += "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p,"
	}
	if hasVMAF {
		return fmt.Sprintf("[0:v]setpts=PTS-STARTPTS,split=3[d1][d2][d3];[1:v]%ssetpts=PTS-STARTPTS,split=3[r1][r2][r3];[d1][r1]ssim=eof_action=endall:shortest=1[os];[d2][r2]psnr=eof_action=endall:shortest=1[op];[d3][r3]libvmaf=shortest=1[ov]", refPrep)
	}
	return fmt.Sprintf("[0:v]setpts=PTS-STARTPTS,split=2[d1][d2];[1:v]%ssetpts=PTS-STARTPTS,split=2[r1][r2];[d1][r1]ssim=eof_action=endall:shortest=1[os];[d2][r2]psnr=eof_action=endall:shortest=1[op]", refPrep)
}

// evaluateQuality probes captured media bytes, verifies HDR preservation tags,
// and when a matching source file is accessible locally, validates frame count
// and alignment before computing SSIM, PSNR, and (if available) VMAF.
func evaluateQuality(ctx context.Context, opt benchmarkOptions, hasVMAF bool, titleName, expectedShown string, captured []byte, suffix string, startOffsetSec float64) *qualityMetrics {
	if len(captured) == 0 {
		return &qualityMetrics{Note: "no media bytes captured for quality inspection"}
	}
	qm := &qualityMetrics{AlignedOffsetSec: startOffsetSec}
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

	probe, err := probeMediaFile(ctx, distPath, false)
	if err != nil {
		qm.Note = err.Error()
		return qm
	}
	qm.Probe = probe
	if expectedShown != "" {
		qm.HDRCheck = evaluateHDRPreservation(probe, expectedShown)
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
	srcProbe, err := probeMediaFile(ctx, srcPath, false)
	if err != nil {
		qm.Note = fmt.Sprintf("failed to probe source file: %v", err)
		return qm
	}

	window := opt.QualitySeconds
	if window <= 0 {
		window = 10
	}
	compareSec := float64(window)
	if probe.DurationSec > 0 && probe.DurationSec < compareSec {
		compareSec = probe.DurationSec
	}
	tArg := fmt.Sprintf("%.3f", compareSec)
	qm.WindowSeconds = int(math.Ceil(compareSec))

	// Extract bounded reference clip so frame counting and alignment match the exact window.
	refTmp, err := os.CreateTemp("", "jellyscale-ref-*.mp4")
	if err != nil {
		qm.Note = err.Error()
		return qm
	}
	refPath := refTmp.Name()
	refTmp.Close()
	defer os.Remove(refPath)

	extractArgs := []string{
		"-y", "-hide_banner", "-v", "error",
	}
	if startOffsetSec > 0 {
		extractArgs = append(extractArgs, "-ss", fmt.Sprintf("%.3f", startOffsetSec))
	}
	extractArgs = append(extractArgs,
		"-t", tArg,
		"-i", srcPath,
		"-map", "0:v:0",
		"-c", "copy",
		refPath,
	)
	if out, extErr := exec.CommandContext(ctx, bin, extractArgs...).CombinedOutput(); extErr != nil {
		// Fall back to raw source path when stream copy extraction fails.
		_ = out
		refPath = srcPath
	}

	distWinTmp, err := os.CreateTemp("", "jellyscale-distwin-*.mp4")
	if err != nil {
		qm.Note = err.Error()
		return qm
	}
	distWinPath := distWinTmp.Name()
	distWinTmp.Close()
	defer os.Remove(distWinPath)

	distTrimArgs := []string{
		"-y", "-hide_banner", "-v", "error",
		"-t", tArg,
		"-i", distPath,
		"-map", "0:v:0",
		"-c", "copy",
		distWinPath,
	}
	if out, trimErr := exec.CommandContext(ctx, bin, distTrimArgs...).CombinedOutput(); trimErr != nil {
		_ = out
		distWinPath = distPath
	}

	distInfo, _ := probeMediaFile(ctx, distWinPath, true)
	refInfo, _ := probeMediaFile(ctx, refPath, true)
	if distInfo != nil {
		qm.DistFrames = distInfo.FrameCount
	}
	if refInfo != nil {
		qm.RefFrames = refInfo.FrameCount
	}
	if err := validateFrameAlignment(qm.RefFrames, qm.DistFrames, 2); err != nil {
		qm.Note = err.Error()
		return qm
	}

	toneMapRef := isHDRTransfer(srcProbe.ColorTransfer) && !isHDRTransfer(probe.ColorTransfer)
	if toneMapRef {
		if !detectTonemapFilters(ctx) {
			qm.Note = "HDR source to SDR output requires ffmpeg zscale+tonemap filters for a common SDR reference; skipped raw HDR-vs-SDR score"
			return qm
		}
		qm.ToneMappedReference = true
	}

	statsFile, err := os.CreateTemp("", "jellyscale-ssim-*.stats")
	if err != nil {
		qm.Note = err.Error()
		return qm
	}
	statsPath := statsFile.Name()
	statsFile.Close()
	defer os.Remove(statsPath)

	filterGraph := buildQualityFilterGraph(probe.Width, probe.Height, toneMapRef, hasVMAF)
	filterGraph = strings.Replace(filterGraph, "ssim=eof_action=endall:shortest=1[os]", fmt.Sprintf("ssim=stats_file=%s:eof_action=endall:shortest=1[os]", escapeFilterPath(statsPath)), 1)
	args := []string{
		"-hide_banner", "-nostats",
		"-t", tArg, "-i", distWinPath,
		"-t", tArg, "-i", refPath,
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
	if statsBytes, rErr := os.ReadFile(statsPath); rErr == nil {
		qm.FramesCompared = len(frameStatRe.FindAll(statsBytes, -1))
	}
	if qm.FramesCompared < 2 {
		qm.Note = fmt.Sprintf("degenerate quality comparison: only %d frame(s) compared", qm.FramesCompared)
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

func escapeFilterPath(path string) string {
	r := strings.NewReplacer(`\`, `\\`, `:`, `\:`, `'`, `\'`)
	return r.Replace(path)
}
