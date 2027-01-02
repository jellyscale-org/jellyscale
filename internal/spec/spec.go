// Package spec describes a transcode as a validated Spec, with the playlists and
// segment layout it implies, and holds the rules for copying a source's streams
// instead of re-encoding them. It does no I/O.
package spec

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Output settings. Changing any of these changes the segments, so the spec
// hash includes them: bump OutputVersion with any change to the ffmpeg
// settings, and old segments simply stop being found. Prepared picture copies
// have their own number below.
const (
	OutputVersion = 20
	// PreparedOutputVersion numbers the prepared picture copies, which outlive the
	// release that made them: raise it only when a finished copy would be wrong or
	// new pieces could not join a partly made one. A change to the FFmpeg they are
	// made with needs that checked by hand.
	PreparedOutputVersion = 20
	SegmentSeconds        = 4
	// Family is the encoder family; fMP4 can't splice across families.
	Family = "x264"

	// MaxHeight and MaxWidth cap the picture an H.264 SDR re-encode produces.
	MaxHeight = 1080
	MaxWidth  = 1920
	// MaxHDRHeight and MaxHDRWidth cap the picture a 10-bit HDR re-encode produces.
	MaxHDRHeight = 2160
	MaxHDRWidth  = 3840

	// Unlimited is the bitrate cap of a caller that sets none: the largest
	// 32-bit integer, which jellyfin-web sends as MaxStreamingBitrate for Auto.
	Unlimited = 2147483647
	// MaxAudioBitrate caps what the AAC encoder is asked for.
	MaxAudioBitrate = 640_000
	// maxCopiedAudioBitrate is the most a copied audio track may take:
	// lossless 5.1 at high rates, with room.
	maxCopiedAudioBitrate = 12_000_000

	ticksPerSecond = 10_000_000
)

// Params are the caller-supplied inputs a Spec is built from.
type Params struct {
	SourceID     string // compact hex
	AudioIndex   int    // -1 for none
	Subtitle     *int   // The text or image track drawn into the picture; nil for none
	VideoBitrate int64
	AudioBitrate int64
	// AudioCodecs are the codecs the device takes in fMP4 HLS, and
	// MaxAudioChannels its channel limit. They decide whether the audio is
	// copied (Source.copyAudio); empty AudioCodecs copies nothing.
	AudioCodecs      []string
	MaxAudioChannels int
	// Copy requests the source's own video instead of a re-encode; NewSpec
	// refuses it for a source that can't be copied.
	Copy bool
}

// Spec identifies one transcode output. Two requests with equal specs share
// segments and jobs. A burnt-in subtitle changes the picture, so it joins the
// hash; the field is a pointer so a spec stored before it existed reads as
// having none. Bitrate and size are the values ffmpeg will use, not the
// request's, so Auto and a 120 Mbps cap share segments. A copied stream has the
// source's own size, and a bitrate estimated from its file, none of which
// change the output; Copy does, so the two kinds never share segments.
type Spec struct {
	Item       string
	Source     string
	ETag       string
	AudioIndex int
	Subtitle   *int // Drawn into the picture; nil for none
	// SubtitleFingerprint is the fingerprint of the subtitle file when the track is one
	// beside the film, so an edited file is drawn anew.
	SubtitleFingerprint string
	VideoBitrate        int64
	AudioBitrate        int64
	Width               int
	Height              int
	// Level is the H.264 level the encode signals and the playlist names, for a
	// re-encode made for a device. 0 for a copy and a fallback of one.
	Level int
	// SourceCodec is the film's own picture codec, which prices and admits the
	// re-encode; it changes no bytes, so it is no part of the hash. "" for a
	// copy and a fallback of one.
	SourceCodec string
	// Estimated marks a re-encode whose length was not measured from the
	// picture's packets but taken from what the file says. Its last segment may
	// end early, and up to 12 s early is the film's own end, not a failure.
	// It changes no bytes of a segment, so it is no part of the hash.
	Estimated bool
	// LengthMs is the picture's own length the stream is cut over, which a
	// re-encode's last segment follows. 0 means the file's runtime. It is no
	// part of the hash: every segment but the last is the same.
	LengthMs int64
	Copy     bool
	// StripDolbyVision removes the Dolby Vision enhancement layer and RPU from
	// a copy, leaving its HDR10 base layer, for a client that shows HDR10 and
	// not the file's Dolby Vision profile. The bytes differ, so it is part of
	// the hash.
	StripDolbyVision bool
	// ToneMap is the transfer function (PQ or HLG) of an HDR source that the
	// encode maps to SDR BT.709, or "" for a picture left as it is. It comes from
	// the source and never from the URL. A copy has none: it sends the picture
	// as it is.
	ToneMap string
	// AudioCopy is the codec of the audio when it is copied, not re-encoded,
	// and "" when it is re-encoded to AAC. It is the codec's name so AC3 and
	// E-AC3 never share segments. Set with Copy, both streams are the source's own.
	AudioCopy string
	// AudioEncode is the codec converted sound is encoded to when the picture is
	// copied: "eac3", "ac3" or "aac", as the device declared over HLS, with
	// AudioEncodeChannels its channel count. "" is stereo AAC, which every
	// picture re-encode and a spec stored before this field use. The bytes
	// differ, so it is part of the hash.
	AudioEncode         string
	AudioEncodeChannels int
	// SourceHeight is the picture's height in the file, which the output's
	// Height (at most MaxHeight) hides. What a re-encode costs a worker depends
	// on it (Cost), and it is no part of the hash: the segments are the same. A
	// spec stored before it was recorded has none.
	SourceHeight int
	// SourceFrameRate is the picture's frame rate in frames per second (for
	// example 23.976, 30, 59.94). Used to scale compute costs above 30 fps; it
	// changes no bytes and is no part of the hash. Zero keeps the 1x base rate.
	SourceFrameRate float64 `json:",omitempty"`
	// GPUDecode is the VAAPI decode profile the source's picture can take, or "".
	// It changes no bytes, so it is no part of the hash. Admission reads it with
	// the profiles a worker discovered to know whether that worker will decode
	// the job on the GPU, and therefore what the job costs there. A spec stored
	// before it was recorded has none, and keeps the CPU price.
	GPUDecode DecodeProfile `json:",omitempty"`
	// Encoder selects the video encoder family for H.264 re-encodes when set
	// (for example EncoderH264VAAPI); empty keeps the CPU libx264 default.
	// Because fMP4 cannot splice across encoder families, it is part of the
	// hash.
	Encoder string `json:",omitempty"`
	// EncodeEntrypoint selects the verified hardware encode entrypoint ("full"
	// for EncSlice with B-frames, "lp" for EncSliceLP without B-frames). Empty
	// defaults to "full". Part of the hash so EncSlice and EncSliceLP outputs
	// with different reorderFrames never mix inside one rendition.
	EncodeEntrypoint string `json:",omitempty"`
	// EncodeRC selects the verified rate-control mode ("qvbr", "vbr", "cbr",
	// or "cqp") for a hardware encoder. Empty defaults to "vbr"
	// (bitrate-capped) so a viewer's data cap is never silently relaxed onto a
	// CQP-only worker. Part of the hash so rate-control modes never mix inside
	// one rendition.
	EncodeRC string `json:",omitempty"`
	// GPUVPPScale requests GPU-resident VPP scaling (scale_vaapi) when using a
	// hardware encoder. Part of the hash so software-scaled and VPP-scaled
	// outputs never mix inside one rendition.
	GPUVPPScale bool `json:",omitempty"`
	// GPUToneMap requests GPU-resident tone mapping (tonemap_vaapi) when using
	// a hardware encoder on an HDR source. Part of the hash so software
	// zscale/hable and tonemap_vaapi outputs never mix inside one rendition.
	GPUToneMap bool `json:",omitempty"`
	// Recode is the codec ("h264", "hevc" or "av1") of a copy whose keyframe index was found wrong, made again as an
	// encode of that codec, cut on the copy's own layout (CopyLayout of the index the playlist was
	// cut from), so that the player goes on with the playlist it holds. It is no
	// Copy: the picture is encoded, so the segments never share a hash with the copy's.
	Recode string
	// VideoCodec is the delivered video codec ("hevc" or "av1") of a live-grid 10-bit HDR re-encode,
	// or "" for an H.264 re-encode, copy, or copy fallback. When set, HDR names the delivered transfer
	// function (PQ or HLG), ToneMap is "", and Recode is "". It changes the output bytes and encoder
	// family, so it joins the hash.
	VideoCodec string `json:",omitempty"`
	// HDR is the transfer function (PQ or HLG) kept at 10 bits with the source's own HDR tags and no
	// tone mapping, either for an HEVC/AV1 fallback of an HDR copy (Recode != "") or for a live-grid
	// 10-bit HDR re-encode (VideoCodec != ""). "" for every 8-bit encode. Never set with ToneMap.
	HDR string
	// Copied is the hash of the copy a fallback goes on from, whose stored segments a player is sent before the
	// fallback's own. No part of the hash; "" in a fallback recorded before it was.
	Copied string `json:",omitempty"`
	// Prepared marks a rendition made ahead of any viewer for a library that asked for it (1080p SDR or 10-bit
	// HDR), encoded with the encoder's prepared preset and CRF in place of a live re-encode's: the bytes differ,
	// so it is part of the hash.
	Prepared bool `json:",omitempty"`
	// AudioOnly marks an independent audio-only rendition produced on its own
	// timeline-aligned grid. Its hash ignores video and subtitle fields and
	// uses its own output compatibility version slot (AudioOutputVersion).
	AudioOnly bool `json:",omitempty"`
	// AudioLayout is the deterministic fingerprint of the effective segment
	// boundary layout (relative starts and end) for an AudioOnly rendition.
	// It prevents incompatible segment grids (such as irregular copied-video
	// keyframes vs a regular re-encode grid) from colliding in cache or jobs
	// while keeping compatible layouts identical across video resolutions,
	// codecs, bitrates, and encoder families.
	AudioLayout string `json:",omitempty"`
	// AudioOriginTicks is the explicit timeline origin (in 100 ns ticks from
	// the source clock) that anchors an AudioOnly rendition when pinned (for
	// example, keyframes[0] of a copied video, including 0). Nil means the
	// worker probes the source's first video frame.
	AudioOriginTicks *int64 `json:",omitempty"`
}

// Per-encoder preset and CRF values for prepared renditions, which no viewer waits on.
const (
	PreparedPreset     = "faster"
	PreparedCRF        = "20"
	PreparedHEVCPreset = "faster"
	PreparedHEVCCRF    = "23"
	PreparedAV1Preset  = "8"
	PreparedAV1CRF     = "28"
)

// NewSpec turns validated parameters into the output they ask for.
func NewSpec(item string, p Params, source Source) (Spec, error) {
	video, ok := source.video()
	if !ok || video.Width < 2 || video.Height < 2 {
		return Spec{}, errors.New("source has no video to transcode")
	}
	if p.Copy {
		if !source.canServeCopy() {
			return Spec{}, errors.New("source can't be copied")
		}
		if p.Subtitle != nil {
			return Spec{}, errors.New("a copied video can't have a subtitle burnt into it")
		}
		audioBitrate, audioCopy := min(p.AudioBitrate, MaxAudioBitrate), ""
		if stream, ok := source.copyAudio(p); ok {
			audioBitrate, audioCopy = stream.BitRate, stream.Codec
		}
		return Spec{
			Item: strings.ReplaceAll(strings.ToLower(item), "-", ""), Source: p.SourceID, ETag: source.ETag,
			AudioIndex: p.AudioIndex, AudioBitrate: audioBitrate, AudioCopy: audioCopy, Width: video.Width, Height: video.Height,
			VideoBitrate: source.FileBitrate(), Copy: true,
		}, nil
	}
	if source.HasNoBaseLayerDolbyVision() {
		return Spec{}, errors.New("Dolby Vision picture has no base layer and cannot be re-encoded")
	}
	width, height := outputSize(video, p.VideoBitrate)
	subtitleFingerprint := ""
	if p.Subtitle != nil {
		subtitleFingerprint = source.SubtitleFingerprint(*p.Subtitle)
	}
	// A copied track has the source's own bitrate (0 if the file doesn't say),
	// whatever the URL says, so a change of cap that leaves the track alone
	// doesn't make new segments.
	audioBitrate, audioCopy := min(p.AudioBitrate, MaxAudioBitrate), ""
	if stream, ok := source.copyAudio(p); ok {
		audioBitrate, audioCopy = stream.BitRate, stream.Codec
	}
	return Spec{
		Item: strings.ReplaceAll(strings.ToLower(item), "-", ""), Source: p.SourceID, ETag: source.ETag,
		AudioIndex: p.AudioIndex, Subtitle: p.Subtitle, SubtitleFingerprint: subtitleFingerprint, AudioBitrate: audioBitrate, AudioCopy: audioCopy, Width: width, Height: height,
		SourceHeight:    video.Height,
		SourceFrameRate: FrameRateOf(video),
		GPUDecode:       source.DecodeProfile(),
		// Six bits per pixel per second is about what 8-bit H.264 needs at its
		// worst, so a larger cap buys nothing.
		VideoBitrate: min(p.VideoBitrate, int64(width)*int64(height)*6),
		ToneMap:      source.ToneMap(),
	}, nil
}

// CanRecode says a copy of this video codec can be made again as an encode when its index is found wrong. An
// AV1 copy goes on as AV1: an H.264 segment cannot follow an AV1 SourceBuffer (compat/captures/av1-fallback-12.4.md).
func CanRecode(codec string) bool { return codec == "h264" || codec == "hevc" || codec == "av1" }

// Recoded is the spec of the encode that stands in for a copy whose index was found wrong. It
// keeps the copy's tracks, caps its picture as every re-encode is capped, and toneMap is the
// source's (PQ, HLG or ""). An H.264 fallback maps an HDR picture to SDR; an HEVC or AV1 one keeps the
// copy's range at 10 bits instead (HDR), since the player's buffer is typed for a 10-bit codec under a
// master playlist that says PQ or HLG.
func (s Spec) Recoded(codec, toneMap string) Spec {
	sourceHeight, copied := s.Height, s.Hash()
	s.Width, s.Height = outputSize(Stream{Width: s.Width, Height: s.Height}, Unlimited)
	s.Copy, s.StripDolbyVision, s.Recode, s.SourceHeight, s.Copied = false, false, codec, sourceHeight, copied
	if codec == "h264" {
		s.ToneMap, s.HDR = toneMap, ""
	} else {
		s.ToneMap, s.HDR = "", toneMap
	}
	// A copy carries the file's bitrate, or none when the file does not say.
	budget := int64(s.Width) * int64(s.Height) * 6
	if s.VideoBitrate <= 0 || s.VideoBitrate > budget {
		s.VideoBitrate = budget
	}
	return s
}

// Framed is the re-encode made for a device: its picture at width×height,
// signalled (and named in CODECS) at H.264 level, from a picture of
// sourceCodec. The caller fits the size to the device (Fitted) and takes the
// level the output needs (LevelFor). The bitrate is capped by the output's own
// pixels.
func (s Spec) Framed(width, height, level int, sourceCodec string) Spec {
	s.Width, s.Height, s.Level, s.SourceCodec = width, height, level, sourceCodec
	if budget := int64(width) * int64(height) * SDRBitsPerPixel; s.VideoBitrate <= 0 || s.VideoBitrate > budget {
		s.VideoBitrate = budget
	}
	return s
}

// FramedHDR is the 10-bit HDR live-grid re-encode made for a device: its
// picture at width×height in videoCodec ("hevc" or "av1"), keeping transfer
// (PQ or HLG) with no tone mapping, signalled and named in CODECS at level,
// from a picture of sourceCodec. Its bitrate ceiling uses HDRBitsPerPixel.
func (s Spec) FramedHDR(width, height, level int, sourceCodec, videoCodec, transfer string) Spec {
	s.Width, s.Height, s.Level, s.SourceCodec = width, height, level, sourceCodec
	s.VideoCodec, s.HDR, s.ToneMap = videoCodec, transfer, ""
	// GPU decode is only proved for the x264 SDR / tone-mapped pipeline.
	s.GPUDecode = ""
	// Always size the bitrate ceiling from the framed HDR output's own pixels:
	// NewSpec caps VideoBitrate to MaxHeight (1080p), which would otherwise
	// under-cap 1440p and 4K HDR outputs.
	s.VideoBitrate = int64(width) * int64(height) * HDRBitsPerPixel
	return s
}

// HDRReencode reports whether the spec is a live-grid 10-bit HDR re-encode
// (non-Copy, non-Recode, with a delivered HDR codec and transfer function).
func (s Spec) HDRReencode() bool {
	return !s.Copy && s.Recode == "" && s.VideoCodec != "" && s.HDR != ""
}

// AboveHD reports whether the spec's output dimensions exceed the 1920x1080 box.
func (s Spec) AboveHD() bool {
	return s.Width > MaxWidth || s.Height > MaxHeight
}

// encoderFamily is the encoder family segment of the spec hash. Existing specs
// (VideoCodec == "" and Encoder == "") keep Family so their hash is unchanged;
// hardware-encoded H.264 and live-grid HDR specs carry their own encoder family
// so two encoders never share segments.
func (s Spec) encoderFamily() string {
	switch s.VideoCodec {
	case "":
		if s.Encoder == EncoderH264VAAPI {
			return EncoderH264VAAPI
		}
		return Family
	case "hevc":
		return "x265"
	case "av1":
		return "svtav1"
	default:
		return s.VideoCodec
	}
}

// SoundBitrate is what the spec's sound takes of a viewer's data: nothing for a
// film without sound, the track's own rate when it is copied (counted as the
// copy rule counts a track whose file gives none), else what the encoder is
// asked for.
func (s Spec) SoundBitrate() int64 {
	switch {
	case s.AudioIndex < 0:
		return 0
	case s.AudioCopy != "" && s.AudioBitrate <= 0:
		return unknownAudioBitrate
	}
	return s.AudioBitrate
}

// Provisional says a job's price is a guess rather than a measurement, so a
// sample of its speed must not teach a worker what it holds.
func (s Spec) Provisional() bool {
	if s.HDRReencode() {
		return true
	}
	return s.SourceCodec != "" && s.SourceCodec != "h264" && s.SourceCodec != "hevc"
}

// Hash names the spec in the segment store.
func (s Spec) Hash() string {
	if s.AudioOnly {
		return s.audioHash()
	}
	version := OutputVersion
	if s.Prepared {
		version = PreparedOutputVersion
	}
	text := fmt.Sprintf("v%d|%s|%s|%s|a%d|vb%d|ab%d|%dx%d|seg%d|%s",
		version, s.Item, s.Source, s.ETag, s.AudioIndex, s.VideoBitrate, s.AudioBitrate, s.Width, s.Height, SegmentSeconds, s.encoderFamily())
	if s.Subtitle != nil {
		text += fmt.Sprintf("|sub%d", *s.Subtitle)
		// Only a track beside the film has one, so the hash of a track inside
		// it is what it was before these existed.
		if s.SubtitleFingerprint != "" {
			text += "|subfile" + s.SubtitleFingerprint
		}
	}
	if s.Copy {
		text += "|copy"
	}
	if s.StripDolbyVision {
		text += "|dvbl"
	}
	if s.Recode != "" {
		text += "|recode" + s.Recode
	}
	if s.VideoCodec != "" {
		text += "|vcodec" + s.VideoCodec
	}
	if s.Level > 0 || s.VideoCodec != "" {
		text += fmt.Sprintf("|level%d", s.Level)
	}
	// Only an HDR source has one, so the hash of an SDR film is what it was.
	if s.ToneMap != "" {
		text += "|tonemap" + s.ToneMap
	}
	if s.HDR != "" {
		text += "|hdr" + s.HDR
	}
	// Only a copy has one, so the hash of a re-encoded track is what it was.
	if s.AudioCopy != "" {
		text += "|acopy" + s.AudioCopy
	}
	if s.AudioEncode != "" {
		text += fmt.Sprintf("|aenc%s%d", s.AudioEncode, s.AudioEncodeChannels)
	}
	if s.Prepared {
		text += "|prepared"
	}
	if s.Encoder != "" {
		if s.EncodeEntrypoint != "" {
			text += "|ep" + s.EncodeEntrypoint
		}
		if s.EncodeRC != "" {
			text += "|rc" + s.EncodeRC
		}
		if s.GPUVPPScale {
			text += "|gpuvpp"
		}
		if s.GPUToneMap {
			text += "|gputm"
		}
	}
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum[:16])
}

// outputSize shrinks the picture until the bitrate can carry it: about 0.04
// bits per pixel at 24 fps. Steps are common heights, and sizes are even.
// Nothing goes above MaxHeight, because software x264 at 4K needs more CPU
// than a worker usually has to keep up with playback.
func outputSize(video Stream, bitrate int64) (int, int) { return sizeUnder(video, bitrate, MaxHeight) }

// sizeUnder is outputSize with the ceiling given.
func sizeUnder(video Stream, bitrate int64, ceiling int) (int, int) {
	budget := bitrate * 25 / 24
	heights := []int{min(video.Height&^1, ceiling)}
	for _, h := range []int{2160, 1440, 1080, 720, 540, 360, 240} {
		if h < heights[0] {
			heights = append(heights, h)
		}
	}
	var width, height int
	for _, h := range heights {
		width, height = (video.Width*h/video.Height)&^1, h
		if int64(width)*int64(height) <= budget {
			break
		}
	}
	return max(width, 2), height
}

// StreamInf is what a multivariant playlist says of the spec's stream: its
// bandwidth, range, codecs, size and frame rate.
func StreamInf(spec Spec, source Source) string {
	audio := "mp4a.40.2"
	if spec.AudioCopy != "" {
		stream, _ := source.audio(spec.AudioIndex)
		audio = audioCodecString(stream)
	} else if spec.AudioEncode != "" {
		audio = audioCodecString(Stream{Codec: spec.AudioEncode, Profile: "LC"})
	}
	// A copied track whose file doesn't say its bitrate counts as the copy rule counts it.
	audioBitrate := spec.AudioBitrate
	if spec.AudioCopy != "" && audioBitrate <= 0 {
		audioBitrate = unknownAudioBitrate
	}
	return streamInf(spec, source, audio, "", audioBitrate)
}

// VideoStreamInf returns the #EXT-X-STREAM-INF attribute list for a video-only
// stream paired with an external EXT-X-MEDIA audio group.
func VideoStreamInf(spec Spec, source Source, audioCodec, audioGroup string, audioBitrate int64) string {
	return streamInf(spec, source, audioCodec, audioGroup, audioBitrate)
}

func streamInf(spec Spec, source Source, audio, audioGroup string, audioBitrate int64) string {
	rate := ""
	if video, ok := source.video(); ok {
		framerate := video.AverageFrameRate
		if spec.Level > 0 || spec.HDRReencode() {
			// A re-encode makes one frame for each frame in, so an interlaced
			// picture's field rate is no part of what the player gets.
			framerate = FrameRateOf(video)
		}
		if framerate > 0 {
			rate = ",FRAME-RATE=" + strconv.FormatFloat(framerate, 'f', 3, 64)
		}
	}
	codecs, videoRange, supplemental := "avc1.640033", "SDR", ""
	switch {
	case spec.HDRReencode():
		codecs = HDRLevelCodec(spec.VideoCodec, spec.Level)
		if r, ok := map[string]string{PQ: "PQ", HLG: "HLG"}[spec.HDR]; ok {
			videoRange = r
		}
	case spec.Copy:
		codecs = source.codecs()
		videoRange, supplemental = source.copiedRange()
	case spec.Level > 0:
		codecs = LevelCodec(spec.Level)
	}
	if supplemental != "" {
		supplemental = fmt.Sprintf(",SUPPLEMENTAL-CODECS=\"%s\"", supplemental)
	}
	codecAttr := codecs
	if audio != "" {
		codecAttr = codecs + "," + audio
	}
	groupAttr := ""
	if audioGroup != "" {
		groupAttr = fmt.Sprintf(",AUDIO=\"%s\"", audioGroup)
	}
	bandwidth := spec.VideoBitrate + audioBitrate
	return fmt.Sprintf("BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,VIDEO-RANGE=%s,CODECS=\"%s\"%s,RESOLUTION=%dx%d%s%s",
		bandwidth, bandwidth, videoRange, codecAttr, supplemental, spec.Width, spec.Height, rate, groupAttr)
}

// Playlist is a stream's complete VOD playlist, known before any segment
// exists, naming its init segment and its segments relative to itself.
func Playlist(layout Layout) string {
	var out strings.Builder
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-INDEPENDENT-SEGMENTS\n",
		int(math.Ceil(max(float64(layout.longest())/ticksPerSecond, SegmentSeconds))))
	out.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for n := range layout.Count() {
		_, length := layout.Segment(n)
		fmt.Fprintf(&out, "#EXTINF:%.6f,\n%d.mp4\n", float64(length)/ticksPerSecond, n)
	}
	out.WriteString("#EXT-X-ENDLIST\n")
	return out.String()
}
