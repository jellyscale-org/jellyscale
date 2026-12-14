package spec

// DecodeProfile is the VAAPI decode path a source's picture can take. Only the
// shapes whose byte parity was measured are named: another profile, chroma
// layout or depth takes the CPU path, because the hwdownload format pair would
// change the frames under the same spec hash.
type DecodeProfile string

const (
	DecodeH264   DecodeProfile = "h264"
	DecodeHEVC   DecodeProfile = "hevc"
	DecodeHEVC10 DecodeProfile = "hevc10"
)

// DecodeProfile is the profile of the source's video stream, or "" when it is
// not one of the proved shapes. It changes no bytes and is no part of a spec's
// hash: it says how the picture is decoded, not what is made.
func (s Source) DecodeProfile() DecodeProfile {
	for _, stream := range s.Streams {
		if profile := VideoProfile(stream); profile != "" {
			return profile
		}
	}
	return ""
}

// VideoProfile is DecodeProfile of one probed stream.
func VideoProfile(video Stream) DecodeProfile {
	switch {
	case video.Codec == "h264" && video.Profile == "High" && video.BitDepth <= 8:
		return DecodeH264
	case video.Codec == "hevc" && video.Profile == "Main" && video.BitDepth <= 8:
		return DecodeHEVC
	case video.Codec == "hevc" && video.Profile == "Main 10" && video.BitDepth == 10:
		return DecodeHEVC10
	}
	return ""
}
