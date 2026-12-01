// Package media is the one description of a film's file that every part of the
// engine shares: what the probe finds in it, what is stored and what the
// playback decision reads.
//
// The JSON names are how a track is stored in a reading's tracks column.
package media

import "io"

// MediaStream is one track of a file: a video, audio or subtitle track, or an
// attachment as the probe lists it, or a subtitle file beside the film.
type MediaStream struct {
	Index int    `json:"Index"`
	Type  string `json:"Type"`

	IsDefault              bool `json:"IsDefault"`
	IsForced               bool `json:"IsForced"`
	IsHearingImpaired      bool `json:"IsHearingImpaired"`
	IsAudioDescription     bool `json:"IsAudioDescription"`
	IsCommentary           bool `json:"IsCommentary"`
	IsBeside               bool `json:"IsBeside"`
	IsExternal             bool `json:"IsExternal"`
	IsInterlaced           bool `json:"IsInterlaced"`
	IsTextSubtitleStream   bool `json:"IsTextSubtitleStream"`
	SupportsExternalStream bool `json:"SupportsExternalStream"`

	Codec        string `json:"Codec,omitempty"`
	Profile      string `json:"Profile,omitempty"`
	Language     string `json:"Language,omitempty"`
	Title        string `json:"Title,omitempty"`
	DisplayTitle string `json:"DisplayTitle,omitempty"`

	Width         int   `json:"Width,omitempty"`
	Height        int   `json:"Height,omitempty"`
	Level         int   `json:"Level,omitempty"`
	BitDepth      int   `json:"BitDepth,omitempty"`
	Channels      int   `json:"Channels,omitempty"`
	SampleRate    int   `json:"SampleRate,omitempty"`
	BitRate       int64 `json:"BitRate,omitempty"`
	DurationTicks int64 `json:"DurationTicks,omitempty"`

	AverageFrameRate   float64 `json:"AverageFrameRate,omitempty"`
	ReferenceFrameRate float64 `json:"ReferenceFrameRate,omitempty"`

	// The colour labels. ColorTransfer is sent, empty or not, for a video the probe read.
	ColorTransfer  *string `json:"ColorTransfer,omitempty"`
	VideoRange     string  `json:"VideoRange,omitempty"`
	VideoRangeType string  `json:"VideoRangeType,omitempty"`
	VideoDoViTitle string  `json:"VideoDoViTitle,omitempty"`

	// The Dolby Vision configuration and the HDR10+ flag, which a file has or
	// has not, and whose zero is a value.
	DvVersionMajor            *int  `json:"DvVersionMajor,omitempty"`
	DvVersionMinor            *int  `json:"DvVersionMinor,omitempty"`
	DvProfile                 *int  `json:"DvProfile,omitempty"`
	DvLevel                   *int  `json:"DvLevel,omitempty"`
	RpuPresentFlag            *int  `json:"RpuPresentFlag,omitempty"`
	ElPresentFlag             *int  `json:"ElPresentFlag,omitempty"`
	BlPresentFlag             *int  `json:"BlPresentFlag,omitempty"`
	DvBlSignalCompatibilityID *int  `json:"DvBlSignalCompatibilityId,omitempty"`
	Hdr10PlusPresentFlag      *bool `json:"Hdr10PlusPresentFlag,omitempty"`

	// IsImageSubtitleStream is sent for a subtitle track the probe read, true
	// for a bitmap track that can be drawn into a transcode (PGS, VobSub, DVB).
	IsImageSubtitleStream *bool `json:"IsImageSubtitleStream,omitempty"`

	// Path is a subtitle file's key in the media store, and SubPath the .sub of
	// a VobSub pair whose .idx Path is. Fingerprint identifies the version of the
	// file; FileSize and FileETag are the version of a .sup. Unreadable is a file
	// a worker found it cannot read.
	Path        string `json:"Path,omitempty"`
	SubPath     string `json:"SubPath,omitempty"`
	SubSize     int64  `json:"SubSize,omitempty"`
	Fingerprint string `json:"Fingerprint,omitempty"`
	FileSize    int64  `json:"FileSize,omitempty"`
	FileETag    string `json:"FileETag,omitempty"`
	Unreadable  bool   `json:"Unreadable,omitempty"`
	// SubETag is the version of a pair's .sub, and PairPosition which of the
	// pair's tracks this is.
	SubETag      string `json:"SubETag,omitempty"`
	PairPosition int    `json:"PairPosition,omitempty"`

	// FileName and MimeType are an attachment's, listed as a stream of type
	// Attachment.
	FileName string `json:"FileName,omitempty"`
	MimeType string `json:"MimeType,omitempty"`

	// File is where a worker put a copy of the external image track to read it
	// from. It is never stored.
	File string `json:"-"`
	// OpenAt is set by a worker for a track inside the film whose cue points
	// the scan read. For a run whose first frame is at time t (seconds on the
	// film's clock) it says when the run must open the film to read the picture
	// showing there, t if none is. Nil: the times are not known, and the run
	// opens the film a fixed time early. It is never stored.
	OpenAt func(t float64) (float64, error) `json:"-"`
	// Stored is set by a worker for a track inside the film that is stored in the
	// asset store as a file of its own, when the run begins mid-film. For
	// a run whose first frame is at time t (seconds on the film's clock) it opens
	// that file from the picture showing there, as a stream for a second input of
	// ffmpeg. The run then opens the film at its cut and no earlier. Nil: the run
	// reads the track from the film (OpenAt). It is never stored.
	Stored func(t float64) (io.ReadCloser, error) `json:"-"`
}

// Reading is the stored track form of one reading: the real picture, its audio
// and subtitle tracks, and attachments apart from them.
type Reading struct {
	Picture     MediaStream   `json:"picture"`
	Tracks      []MediaStream `json:"tracks"`
	Attachments []MediaStream `json:"attachments"`
}

// Streams is the full list the playback engine reads, in the file's order.
func (reading Reading) Streams() []MediaStream {
	streams := make([]MediaStream, 0, len(reading.Tracks)+len(reading.Attachments)+1)
	if reading.Picture.Type == "Video" {
		streams = append(streams, reading.Picture)
	}
	streams = append(streams, reading.Tracks...)
	streams = append(streams, reading.Attachments...)
	return streams
}

// IsImage says whether the stream is a bitmap subtitle track.
func (s MediaStream) IsImage() bool {
	return s.IsImageSubtitleStream != nil && *s.IsImageSubtitleStream
}

// Transfer is ffprobe's name for the stream's transfer function: smpte2084
// for PQ, arib-std-b67 for HLG. Empty when the file doesn't say, and on a
// source scanned before it was recorded.
func (s MediaStream) Transfer() string {
	if s.ColorTransfer == nil {
		return ""
	}
	return *s.ColorTransfer
}

// Ptr is a pointer to a copy of v, for the fields that are sent only when set.
func Ptr[T any](v T) *T { return &v }

// Val is what p points to, or the zero value when it points to nothing.
func Val[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
