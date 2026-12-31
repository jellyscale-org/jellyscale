package media

// SizeClass is what a list calls the picture's size: "4k", "1080p", "720p" or
// "sd", and "" where the size is unknown. One side reaching a class is enough,
// so that a picture cropped to the film's shape keeps its class.
func (p Picture) SizeClass() string {
	switch {
	case p.Width <= 0 || p.Height <= 0:
		return ""
	case p.Width >= 3600 || p.Height >= 2000:
		return "4k"
	case p.Width >= 1800 || p.Height >= 1000:
		return "1080p"
	case p.Width >= 1200 || p.Height >= 680:
		return "720p"
	}
	return "sd"
}

// WithoutDolbyVision is the range a Dolby Vision picture shows without Dolby
// Vision, "none" when no layer of it can be shown so, and "" for a picture that
// is not Dolby Vision. It reads the range type the picture is already named by.
func (p Picture) WithoutDolbyVision() string {
	if p.DolbyVision == nil {
		return ""
	}
	if !p.HasNoBaseLayerDolbyVision() {
		switch p.videoRangeType() {
		case "DOVIWithHDR10", "DOVIWithEL", "HDR10": // Plain names: compatibility 3.
			return "hdr10"
		case "DOVIWithHDR10Plus", "DOVIWithELHDR10Plus", "HDR10Plus":
			return "hdr10-plus"
		case "DOVIWithHLG", "HLG":
			return "hlg"
		case "DOVIWithSDR", "SDR":
			return "sdr"
		}
	}
	return "none"
}
