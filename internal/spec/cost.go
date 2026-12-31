package spec

import (
	"errors"
	"math"
)

// What a job costs a worker, in cores. The figures are the measured table in
// docs/transcoding.md; a copy remuxes and decodes nothing, so it costs a little
// and is bounded by a count of its own as well (transcode.copyBound).
const (
	CopyCost = 0.05
	// fourKFrom is the height above which a source costs its 4K figure: a
	// 1080 line film is coded as 1088 lines, and anything taller is decoded and
	// scaled at more than that.
	fourKFrom = 1088
	hdPixels  = 1920 * 1080
	// x265Extra is what an HEVC fallback re-encode costs beyond the x264 job of the same source, at 1080p
	// (docs/transcoding.md): with the job's own arguments x265 veryfast needed 1.5 cores of CPU to keep up with real
	// time from a 1080p source and 1.9 from a 4K one, where x264 needed 0.6 and 1.1, so it is priced at about twice
	// that, as the x264 rows are.
	x265Extra = 2.4
)

// preparedCostFactor is what a prepared preset/CRF costs over a live re-encode
// of the same shape: 1.23 for x264 faster/CRF 20 from a 4K source (up to 1.5
// from 1080p), ~1.10–1.28 for SVT-AV1 preset 8/CRF 28 at 4K (4.18–4.86 CPU-s/s
// steady state vs 3.81 live at lp=2), and ~1.0–1.25 for x265 faster/CRF 23
// (2.05 CPU-s/s at 1080p, 8.76 CPU-s/s at 4K). A worker never needs more than
// all its cores for one (capacity.go).
const preparedCostFactor = 1.25

// What an AV1 fallback costs, with headroom above the CPU its single-process SVT-AV1 4.3.0 run used per second
// of film on ffmpeg 9.1 (0.66, 0.99, 1.00 and 1.63 cores for 1080p/4K SDR and 1080p/4K HDR on 16 threads).
var av1Cost = struct{ sdr, sdr4K, toneMap, toneMap4K float64 }{1.2, 1.6, 1.8, 2.6}

// Provisional reference-core prices for 10-bit HDR live-grid re-encodes
// (PQ and HLG share identical rows), calibrated on pinned FFmpeg 9.1 with a
// real-film margin over saturated SMT measurements.
const (
	qhdWidth     = 2560
	qhdHeight    = 1440
	maxHDRHeight = 2176

	hdrHEVCCostHD    = 4.2
	hdrHEVCCost4K    = 7.2
	hdrHEVCCostQHD   = 8.2
	hdrHEVCCost4KOut = 16.0
	hdrAV1CostHD     = 1.8
	hdrAV1Cost4K     = 2.6
	hdrAV1CostQHD    = 4.4
	hdrAV1Cost4KOut  = 6.0
)

type hdrOutputBand int

const (
	hdrBandHD hdrOutputBand = iota
	hdrBandQHD
	hdrBand4K
	hdrBandUnsupported
)

// hdrBand classifies a live-grid HDR re-encode's output geometry so scope
// outputs (e.g. 2560x1070 or 3840x1606) price in the tier of their box rather
// than underpricing by height alone.
func (s Spec) hdrBand() hdrOutputBand {
	switch {
	case s.Width > MaxHDRWidth || s.Height > maxHDRHeight:
		return hdrBandUnsupported
	case s.Width > qhdWidth || s.Height > qhdHeight:
		return hdrBand4K
	case s.Width > MaxWidth || s.Height > fourKFrom:
		return hdrBandQHD
	default:
		return hdrBandHD
	}
}

// Hardware H.264 encode (h264_vaapi) core prices in reference cores.
//
// Full GPU decode + VPP + encode (measured on Intel UHD 630 with
// intel-media-va-driver-non-free) sustains 4.47-4.68x synthetic 4K HDR ->
// 1080p SDR (0.06-0.21 CPU cores) and 9.1-12.2x 1080p SDR.
//
// Hybrid CPU-decode + hwupload + h264_vaapi (e.g. 4K AV1/VP9 or during hevc10
// decode cooldown) measured 3.49 CPU-s/s on 4K HDR and is priced honestly for
// CPU decode + upload cost.
//
// Hybrid software tone-map + h264_vaapi measured slower than pure CPU libx264
// (0.91x vs 1.09x), so it is priced at or above the CPU row regardless of
// decode path and never beats pure CPU libx264.
const (
	gpuEnc4KFullToneMapCost    = 1.0
	gpuEncHDFullToneMapCost    = 0.7
	gpuEnc4KSDRCost            = 0.7
	gpuEncHDSDRCost            = 0.5
	gpuEnc4KCPUDecToneMapCost  = 3.5
	gpuEncHDCPUDecToneMapCost  = 1.8
	gpuEnc4KCPUDecSDRCost      = 2.2
	gpuEncHDCPUDecSDRCost      = 1.2
	gpuEnc4KSoftToneMapCost    = 3.6
	gpuEncHDSoftToneMapCost    = 2.0
	gpuEnc4KCPUDecSoftTMCost   = 3.8
	gpuEncHDCPUDecSoftTMCost   = 2.2
	gpuEnc4KProvisionalCost    = 4.5
	gpuEncHDProvisionalCost    = 2.9
	gpuEnc4KProvisionalSoftTM  = 4.8
	gpuEncHDProvisionalSoftTM  = 3.2
	gpuEnc4KProvisionalSDRCost = 4.4
	gpuEncHDProvisionalSDRCost = 2.9
	baseFrameRate              = 30.0
	frameRateSlack             = 0.5
)

// frameRateFactor scales compute costs proportionally when a source exceeds
// 30 fps (for example 50 fps -> 1.67x, 60 fps -> 2.0x). Standard rates up to
// 30 fps (plus small rounding slack), NaN, and non-finite values stay at 1.0.
func (s Spec) frameRateFactor() float64 {
	if !(s.SourceFrameRate > baseFrameRate+frameRateSlack) || math.IsInf(s.SourceFrameRate, 0) {
		return 1.0
	}
	return s.SourceFrameRate / baseFrameRate
}

// GPUEncodeUnits returns how many hardware encode session units a job consumes
// against a worker's calibrated GPU encode budget (2 units per 4K<=30fps
// stream, 1 unit per 1080p<=30fps stream, scaled proportionally above 30 fps).
// Returns 0 for CPU and copy jobs.
func (s Spec) GPUEncodeUnits() int {
	if s.Encoder != EncoderH264VAAPI || s.Copy || s.AudioOnly || s.Recode != "" {
		return 0
	}
	units := 1
	if max(s.SourceHeight, s.Height) > fourKFrom {
		units = 2
	}
	return int(math.Ceil(float64(units)*s.frameRateFactor() - 1e-9))
}

// GPUDecodeUnits returns how many VDBOX media units a VAAPI decode-only CPU
// job consumes when co-scheduled with GPU encode jobs on the same device.
// Returns 0 for GPU-encoded, copy, audio-only, fallback, or CPU-decoded jobs.
func (s Spec) GPUDecodeUnits() int {
	if s.Encoder == EncoderH264VAAPI || s.Copy || s.AudioOnly || s.Recode != "" || s.GPUDecode == "" {
		return 0
	}
	if max(s.SourceHeight, s.Height) > fourKFrom && s.SourceFrameRate > baseFrameRate+frameRateSlack {
		return 2
	}
	return 1
}

// gpuEncodeCost returns the CPU-decode (hybrid) cost of an h264_vaapi job.
// When a worker verifies the matching hardware decode profile, gpuCost returns
// the lower pure-GPU price (except software tone-map, which never beats CPU).
func (s Spec) gpuEncodeCost() float64 {
	fourK := max(s.SourceHeight, s.Height) > fourKFrom
	if s.Provisional() {
		switch {
		case s.ToneMap != "" && !s.GPUToneMap && fourK:
			return gpuEnc4KProvisionalSoftTM
		case s.ToneMap != "" && !s.GPUToneMap:
			return gpuEncHDProvisionalSoftTM
		case s.ToneMap != "" && fourK:
			return gpuEnc4KProvisionalCost
		case s.ToneMap != "":
			return gpuEncHDProvisionalCost
		case fourK:
			return gpuEnc4KProvisionalSDRCost
		default:
			return gpuEncHDProvisionalSDRCost
		}
	}
	switch {
	case s.ToneMap != "" && s.GPUToneMap && fourK:
		return gpuEnc4KCPUDecToneMapCost
	case s.ToneMap != "" && s.GPUToneMap:
		return gpuEncHDCPUDecToneMapCost
	case s.ToneMap != "" && fourK:
		return gpuEnc4KCPUDecSoftTMCost
	case s.ToneMap != "":
		return gpuEncHDCPUDecSoftTMCost
	case fourK:
		return gpuEnc4KCPUDecSDRCost
	default:
		return gpuEncHDCPUDecSDRCost
	}
}

func (s Spec) gpuEncodeHWDecodeCost() float64 {
	fourK := max(s.SourceHeight, s.Height) > fourKFrom
	switch {
	case s.ToneMap != "" && s.GPUToneMap && fourK:
		return gpuEnc4KFullToneMapCost
	case s.ToneMap != "" && s.GPUToneMap:
		return gpuEncHDFullToneMapCost
	case s.ToneMap != "" && fourK:
		return gpuEnc4KSoftToneMapCost
	case s.ToneMap != "":
		return gpuEncHDSoftToneMapCost
	case fourK:
		return gpuEnc4KSDRCost
	default:
		return gpuEncHDSDRCost
	}
}

// Cost is the cores the job takes from a worker, fixed by the spec alone, so
// every replica and worker reads the same number from a stored row. A re-encode
// costs what it does to its source, not to its output, which is at most
// MaxHeight lines; a spec stored before the source's height was recorded is
// priced by its output's.
func (s Spec) Cost() float64 {
	if s.AudioOnly {
		return s.audioOnlyCost()
	}
	extra := s.audioEncodeCost()
	if s.Copy {
		return CopyCost + extra
	}
	fps := s.frameRateFactor()
	if s.Encoder == EncoderH264VAAPI && s.Recode == "" && s.VideoCodec == "" {
		return s.gpuEncodeCost()*fps + extra
	}
	if s.HDRReencode() {
		fourK := max(s.SourceHeight, s.Height) > fourKFrom
		band := s.hdrBand()
		var cost float64
		switch s.VideoCodec {
		case "hevc":
			switch band {
			case hdrBand4K, hdrBandUnsupported:
				cost = hdrHEVCCost4KOut
			case hdrBandQHD:
				cost = hdrHEVCCostQHD
			default:
				if fourK {
					cost = hdrHEVCCost4K
				} else {
					cost = hdrHEVCCostHD
				}
			}
		case "av1":
			switch band {
			case hdrBand4K, hdrBandUnsupported:
				cost = hdrAV1Cost4KOut
			case hdrBandQHD:
				cost = hdrAV1CostQHD
			default:
				if fourK {
					cost = hdrAV1Cost4K
				} else {
					cost = hdrAV1CostHD
				}
			}
		}
		if cost > 0 {
			if s.Prepared {
				cost *= preparedCostFactor
			}
			return cost*fps + extra
		}
	}
	if s.Recode == "av1" {
		fourK := max(s.SourceHeight, s.Height) > fourKFrom
		// An HDR copy's fallback is not tone mapped but shares the 10-bit/HDR price tier.
		hdr := s.ToneMap != "" || s.HDR != ""
		switch {
		case hdr && fourK:
			return av1Cost.toneMap4K*fps + extra
		case hdr:
			return av1Cost.toneMap*fps + extra
		case fourK:
			return av1Cost.sdr4K*fps + extra
		}
		return av1Cost.sdr*fps + extra
	}
	cost := s.encodeCost()
	if s.Prepared {
		cost *= preparedCostFactor
	}
	if s.Recode == "hevc" {
		// The encoder's work follows the output's pixels, which the x264 rows do not.
		cost += x265Extra * float64(min(s.Width*s.Height, hdPixels)) / hdPixels
	}
	return cost*fps + extra
}

// CapacityClass names the kind of re-encode whose speed a worker's capacity
// rating is learned from: prepared or live, tone mapped or not ("sdr" also
// covers HDR-preserving re-encodes), 4K or HD. A copy, a fallback re-encode or
// a provisional price has no class: its speed teaches no rating.
func (s Spec) CapacityClass() string {
	if s.AudioOnly || s.Copy || s.Recode != "" || s.Provisional() || s.Encoder != "" {
		return ""
	}
	kind, tone, size := "live", "sdr", "hd"
	if s.Prepared {
		kind = "prepared"
	}
	if s.ToneMap != "" {
		tone = "tonemap"
	}
	if max(s.SourceHeight, s.Height) > fourKFrom {
		size = "4k"
	}
	return kind + "-" + tone + "-" + size
}

// CapacityClasses lists every class CapacityClass can return, in a stable order.
func CapacityClasses() []string {
	classes := make([]string, 0, 8)
	for _, kind := range []string{"live", "prepared"} {
		for _, tone := range []string{"sdr", "tonemap"} {
			for _, size := range []string{"hd", "4k"} {
				classes = append(classes, kind+"-"+tone+"-"+size)
			}
		}
	}
	return classes
}

// The fractions are the worst Intel VAAPI saving measured on the homelab,
// rounded up: an Intel UHD 630 node saved 27.6% on 4K HDR from the start (4.066
// to 2.944 CPU-s per film-s), 11.2% on 1080p H.264 from the start (1.239 to
// 1.101), and 9.2% to 10.4% at 4K HDR restarts (worst 6.613 to 6.005);
// an Intel HD 530 node saved 15.2% on 1080p from the start and about 0% at
// restarts. The earlier one-node figures over-credited other Intel GPUs.
// A restart seeks before the input and discards frames before the cut, so it
// saves less than a run from the start. Capacity learning still lowers a worker
// whose GPU saves less.
const (
	gpuH264Fraction          = 0.89 // Intel UHD 630 node from start: 1.239 to 1.101 CPU-s/film-s (11.2%).
	gpuHEVC10Fraction        = 0.73 // Intel UHD 630 node from start: 4.066 to 2.944 CPU-s/film-s (27.6%).
	gpuRestartH264Fraction   = 1.0  // Intel HD 530 node restarts averaged 0.4% and one point was GPU slower: no discount.
	gpuRestartHEVC10Fraction = 0.91 // Intel UHD 630 node 4K restart: 6.613 to 6.005 CPU-s/film-s (9.2%).
)

// GPUCost is the price of a job decoded on the GPU from the film's start. Only
// the shapes measured end to end are discounted, and only at the price row
// they were measured at: the saving covers the picture's work, so the sound's
// price is unchanged. Every other job keeps Cost.
func (s Spec) GPUCost(profile DecodeProfile) float64 {
	return s.gpuCost(profile, gpuH264Fraction, gpuHEVC10Fraction)
}

// RestartGPUCost is the price when the GPU decodes a job that seeks before its
// input. The restart measurements found about a quarter saved on 4K HDR and a
// saving inside noise on 1080p, so only the 4K row is discounted.
func (s Spec) RestartGPUCost(profile DecodeProfile) float64 {
	return s.gpuCost(profile, gpuRestartH264Fraction, gpuRestartHEVC10Fraction)
}

func (s Spec) gpuCost(profile DecodeProfile, h264, hevc10 float64) float64 {
	fps := s.frameRateFactor()
	if s.Encoder == EncoderH264VAAPI && s.Recode == "" && s.VideoCodec == "" && !s.Copy && !s.AudioOnly {
		if profile != "" && s.GPUDecode != "" && profile == s.GPUDecode {
			return s.gpuEncodeHWDecodeCost()*fps + s.audioEncodeCost()
		}
		return s.Cost()
	}
	if s.Encoder != "" {
		return s.Cost()
	}
	fourK := max(s.SourceHeight, s.Height) > fourKFrom
	factor := 1.0
	if s.Prepared {
		factor = preparedCostFactor
	}
	switch {
	case profile == DecodeH264 && s.Recode == "" && s.VideoCodec == "" && !s.Copy && s.SourceCodec == "h264" && !fourK && s.ToneMap == "":
		return s.encodeCost()*factor*h264*fps + s.audioEncodeCost()
	case profile == DecodeHEVC10 && s.Recode == "" && s.VideoCodec == "" && !s.Copy && s.SourceCodec == "hevc" && fourK && s.ToneMap != "":
		return s.encodeCost()*factor*hevc10*fps + s.audioEncodeCost()
	}
	return s.Cost()
}

// audioEncodeCost is what encoding converted sound adds to a job, in cores,
// past what a copy's price already covers for re-encoded sound. Measured on
// a 30 s clip with the picture copied, E-AC-3 and AC-3 took about 0.5
// CPU-seconds per film minute and stereo AAC about 1.2, both inside that
// price; AAC 5.1 took about 2.5, which at real time is about 0.02 cores more
// than stereo AAC.
func (s Spec) audioEncodeCost() float64 {
	if s.AudioEncode == "aac" && s.AudioEncodeChannels >= 6 {
		return 0.02
	}
	return 0
}

// sdrToneMap4K720Cost is the conservative derived core price for software
// tone-mapping a 4K HDR source down to at most 1280×720 SDR. Software
// downscaling runs before zscale/tonemap/x264, which scale linearly with output
// pixel area while 4K HEVC decode and initial scaling stay fixed (~54% of the
// reference hard-film breakdown, and 40% on a 22.6 Mbps synthetic clip). On
// pinned FFmpeg 9.1 (Ryzen 7 7800X3D, one SMT pair), 4K HDR10 -> 720p SDR used
// 1.46 cores vs 2.16 at 1080p (-32% total, SSIM 0.9845 / PSNR 37.75 dB vs
// 1080p->tonemap->720p). Pricing at 2.8 assumes 60% fixed decode+scale on a
// hard 3.6-core film: 3.6 * (0.60 + 0.40 * (720/1080)^2) = 2.80.
const sdrToneMap4K720Cost = 2.8

// DerivedPrice reports whether the job uses a conservatively derived price
// rather than a saturated real-film measurement, so admission still enforces
// its capacity class and rehearsal guard while samples of its speed never
// settle or raise capacity ratings or clear the 1080p tone-map rehearsal guard.
func (s Spec) DerivedPrice() bool {
	return !s.AudioOnly && !s.Copy && s.Recode == "" && s.Encoder == "" && !s.HDRReencode() &&
		s.ToneMap != "" && max(s.SourceHeight, s.Height) > fourKFrom &&
		s.Width > 0 && s.Width <= 1280 && s.Height > 0 && s.Height <= 720
}

func (s Spec) encodeCost() float64 {
	fourK := max(s.SourceHeight, s.Height) > fourKFrom
	hd720Out := s.Width > 0 && s.Width <= 1280 && s.Height > 0 && s.Height <= 720
	// A re-encode made for a device is priced from its own film, in reference
	// cores: 1.36 cores for a hard 1080p SDR H.264 or HEVC film, and a hard 4K
	// HDR film tone mapped, saturated (docs/engine/workers.md), 3.43 to 3.57. A
	// codec that has not been measured is priced high on purpose, and its
	// samples teach a worker nothing (Provisional).
	if s.SourceCodec != "" {
		if s.Provisional() {
			if fourK {
				return 4.8
			}
			return 3.2
		}
		switch {
		case s.ToneMap != "" && fourK && hd720Out:
			return sdrToneMap4K720Cost
		case s.ToneMap != "" && fourK:
			return 3.6
		case s.ToneMap != "":
			return 2.0
		case fourK:
			return 1.6
		}
		return 1.4
	}
	switch {
	case s.ToneMap != "" && fourK && hd720Out:
		return sdrToneMap4K720Cost
	case s.ToneMap != "" && fourK:
		return 3.6
	case s.ToneMap != "":
		return 2.0
	case fourK:
		return 1.6
	}
	return 0.8
}

// What a job holds of a worker's memory and scratch space beside its cores. The memory classes are the measured peaks
// (ffmpeg's maxrss on the pinned image, docs/engine/workers.md) with a margin; a helper runs a whole ffmpeg with the
// full frame and filter state, so it holds a re-encode's memory, not a share of it.
const (
	MiB = int64(1) << 20
	GiB = int64(1) << 30
	// LightMemory is a copy's, its audio copied or converted, and a subtitle extraction's.
	LightMemory = 100 * MiB
	sdMemory    = 160 * MiB
	hdMemory    = 850 * MiB
	fourKMemory = 19 * GiB / 10
	// Memory classes for 10-bit HDR live-grid re-encodes with deterministic
	// encoder parallelism (x265 pools=4 for <=1080p and pools=8 above 1080p;
	// SVT-AV1 lp=2 at all sizes). Each class holds >=20% headroom above measured
	// 16-thread peak RSS on pinned FFmpeg 9.1 with realistic 4K PQ sources:
	// <=1080p: 1585 MiB (HEVC) / 1599 MiB (AV1) -> 1.9 GiB;
	// 1440p: 1933 MiB (HEVC) / 1922 MiB (AV1) -> 2.3 GiB;
	// 4K: 3019 MiB (HEVC) -> 3.6 GiB; 3128 MiB (AV1) -> 3.7 GiB.
	hdrHEVCHDMemory     = 1 * GiB
	hdrHEVC4KToHDMemory = fourKMemory
	hdrHEVCQHDMemory    = 23 * GiB / 10
	hdrHEVC4KMemory     = 36 * GiB / 10
	hdrAV1HDMemory      = 11 * GiB / 10
	hdrAV14KToHDMemory  = fourKMemory
	hdrAV1QHDMemory     = 23 * GiB / 10
	hdrAV14KMemory      = 37 * GiB / 10
	// Prepared 10-bit HDR memory classes (x265 faster CRF 23, SVT-AV1 preset 8
	// CRF 28 with lp=2), holding >=22% headroom above measured 16-thread peak
	// RSS on pinned FFmpeg 9.1:
	// HEVC (flat vs clip length; 60s verified at 1080p and 4K, short-clip at 4K->1080p/1440p):
	//   1080p src->1080p: 868 MiB (60s) -> 1.1 GiB (+30%); 4K->1080p: 1420 MiB (short clip) -> 1.9 GiB (+37%);
	//   4K->1440p: 1914 MiB (short clip) -> 2.3 GiB (+23%); 4K->4K: 3032 MiB (60s) -> 3.6 GiB (+22%).
	// AV1 (steady-state 60s–300s peaks; SVT-AV1 lookahead/TPL RSS grows past short clips until ~60s):
	//   1080p src->1080p: 1467 MiB -> 1.8 GiB (+26%); 4K->1080p: 2160 MiB -> 2.6 GiB (+23%);
	//   4K->1440p: 2669 MiB -> 3.2 GiB (+23%); 4K->4K: 4190 MiB -> 5.0 GiB (+22%).
	preparedHDRHEVCHDMemory    = 11 * GiB / 10
	preparedHDRAV1HDMemory     = 18 * GiB / 10
	preparedHDRAV14KToHDMemory = 26 * GiB / 10
	preparedHDRAV1QHDMemory    = 32 * GiB / 10
	preparedHDRAV14KMemory     = 5 * GiB
	// sdTo is the tallest source priced as SD: PAL's 576 lines. Anything taller, 720p included, is priced as 1080p.
	sdTo = 576
	// scratchSeconds is the film a job holds on disk at most: a job pauses at its 60 s lead, and a fragment or
	// segment is removed once it is joined or stored (copy.go, worker.go); 30 s more covers what ffmpeg writes past
	// the lead before the next look pauses it. Derived from the code, not measured.
	scratchSeconds = 90
	// copyCeiling prices the scratch of a copy whose file does not say its bitrate: 128 Mbit/s, the most a UHD
	// Blu-ray carries.
	copyCeiling = 128_000_000
)

// Price is the memory and the scratch space, in bytes, a job of the spec holds on a worker, or why it cannot be
// priced: a job whose price is unknown is refused, never admitted on a guess.
func (s Spec) Price() (memory, scratch int64, err error) {
	if s.AudioOnly {
		return s.audioOnlyPrice()
	}
	if s.Copy {
		bitrate := s.VideoBitrate // The whole file's, its sound included.
		if bitrate <= 0 {
			bitrate = copyCeiling
		}
		return LightMemory, bitrate / 8 * scratchSeconds, nil
	}
	if s.VideoBitrate <= 0 {
		return 0, 0, errors.New("the stream's bitrate is unknown, so the scratch space its job needs cannot be priced")
	}
	scratch = (s.VideoBitrate + s.AudioBitrate) / 8 * scratchSeconds
	if s.VideoCodec != "" {
		if !s.HDRReencode() || (s.HDR != PQ && s.HDR != HLG) {
			return 0, 0, errors.New("this HDR re-encode shape is not priced")
		}
		if s.Height <= 0 {
			return 0, 0, errors.New("the picture's height is unknown, so the memory its job needs cannot be priced")
		}
		band := s.hdrBand()
		if band == hdrBandUnsupported {
			return 0, 0, errors.New("HDR re-encodes above 2160p are not priced")
		}
		fourKSource := s.SourceHeight > fourKFrom
		switch s.VideoCodec {
		case "hevc":
			switch band {
			case hdrBand4K:
				return hdrHEVC4KMemory, scratch, nil
			case hdrBandQHD:
				return hdrHEVCQHDMemory, scratch, nil
			default:
				if fourKSource {
					return hdrHEVC4KToHDMemory, scratch, nil
				}
				if s.Prepared {
					return preparedHDRHEVCHDMemory, scratch, nil
				}
				return hdrHEVCHDMemory, scratch, nil
			}
		case "av1":
			switch band {
			case hdrBand4K:
				if s.Prepared {
					return preparedHDRAV14KMemory, scratch, nil
				}
				return hdrAV14KMemory, scratch, nil
			case hdrBandQHD:
				if s.Prepared {
					return preparedHDRAV1QHDMemory, scratch, nil
				}
				return hdrAV1QHDMemory, scratch, nil
			default:
				if fourKSource {
					if s.Prepared {
						return preparedHDRAV14KToHDMemory, scratch, nil
					}
					return hdrAV14KToHDMemory, scratch, nil
				}
				if s.Prepared {
					return preparedHDRAV1HDMemory, scratch, nil
				}
				return hdrAV1HDMemory, scratch, nil
			}
		default:
			return 0, 0, errors.New("this HDR re-encode codec is not priced")
		}
	}
	switch height := max(s.SourceHeight, s.Height); {
	case height <= 0:
		return 0, 0, errors.New("the picture's height is unknown, so the memory its job needs cannot be priced")
	case height > fourKFrom:
		return fourKMemory, scratch, nil
	case height > sdTo:
		return hdMemory, scratch, nil
	}
	return sdMemory, scratch, nil
}
