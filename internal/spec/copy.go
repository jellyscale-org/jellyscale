package spec

import (
	"fmt"
	"slices"
	"strings"

	"jellyscale/internal/media"
)

// copyCodecs are the video codecs that are copied into fMP4 HLS, and so the
// ones the scan reads a keyframe index for.
var copyCodecs = []string{"h264", "hevc", "av1"}

// CopyCodecs lists the codecs CopyCodec accepts, for a query that selects
// the films a scan reads an index for.
func CopyCodecs() []string { return slices.Clone(copyCodecs) }

// CopyCodec reports whether a video codec (ffprobe's name) can be copied.
func CopyCodec(name string) bool { return slices.Contains(copyCodecs, name) }

// Copyable reports whether the video is in a codec that is copied.
func (s Source) Copyable() bool {
	video, ok := s.video()
	return ok && CopyCodec(video.Codec)
}

// CanCopyPicture reports whether the picture itself can be copied: a video of
// at least 2x2 in a copyable codec whose profile and range the master playlist
// can state. It is the static part of CanCopy, shared with Play's playability
// answer so a copy is never offered without keyframes or refused after it.
func (s Source) CanCopyPicture() bool {
	video, ok := s.video()
	return ok && video.Width >= 2 && video.Height >= 2 && s.Copyable() && s.codecs() != "" && s.copyableRange()
}

// CanCopy reports whether the video may be offered as it is: a copyable
// picture (CanCopyPicture) with a keyframe layout, whose picture is SDR, HDR10,
// HDR10+ or HLG, or a Dolby Vision file whose base layer is a picture of its
// own. Whether the client can show the range is for the caller to decide. A
// source scanned before the range was recorded is re-encoded until a rescan
// fills it in, and so is H.264 in HDR, which the api never offered a copy of.
func (s Source) CanCopy() bool {
	_, cut := s.copyLayout()
	return cut && s.CanCopyPicture()
}

// copyableRange is the range test of CanCopy.
func (s Source) copyableRange() bool {
	video, _ := s.video()
	_, dolbyVision := baseLayer(video)
	return video.VideoRangeType == "SDR" || dolbyVision || (video.Codec != "h264" && plainHDR(video.VideoRangeType))
}

// plainHDR is a range type of HDR that is no Dolby Vision.
func plainHDR(rangeType string) bool {
	return rangeType == "HDR10" || rangeType == "HDR10Plus" || rangeType == "HLG"
}

// canServeCopy is what a stream replica honours when a master URL asks for a
// copy: a codec that is copied, keyframes that make a playlist, and a picture
// whose range the master playlist can name: SDR, HDR10, HDR10+, HLG or a Dolby
// Vision base layer. H.264 passes in any range, so an older api replica's copy
// of an HDR film keeps playing during an upgrade. A stream replica of the
// previous release refuses plain HDR, so a rolling update replaces the stream
// replicas first (docs/running.md).
func (s Source) canServeCopy() bool {
	video, _ := s.video()
	_, cut := s.copyLayout()
	if !s.Copyable() || !cut || s.codecs() == "" {
		return false
	}
	_, dolbyVision := baseLayer(video)
	return video.Codec == "h264" || video.VideoRangeType == "SDR" || dolbyVision || plainHDR(video.VideoRangeType)
}

// baseLayer is the range type of the picture a copy of a Dolby Vision file
// sends: its base layer, which a client without Dolby Vision plays. It is false
// for any other file, for profile 5, and for profile 10 with no compatibility
// id: their base layer is no picture.
func baseLayer(v Stream) (string, bool) {
	switch v.VideoRangeType {
	case "DOVIWithHDR10", "DOVIWithEL":
		return "HDR10", true
	case "DOVIWithHDR10Plus", "DOVIWithELHDR10Plus":
		return "HDR10Plus", true
	case "DOVIWithHLG":
		return "HLG", true
	case "DOVIWithSDR":
		return "SDR", true
	case "DOVIInvalid":
		// Profile 10 reads as invalid when its compatibility id promises no
		// base layer: it is Dolby Vision alone, as profile 5 is.
		if media.Val(v.DvProfile) == 10 {
			return "", false
		}
		switch v.Transfer() {
		case PQ:
			return "HDR10", true
		case HLG:
			return "HLG", true
		}
		return "SDR", true
	}
	return "", false
}

// copiedRange is what the master playlist says of a copy: its VIDEO-RANGE and,
// for Dolby Vision, the SUPPLEMENTAL-CODECS that name the stream a client with
// Dolby Vision may play it as, as Jellyfin writes them.
func (s Source) copiedRange() (videoRange, supplemental string) {
	video, _ := s.video()
	base, dolbyVision := baseLayer(video)
	if !dolbyVision {
		base = video.VideoRangeType
	}
	videoRange = map[string]string{"HDR10": "PQ", "HDR10Plus": "PQ", "HLG": "HLG"}[base]
	if videoRange == "" {
		videoRange = "SDR"
	}
	if !dolbyVision {
		if base == "HDR10Plus" {
			supplemental = s.codecs() + "/cdm4"
		}
		return videoRange, supplemental
	}
	brand := map[int]string{1: "db1p", 4: "db4h"}[media.Val(video.DvBlSignalCompatibilityID)]
	switch {
	case video.VideoRangeType == "DOVIWithELHDR10Plus":
		supplemental = s.codecs() + "/cdm4"
	case brand != "" && strings.HasPrefix(video.VideoRangeType, "DOVIWith") && media.Val(video.DvProfile) != 7:
		supplemental = fmt.Sprintf("%s.%02d.%02d/%s", map[string]string{"hevc": "dvh1", "av1": "dav1"}[video.Codec], media.Val(video.DvProfile), media.Val(video.DvLevel), brand)
	}
	return videoRange, supplemental
}

// codecs is the RFC 6381 name of the video's codec, profile and level, which
// players use to tell whether they can decode it. It is empty for a profile
// we can't name from what ffprobe says: HEVC other than Main and Main 10, and
// AV1 other than profile 0 at 8 or 10 bits. Those are re-encoded.
func (s Source) codecs() string {
	video, _ := s.video()
	level := video.Level
	profile := strings.ToLower(video.Profile)
	switch video.Codec {
	case "h264":
		code, ok := map[string]string{"constrained baseline": "42E0", "baseline": "4200", "main": "4D00", "high": "6400",
			"high 10": "6E00", "high 4:2:2": "7A00", "high 4:4:4 predictive": "F400"}[profile]
		if !ok {
			code = "6400"
		}
		if level <= 0 {
			level = 51
		}
		return fmt.Sprintf("avc1.%s%02X", code, level)
	case "hevc":
		// Main and Main 10 as ffmpeg writes them: profile, compatibility flags,
		// level (ffprobe's number is the stream's general_level_idc) and no
		// constraint flags. The track carries the hvc1 tag (CopyCommand).
		code, ok := map[string]string{"main": "1.6", "main 10": "2.4"}[profile]
		if !ok || level <= 0 {
			return ""
		}
		return fmt.Sprintf("hvc1.%s.L%d.B0", code, level)
	case "av1":
		// Main tier; ffprobe does not report the tier.
		if profile != "main" || level < 0 || (video.BitDepth != 8 && video.BitDepth != 10) {
			return ""
		}
		return fmt.Sprintf("av01.0.%02dM.%02d", level, video.BitDepth)
	}
	return ""
}

// audioCodecString is the RFC 6381 name of an audio stream's codec in fMP4,
// which players use to tell whether they can decode it, or "" for a stream that
// is not copied: a codec we have no name for, or an AAC profile other than LC
// and the two HE ones.
func audioCodecString(audio Stream) string {
	switch audio.Codec {
	case "aac":
		return map[string]string{"lc": "mp4a.40.2", "he-aac": "mp4a.40.5", "he-aacv2": "mp4a.40.29"}[strings.ToLower(audio.Profile)]
	case "mp3":
		return "mp4a.6B"
	case "ac3":
		return "ac-3"
	case "eac3":
		return "ec-3"
	case "opus":
		return "Opus"
	case "flac":
		return "fLaC"
	}
	return ""
}

// AudioCodecList keeps the entries of a comma-separated codec list that can be
// copied, lower case and in order. A client's URL is the list's source, so
// nothing else gets through.
func AudioCodecList(list string) []string {
	var codecs []string
	for _, entry := range strings.Split(strings.ToLower(list), ",") {
		entry = strings.TrimSpace(entry)
		if audioCodecString(Stream{Codec: entry, Profile: "LC"}) != "" && !slices.Contains(codecs, entry) {
			codecs = append(codecs, entry)
		}
	}
	return codecs
}

// unknownAudioBitrate is what a track whose file doesn't say its bitrate is
// counted as: about the most a lossless 5.1 track takes. It is copied only
// under a cap this size times four, so at Auto and under no realistic quality
// menu choice.
const unknownAudioBitrate = 6_000_000

// copyAudio says whether a re-encode copies the audio the URL selects, and
// returns that stream. The decision is made from the URL's own values and the
// source, so every request for a segment reaches the same answer. The track is
// copied when the client takes its codec (AudioCodecs), it has no more channels
// than the client's limit, ffmpeg can name it in the master playlist, and it
// takes no more than a quarter of the bitrate cap and than the URL can say (maxCopiedAudioBitrate), which is the sum of the
// URL's video and audio bitrates. A copied video copies it too, then.
func (s Source) copyAudio(p Params) (Stream, bool) {
	stream, ok := s.audio(p.AudioIndex)
	if !ok || !CanCopyAudio(stream, p) {
		return Stream{}, false
	}
	return stream, true
}

// CopiesAudio says whether NewSpec copies the audio p selects, without making
// the spec.
func (s Source) CopiesAudio(p Params) bool {
	_, ok := s.copyAudio(p)
	return ok
}

// CanCopyAudio says whether the engine can copy the stream into fMP4 under p:
// the codec and profile the master playlist can name, the client's codec and
// channel limits, and the bitrate ceiling and quarter of the client's cap that
// copyAudio applies. A codec name alone is not enough.
func CanCopyAudio(stream Stream, p Params) bool {
	if !slices.Contains(p.AudioCodecs, stream.Codec) || audioCodecString(stream) == "" ||
		stream.Channels < 1 || stream.Channels > p.MaxAudioChannels || stream.BitRate > maxCopiedAudioBitrate {
		return false
	}
	bitrate := stream.BitRate
	if bitrate <= 0 {
		bitrate = unknownAudioBitrate
	}
	return bitrate <= (p.VideoBitrate+p.AudioBitrate)/4
}
