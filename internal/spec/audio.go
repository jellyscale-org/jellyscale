package spec

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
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

// Audio-only reference-core prices and sample rate used for alignment checks.
const (
	AudioCopyCost   = 0.02
	AudioEncodeCost = 0.05
	audioSampleRate = 48000
)

// KindOutputVersion returns the output compatibility version for kind.
func KindOutputVersion(kind string) int {
	if kind == RenditionAudio {
		return AudioOutputVersion
	}
	return OutputVersion
}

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
}

// NewAudioSpec turns validated audio parameters into an independent audio-only
// Spec whose identity depends only on its own audio output facts.
func NewAudioSpec(item string, p AudioParams, source Source) (Spec, error) {
	stream, ok := source.audio(p.AudioIndex)
	if !ok {
		return Spec{}, fmt.Errorf("source has no audio stream %d", p.AudioIndex)
	}
	out := Spec{
		Item:       strings.ReplaceAll(strings.ToLower(item), "-", ""),
		Source:     p.SourceID,
		ETag:       source.ETag,
		AudioIndex: p.AudioIndex,
		AudioOnly:  true,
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

// AudioFrameSamples returns the nominal frame duration in samples at 48 kHz
// for codec, used to bound audio-copy alignment checks.
func AudioFrameSamples(codec string) int64 {
	switch strings.ToLower(codec) {
	case "ac3", "eac3":
		return 1536
	case "opus":
		return 960
	case "aac":
		return 1024
	default:
		return 1024
	}
}

// AudioCopyAligned reports whether a copied audio stream starting at
// audioStart is within one audio frame of videoStart (in seconds). Tracks
// outside this bound must stay muxed rather than re-encoding away fidelity.
func AudioCopyAligned(audioStart, videoStart float64, codec string) bool {
	limit := float64(AudioFrameSamples(codec)) / audioSampleRate
	return math.Abs(audioStart-videoStart) <= limit+1e-6
}

// AudioOutputVersion returns the compatibility version slot used to hash this
// audio-only spec.
func (s Spec) AudioOutputVersion() int {
	if s.AudioVersion > 0 {
		return s.AudioVersion
	}
	return AudioOutputVersion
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

// audioHash derives an independent audio rendition's identity solely from its
// own output facts and per-kind compatibility version, ignoring item, video,
// and subtitle fields.
func (s Spec) audioHash() string {
	var text string
	if s.AudioCopy != "" {
		text = fmt.Sprintf("av%d|audio|%s|%s|a%d|seg%d|acopy%s",
			s.AudioOutputVersion(), s.Source, s.ETag, s.AudioIndex, SegmentSeconds, s.AudioCopy)
	} else {
		codec, channels := s.audioCodec()
		text = fmt.Sprintf("av%d|audio|%s|%s|a%d|seg%d|aenc%s%d|ab%d",
			s.AudioOutputVersion(), s.Source, s.ETag, s.AudioIndex, SegmentSeconds, codec, channels, s.AudioBitrate)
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
