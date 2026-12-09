package spec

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

// What an AV1 fallback costs, with headroom above the CPU its single-process SVT-AV1 4.3.0 run used per second
// of film on ffmpeg 9.1 (0.66, 0.99, 1.00 and 1.63 cores for 1080p/4K SDR and 1080p/4K HDR on 16 threads).
var av1Cost = struct{ sdr, sdr4K, toneMap, toneMap4K float64 }{1.2, 1.6, 1.8, 2.6}

// Cost is the cores the job takes from a worker, fixed by the spec alone, so
// every replica and worker reads the same number from a stored row. A re-encode
// costs what it does to its source, not to its output, which is at most
// MaxHeight lines; a spec stored before the source's height was recorded is
// priced by its output's.
func (s Spec) Cost() float64 {
	if s.Copy {
		return CopyCost
	}
	if s.Recode == "av1" {
		fourK := max(s.SourceHeight, s.Height) > fourKFrom
		// An HDR copy's fallback is not tone mapped but shares the 10-bit/HDR price tier.
		hdr := s.ToneMap != "" || s.HDR != ""
		switch {
		case hdr && fourK:
			return av1Cost.toneMap4K
		case hdr:
			return av1Cost.toneMap
		case fourK:
			return av1Cost.sdr4K
		}
		return av1Cost.sdr
	}
	cost := s.encodeCost()
	if s.Recode == "hevc" {
		// The encoder's work follows the output's pixels, which the x264 rows do not.
		cost += x265Extra * float64(min(s.Width*s.Height, hdPixels)) / hdPixels
	}
	return cost
}

func (s Spec) encodeCost() float64 {
	fourK := max(s.SourceHeight, s.Height) > fourKFrom
	// A re-encode made for a device is priced from its own film, measured on a
	// hard film: 1.36 cores for a 1080p SDR H.264 or HEVC source. A codec that
	// has not been measured is priced high on purpose, and its samples teach a
	// worker nothing (Provisional).
	if s.SourceCodec != "" {
		if s.Provisional() {
			if fourK {
				return 4.8
			}
			return 3.2
		}
		switch {
		case s.ToneMap != "" && fourK:
			return 3.2
		case s.ToneMap != "":
			return 2.0
		case fourK:
			return 1.6
		}
		return 1.4
	}
	switch {
	case s.ToneMap != "" && fourK:
		return 3.2
	case s.ToneMap != "":
		return 2.0
	case fourK:
		return 1.6
	}
	return 0.8
}
