package spec

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Rendition kinds stored in transcode_jobs.kind.
const (
	RenditionMuxed = "muxed"
	RenditionAudio = "audio"
)

// AudioOutputVersion is the output compatibility version for independent audio
// renditions. It evolves separately from OutputVersion so audio pipeline
// changes do not invalidate muxed or video outputs.
const AudioOutputVersion = 1

// Audio-only reference-core prices and default sample rate used for alignment checks.
const (
	AudioCopyCost   = 0.02
	AudioEncodeCost = 0.05
	audioSampleRate = 48000
)

// AudioParams describes the caller-supplied inputs for an independent audio
// rendition spec.
type AudioParams struct {
	SourceID         string
	AudioIndex       int
	AudioBitrate     int64
	AudioCodecs      []string
	MaxAudioChannels int
	AudioEncode      string
	AudioChannels    int
	// CopyLayout requests the source's copied-video keyframe layout
	// (source.Layout(true)) and anchors OriginTicks to source.Keyframes[0] when
	// OriginTicks is nil. When false, NewAudioSpec uses the regular
	// EncodedLayout(source.Ticks()) when the source has a positive duration.
	CopyLayout bool
	// OriginTicks optionally pins the timeline origin (in 100 ns ticks from the
	// source clock, including an explicit 0). Nil leaves the origin unpinned so
	// workers probe the source's first video frame for regular layouts. When
	// CopyLayout is true and OriginTicks is non-nil, it must match
	// source.Keyframes[0].
	OriginTicks *int64
}

// NewAudioSpec turns validated audio parameters into an independent audio-only
// Spec whose identity depends only on its own audio output facts and effective
// segment boundary layout.
func NewAudioSpec(item string, p AudioParams, source Source) (Spec, error) {
	stream, ok := source.audio(p.AudioIndex)
	if !ok {
		return Spec{}, fmt.Errorf("source has no audio stream %d", p.AudioIndex)
	}
	var audioLayout string
	var originTicks *int64
	if p.CopyLayout {
		layout, ok := source.copyLayout()
		if !ok {
			return Spec{}, errors.New("source has no usable keyframe layout for audio")
		}
		origin := source.Keyframes[0]
		if p.OriginTicks != nil && *p.OriginTicks != origin {
			return Spec{}, fmt.Errorf("audio origin %d does not match first keyframe %d", *p.OriginTicks, origin)
		}
		audioLayout = layout.Fingerprint()
		originTicks = &origin
	} else {
		if source.Ticks() > 0 {
			audioLayout = source.Layout(false).Fingerprint()
		}
		if p.OriginTicks != nil {
			origin := *p.OriginTicks
			originTicks = &origin
		}
	}
	out := Spec{
		Item:             strings.ReplaceAll(strings.ToLower(item), "-", ""),
		Source:           p.SourceID,
		ETag:             source.ETag,
		AudioIndex:       p.AudioIndex,
		AudioOnly:        true,
		AudioLayout:      audioLayout,
		AudioOriginTicks: originTicks,
	}
	copyCap := int64(Unlimited)
	if p.AudioBitrate > 0 {
		copyCap = p.AudioBitrate * 4
	}
	copyParams := Params{
		AudioIndex:       p.AudioIndex,
		AudioCodecs:      p.AudioCodecs,
		MaxAudioChannels: p.MaxAudioChannels,
		VideoBitrate:     copyCap,
	}
	if copied, ok := source.copyAudio(copyParams); ok {
		out.AudioCopy = copied.Codec
		out.AudioBitrate = copied.BitRate
		return out, nil
	}
	codec := p.AudioEncode
	if codec == "" {
		codec = "aac"
	}
	switch codec {
	case "aac", "ac3", "eac3":
	default:
		return Spec{}, fmt.Errorf("unsupported audio encode codec %q", codec)
	}
	channels := p.AudioChannels
	if channels <= 0 {
		channels = 2
	}
	bitrate := min(p.AudioBitrate, MaxAudioBitrate)
	if bitrate <= 0 {
		bitrate = stream.BitRate
	}
	out.AudioEncode = codec
	out.AudioEncodeChannels = channels
	out.AudioBitrate = bitrate
	return out, nil
}

// AudioFrameSamples returns the nominal frame duration in samples for codec,
// used to bound audio-copy alignment checks.
func AudioFrameSamples(codec string) int64 {
	switch strings.ToLower(codec) {
	case "ac3", "eac3":
		return 1536
	case "mp3":
		return 1152
	case "flac":
		return 4096
	case "opus":
		return 960
	case "aac":
		return 1024
	default:
		return 1024
	}
}

// AudioCopyAligned reports whether a copied audio stream starting at
// audioStart is within one audio frame of videoStart (in seconds) at
// sampleRate (falling back to 48 kHz when unknown). Tracks outside this bound
// must stay muxed rather than re-encoding away fidelity.
func AudioCopyAligned(audioStart, videoStart float64, codec string, sampleRate int) bool {
	if sampleRate <= 0 {
		sampleRate = audioSampleRate
	}
	limit := float64(AudioFrameSamples(codec)) / float64(sampleRate)
	return math.Abs(audioStart-videoStart) <= limit+1e-6
}

func (s Spec) audioCodec() (codec string, channels int) {
	codec, channels = "aac", 2
	if s.AudioEncode != "" {
		codec = s.AudioEncode
	}
	if s.AudioEncodeChannels > 0 {
		channels = s.AudioEncodeChannels
	}
	return codec, channels
}

// WithAudioLayout returns a copy of s pinned to the given effective segment
// boundary layout fingerprint and explicit timeline origin (in 100 ns ticks
// from the source clock, including 0).
func (s Spec) WithAudioLayout(layout Layout, originTicks int64) Spec {
	origin := originTicks
	s.AudioLayout = layout.Fingerprint()
	s.AudioOriginTicks = &origin
	return s
}

// audioHash derives an independent audio rendition's identity solely from its
// own output facts, effective segment boundary layout, optional explicit
// timeline origin, and per-kind compatibility version, ignoring item, video,
// and subtitle fields.
func (s Spec) audioHash() string {
	var text string
	if s.AudioCopy != "" {
		text = fmt.Sprintf("av%d|audio|%s|%s|a%d|seg%d|acopy%s",
			AudioOutputVersion, s.Source, s.ETag, s.AudioIndex, SegmentSeconds, s.AudioCopy)
	} else {
		codec, channels := s.audioCodec()
		text = fmt.Sprintf("av%d|audio|%s|%s|a%d|seg%d|aenc%s%d|ab%d",
			AudioOutputVersion, s.Source, s.ETag, s.AudioIndex, SegmentSeconds, codec, channels, s.AudioBitrate)
	}
	if s.AudioLayout != "" {
		text += "|layout" + s.AudioLayout
	}
	if s.AudioOriginTicks != nil {
		text += "|orig" + strconv.FormatInt(*s.AudioOriginTicks, 10)
	}
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum[:16])
}

func (s Spec) audioOnlyCost() float64 {
	if s.AudioCopy != "" {
		return AudioCopyCost
	}
	return AudioEncodeCost + s.audioEncodeCost()
}

func (s Spec) audioOnlyPrice() (memory, scratch int64, err error) {
	bitrate := s.AudioBitrate
	if s.AudioCopy != "" && bitrate <= 0 {
		bitrate = unknownAudioBitrate
	}
	if bitrate <= 0 {
		return 0, 0, errors.New("the audio stream's bitrate is unknown, so the scratch space its job needs cannot be priced")
	}
	scratch = max(bitrate/8*scratchSeconds, MiB)
	return LightMemory, scratch, nil
}
