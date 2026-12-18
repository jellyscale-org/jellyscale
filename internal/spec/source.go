package spec

import "jellyscale/internal/media"

// Stream is one probed stream, as the scanner stores it.
type Stream = media.MediaStream

// Source is what is known of a file: its streams, size and keyframes.
type Source struct {
	ID, ETag     string
	Container    string
	Bitrate      int64
	Size         int64
	RunTimeTicks int64
	Streams      []Stream
	// Keyframes are the video's keyframe times in ticks, ascending, when the
	// caller loaded them. They are what a copied stream is cut on.
	Keyframes []int64
	// VideoEnd is where the last video frame ends, on the clock of Keyframes.
	VideoEnd int64
}

// Layout is how this source is cut into segments.
func (s Source) Layout(copied bool) Layout {
	if copied {
		layout, _ := s.copyLayout()
		return layout
	}
	return EncodedLayout(s.Ticks())
}

// copyLayout cuts the video, which lasts from its first keyframe to its end.
func (s Source) copyLayout() (Layout, bool) {
	if len(s.Keyframes) == 0 {
		return Layout{}, false
	}
	return CopyLayout(s.Keyframes, s.VideoEnd-s.Keyframes[0])
}

// VideoCodec is the codec of the video, or "".
func (s Source) VideoCodec() string {
	video, _ := s.video()
	return video.Codec
}

// Transfer functions ToneMap reports, which are also what the filter is given.
const (
	PQ  = "smpte2084"
	HLG = "arib-std-b67"
)

// ToneMap is the transfer function of an HDR picture that a re-encode maps to
// SDR, or "" for a picture that is left as it is. It follows the transfer the
// file declares and not the range label alone: a Dolby Vision profile 5 file
// has a base layer that is neither HDR10 nor HLG, and mapping it as PQ gives
// green and purple. A profile 8.4 file has an HLG base and is mapped as HLG.
func (s Source) ToneMap() string {
	video, _ := s.video()
	// Profile 5's base layer is no picture at all, and a Dolby Vision file
	// whose base layer is SDR is already standard range.
	if video.VideoRangeType == "DOVI" || video.VideoRangeType == "DOVIWithSDR" {
		return ""
	}
	if transfer := video.Transfer(); transfer == PQ || transfer == HLG {
		return transfer
	}
	return ""
}

// ToneMapFilter is the filter chain, for playback and chapter pictures, that turns a PQ or HLG picture into SDR BT.709,
// in software, with filters every ffmpeg build has (zscale needs libzimg,
// tonemap is ffmpeg's own). libplacebo would be faster but needs a Vulkan
// device, which a worker pod may not have. The input is declared BT.2020 as
// HDR10 and HLG are, since zscale refuses a file that leaves its primaries
// unsaid. hable keeps no state between frames, so a restarted run makes the
// frames an earlier one did; desat=0 and peak left to the frame's own side data
// do the same. npl=100 puts SDR white at 100 nits, and keeps an HLG picture's
// levels as they are.
func ToneMapFilter(transfer string) string {
	return "zscale=tin=" + transfer + ":min=bt2020nc:pin=bt2020:rin=tv:t=linear:m=bt2020nc:p=bt2020:npl=100," +
		"format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
}

// FileBitrate is the file's average bitrate, audio included, which is close
// enough for a copied stream's BANDWIDTH.
func (s Source) FileBitrate() int64 {
	if ticks := s.Ticks(); ticks > 0 {
		return int64(float64(s.Size) * 8 * ticksPerSecond / float64(ticks))
	}
	return 0
}

// Ticks is how long a transcode of this source runs: to the end of the video,
// which can come before the end of the audio and so before RunTimeTicks.
func (s Source) Ticks() int64 {
	video, _ := s.video()
	if video.DurationTicks > 0 && video.DurationTicks < s.RunTimeTicks {
		return video.DurationTicks
	}
	return s.RunTimeTicks
}

func (s Source) video() (Stream, bool) {
	for _, stream := range s.Streams {
		if stream.Type == "Video" {
			return stream, true
		}
	}
	return Stream{}, false
}

// DefaultAudio is the flagged audio stream, else the first, which is the one
// a browser plays from a file. It returns -1 when there is no audio.
func (s Source) DefaultAudio() int {
	first := -1
	for _, stream := range s.Streams {
		if stream.Type != "Audio" {
			continue
		}
		if stream.IsDefault {
			return stream.Index
		}
		if first == -1 {
			first = stream.Index
		}
	}
	return first
}

func (s Source) audio(index int) (Stream, bool) {
	for _, stream := range s.Streams {
		if stream.Type == "Audio" && stream.Index == index {
			return stream, true
		}
	}
	return Stream{}, false
}

// TextSubtitle reports whether index is a subtitle track we can extract as text.
func (s Source) TextSubtitle(index int) bool {
	for _, stream := range s.Streams {
		if stream.Type == "Subtitle" && stream.Index == index {
			return stream.IsTextSubtitleStream && !stream.Unreadable
		}
	}
	return false
}

// Stream returns the stream with this index, or nil.
func (s Source) Stream(index int) *Stream {
	for i := range s.Streams {
		if s.Streams[i].Index == index {
			return &s.Streams[i]
		}
	}
	return nil
}

// ImageSubtitle reports whether index is a bitmap track that a transcode can draw.
func (s Source) ImageSubtitle(index int) bool {
	for _, stream := range s.Streams {
		if stream.Type == "Subtitle" && stream.Index == index {
			return stream.IsImage()
		}
	}
	return false
}

// Burnable reports whether a transcode can draw subtitle track index into the
// picture: a text track, or an image one.
func (s Source) Burnable(index int) bool {
	return s.TextSubtitle(index) || s.ImageSubtitle(index)
}

// SubtitleCodec is the codec of subtitle track index, or "" if there is none.
func (s Source) SubtitleCodec(index int) string {
	for _, stream := range s.Streams {
		if stream.Type == "Subtitle" && stream.Index == index {
			return stream.Codec
		}
	}
	return ""
}

// Unreadable says whether subtitle track index is a file that was found not to
// be readable (see library.MarkUnreadable).
func (s Source) Unreadable(index int) bool {
	for _, stream := range s.Streams {
		if stream.Type == "Subtitle" && stream.Index == index {
			return stream.Unreadable
		}
	}
	return false
}

// SubtitleFingerprint is the fingerprint of the file that subtitle track index
// is, or "" for a track inside the film or one that can't be read.
func (s Source) SubtitleFingerprint(index int) string {
	for _, stream := range s.Streams {
		if stream.Type == "Subtitle" && stream.Index == index && !stream.Unreadable {
			return stream.Fingerprint
		}
	}
	return ""
}
