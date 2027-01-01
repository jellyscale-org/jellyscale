// Package media is the description of a film's file that every part of the
// engine shares: what the probe finds in it, what is stored and what the
// playback decision reads.
//
// Reading, Picture, Track, Attachment and Chapter are the stored JSON form.
// MediaStream is the carried-over engine's in-memory form, built from a Reading
// in Reading.Streams() and never stored.
package media

import (
	"encoding/json"
	"io"
	"strings"
	"unicode"
)

const (
	transferPQ  = "smpte2084"
	transferHLG = "arib-std-b67"
	ticksPerMs  = 10_000
)

// Dolby Vision Profile 7 enhancement layer classifications.
const (
	DolbyVisionMEL     = "mel"
	DolbyVisionFEL     = "fel"
	DolbyVisionUnknown = "unknown"
)

// DolbyVision is the stored Dolby Vision configuration of a picture.
type DolbyVision struct {
	Profile       int `json:"profile"`
	Level         int `json:"level"`
	Compatibility int `json:"compatibility"`
	// EnhancementLayer classifies a Profile 7 source's enhancement layer as
	// "mel", "fel", or "unknown" from the first frame's RPU side data. It is
	// omitted for non-Profile-7 Dolby Vision and on pre-upgrade readings (where
	// empty on Profile 7 means unknown). This is a source fact only, separate
	// from transformation eligibility or playback routing.
	EnhancementLayer string `json:"enhancementLayer,omitempty"`
}

// UltraHD reports whether the picture is 4K: the size this server does not
// expect to convert while someone waits, so its 1080p copy is made ahead and kept.
func (p Picture) UltraHD() bool { return p.Width > 2560 || p.Height > 1440 }

// Picture is the stored description of a film's picture track.
type Picture struct {
	Index     int     `json:"index"`
	Codec     string  `json:"codec,omitempty"`
	Profile   string  `json:"profile,omitempty"`
	Level     int     `json:"level,omitempty"`
	Width     int     `json:"width,omitempty"`
	Height    int     `json:"height,omitempty"`
	BitDepth  int     `json:"bitDepth,omitempty"`
	FrameRate float64 `json:"frameRate,omitempty"`
	// SampleAspectRatio is the picture's pixel shape: 1 is square. A
	// re-encode fits the picture's displayed shape into the device's box, so
	// this is what keeps an anamorphic film from being stretched. A reading
	// that doesn't say has 0, read as square.
	SampleAspectRatio float64 `json:"sampleAspectRatio,omitempty"`
	Interlaced        bool    `json:"interlaced,omitempty"`
	BitRate           int64   `json:"bitrate,omitempty"`
	LengthMs          int64   `json:"lengthMs,omitempty"`
	// StartMs is where the picture starts on the file's clock, when the probe
	// said. It is stored beside the tracks, not in them.
	StartMs *int64 `json:"-"`
	// RFrameRate is ffprobe's rational r_frame_rate (such as "24000/1001"),
	// kept so transcode restarts avoid re-probing the source container.
	RFrameRate string `json:"rFrameRate,omitempty"`
	// StartTicks is the first video frame's presentation timestamp on the
	// file's clock that a transcode from the start encodes, in 100 ns ticks:
	// the first keyframe, or the first frame at or after 0 when that keyframe
	// is negative. Nil when unknown (such as readings recorded before it was
	// stored).
	StartTicks  *int64       `json:"startTicks,omitempty"`
	Transfer    string       `json:"transfer,omitempty"`
	HDR10Plus   bool         `json:"hdr10Plus,omitempty"`
	DolbyVision *DolbyVision `json:"dolbyVision,omitempty"`
}

// HasNoBaseLayerDolbyVision reports whether the picture is Dolby Vision with no
// standard SDR, HDR10, or HLG base layer (profile 5, or any Dolby Vision
// profile whose compatibility id is 0, such as profile 10.0 or 8.0).
func (p Picture) HasNoBaseLayerDolbyVision() bool {
	return p.DolbyVision != nil && (p.DolbyVision.Profile == 5 || p.DolbyVision.Compatibility == 0)
}

// HDR is the picture's high-dynamic-range kind: "dolby-vision", "hdr10-plus",
// "hdr10", "hlg" or "sdr".
func (p Picture) HDR() string {
	if p.DolbyVision != nil {
		return "dolby-vision"
	}
	switch p.Transfer {
	case transferPQ:
		if p.HDR10Plus {
			return "hdr10-plus"
		}
		return "hdr10"
	case transferHLG:
		return "hlg"
	default:
		return "sdr"
	}
}

// Stream is the engine's in-memory form of the picture.
func (p Picture) Stream() MediaStream {
	rangeType := p.videoRangeType()
	videoRange := "HDR"
	if rangeType == "SDR" || rangeType == "DOVIWithSDR" {
		videoRange = "SDR"
	}
	stream := MediaStream{
		Index:            p.Index,
		Type:             "Video",
		Codec:            p.Codec,
		Profile:          p.Profile,
		Level:            p.Level,
		Width:            p.Width,
		Height:           p.Height,
		BitDepth:         p.BitDepth,
		AverageFrameRate: p.FrameRate,
		RFrameRate:       p.RFrameRate,
		StartTicks:       p.StartTicks,
		IsInterlaced:     p.Interlaced,
		BitRate:          p.BitRate,
		DurationTicks:    p.LengthMs * ticksPerMs,
		ColorTransfer:    Ptr(p.Transfer),
		VideoRange:       videoRange,
		VideoRangeType:   rangeType,
	}
	if p.HDR10Plus {
		stream.Hdr10PlusPresentFlag = Ptr(true)
	}
	if p.DolbyVision != nil {
		stream.DvProfile = Ptr(p.DolbyVision.Profile)
		stream.DvLevel = Ptr(p.DolbyVision.Level)
		stream.DvBlSignalCompatibilityID = Ptr(p.DolbyVision.Compatibility)
	}
	return stream
}

func (p Picture) videoRangeType() string {
	fallback := transferVideoRangeType(p.Transfer, p.HDR10Plus)
	if p.DolbyVision == nil {
		return fallback
	}
	withEL, withHDR10 := "DOVIWithEL", "DOVIWithHDR10"
	if p.HDR10Plus {
		withEL, withHDR10 = "DOVIWithELHDR10Plus", "DOVIWithHDR10Plus"
	}
	switch p.DolbyVision.Profile {
	case 5:
		return "DOVI"
	case 7:
		return withEL
	case 8, 10:
		switch p.DolbyVision.Compatibility {
		case 1:
			return withHDR10
		case 2:
			return "DOVIWithSDR"
		case 3:
			return fallback
		case 4:
			return "DOVIWithHLG"
		}
	}
	return "DOVIInvalid"
}

func transferVideoRangeType(transfer string, hdr10Plus bool) string {
	switch transfer {
	case transferPQ:
		if hdr10Plus {
			return "HDR10Plus"
		}
		return "HDR10"
	case transferHLG:
		return "HLG"
	}
	return "SDR"
}

// TitleFlags reports whether a track title names the track as commentary or
// as audio description, for files that give no disposition flag for it.
// Negated forms such as "no commentary" or "non-commentary" are excluded.
func TitleFlags(title string) (commentary, audioDescription bool) {
	words := subtitleWords(title)
	for i, word := range words {
		if strings.Contains(word, "commentary") && !(i > 0 && isNegator(words[i-1])) {
			commentary = true
			break
		}
	}
	name := strings.ReplaceAll(strings.ToLower(title), "-", " ")
	return commentary,
		strings.Contains(name, "audio description") || strings.Contains(name, "audio descriptive")
}

// IsSDHTitle reports whether a subtitle track title names SDH as its own word,
// excluding negated forms such as "non-SDH", "no SDH", or "without SDH", for
// files that give no hearing-impaired disposition flag for it.
func IsSDHTitle(title string) bool {
	words := strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for i, word := range words {
		if !strings.EqualFold(word, "sdh") {
			continue
		}
		if i > 0 {
			prev := strings.ToLower(words[i-1])
			if prev == "non" || prev == "no" || prev == "without" {
				continue
			}
		}
		return true
	}
	return false
}

func subtitleWords(title string) []string {
	raw := strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	words := make([]string, len(raw))
	for i, word := range raw {
		words[i] = strings.ToLower(word)
	}
	return words
}

func isNegator(word string) bool {
	switch word {
	case "non", "no", "without", "not":
		return true
	}
	return false
}

func isInclusive(word string) bool {
	switch word {
	case "with", "including", "incl", "plus":
		return true
	}
	return false
}

func isSignsOrSongsWord(word string) bool {
	return word == "signs" || word == "songs"
}

func isDialogueWord(word string) bool {
	return word == "dialogue" || word == "dialogues" || word == "dialog"
}

// normalizeWithSlash replaces standalone "w/" with "with " so titles like
// "English w/ Signs" or "English (w/ Signs & Songs)" follow the inclusive rule.
func normalizeWithSlash(title string) string {
	runes := []rune(strings.ToLower(title))
	var b strings.Builder
	b.Grow(len(title) + 4)
	for i := 0; i < len(runes); i++ {
		if runes[i] == 'w' && i+1 < len(runes) && runes[i+1] == '/' {
			if i == 0 || (!unicode.IsLetter(runes[i-1]) && !unicode.IsDigit(runes[i-1])) {
				b.WriteString("with ")
				i++
				continue
			}
		}
		b.WriteRune(runes[i])
	}
	return b.String()
}

func isSignsCompanionWord(word string) bool {
	switch word {
	case "signs", "songs", "forced", "karaoke", "lyrics", "op", "ed", "typeset":
		return true
	}
	return false
}

// hasPlusCompound reports whether title joins another label before signs or
// songs with "+", such as "Full + Signs", "Subs + Signs", or "English + Signs",
// while allowing companions such as "Signs + Songs", "Songs + Signs",
// "Forced + Signs", "Karaoke + Signs", "Lyrics + Songs", "OP/ED + Signs", and
// "Typeset + Signs".
func hasPlusCompound(normalized string) bool {
	for i := 0; i < len(normalized); i++ {
		if normalized[i] != '+' {
			continue
		}
		left := subtitleWords(normalized[:i])
		right := subtitleWords(normalized[i+1:])
		if len(left) == 0 || len(right) == 0 || !isSignsOrSongsWord(right[0]) {
			continue
		}
		if !isSignsCompanionWord(left[len(left)-1]) {
			return true
		}
	}
	return false
}

// titleWord is one lowercased word token with its byte range in normalized and
// the parenthetical/bracket group index it belongs to (0 = outside any group).
type titleWord struct {
	text  string
	group int
	start int
	end   int
}

// parseTitleWords tokenizes normalized into titleWords while tracking byte
// spans and parenthetical/bracket group nesting.
func parseTitleWords(normalized string) []titleWord {
	var out []titleWord
	var buf strings.Builder
	depth := 0
	nextGroup := 0
	group := 0
	tokenStart := -1
	flush := func(end int) {
		if buf.Len() > 0 {
			out = append(out, titleWord{text: buf.String(), group: group, start: tokenStart, end: end})
			buf.Reset()
			tokenStart = -1
		}
	}
	for i, r := range normalized {
		switch {
		case r == '(' || r == '[':
			flush(i)
			depth++
			nextGroup++
			group = nextGroup
		case r == ')' || r == ']':
			flush(i)
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				group = 0
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if tokenStart < 0 {
				tokenStart = i
			}
			buf.WriteRune(r)
		default:
			flush(i)
		}
	}
	flush(len(normalized))
	return out
}

func spaceOnlyBetween(normalized string, a, b titleWord) bool {
	return strings.Trim(normalized[a.end:b.start], " \t") == ""
}

func joinedByConj(normalized string, prev, curr titleWord) bool {
	if prev.text == "and" {
		return true
	}
	return strings.Contains(normalized[prev.end:curr.start], "&")
}

func followedByIncluded(words []titleWord, i int) bool {
	for j := i + 1; j < len(words); j++ {
		w := words[j].text
		if w == "included" {
			return true
		}
		if w != "and" && w != "or" && !isSignsOrSongsWord(w) {
			return false
		}
	}
	return false
}

// IsSignsAndSongsTitle reports whether a subtitle track title names a
// signs-and-songs, signs-only, or songs-only track, excluding SDH tracks,
// negated or inclusive forms (such as "no signs", "with signs & songs",
// "w/ signs", "plus signs", or "signs included"), and compound full-dialogue
// titles (such as "Dialogue & Signs", "Dialogues & Signs", "Full + Signs",
// "Subtitles + Signs", "English + Signs", or "English (all text, Signs)").
func IsSignsAndSongsTitle(title string) bool {
	if IsSDHTitle(title) {
		return false
	}
	normalized := normalizeWithSlash(title)
	if hasPlusCompound(normalized) {
		return false
	}
	words := parseTitleWords(normalized)
	if len(words) == 0 {
		return false
	}

	// Track which words are covered by a leading negator/inclusor across a
	// short phrase (e.g. "with Signs and Songs", "no full dialogue").
	negated := make([]bool, len(words))
	excluded := make([]bool, len(words))
	activeNeg := false
	activeInc := false
	for i, tw := range words {
		w := tw.text
		switch {
		case isNegator(w):
			activeNeg, activeInc = true, false
			negated[i], excluded[i] = true, true
		case isInclusive(w):
			activeNeg, activeInc = false, true
			excluded[i] = true
		case activeNeg && isDialogueWord(w):
			// End dialogue negation here so "No Dialogue - Signs" still matches Signs.
			negated[i], excluded[i] = true, true
			activeNeg = false
		case activeNeg && (w == "full" || w == "complete" || isSignsOrSongsWord(w) || w == "and" || w == "or"):
			negated[i], excluded[i] = true, true
		case activeInc && (isSignsOrSongsWord(w) || w == "and" || w == "or"):
			excluded[i] = true
		default:
			activeNeg, activeInc = false, false
		}
	}

	firstSigns := -1
	signsOutside := false
	groupHasSigns := map[int]bool{}
	for i, tw := range words {
		if !isSignsOrSongsWord(tw.text) || excluded[i] || followedByIncluded(words, i) {
			continue
		}
		if firstSigns < 0 {
			firstSigns = i
		}
		if tw.group == 0 {
			signsOutside = true
		}
		groupHasSigns[tw.group] = true
	}
	if firstSigns < 0 {
		return false
	}

	for i, tw := range words {
		w := tw.text
		if negated[i] {
			continue
		}
		if w == "all" && i+1 < len(words) && words[i+1].text == "text" {
			return false
		}
		if isDialogueWord(w) {
			if i+1 < len(words) && words[i+1].text == "free" {
				continue
			}
			// Parenthetical dialogue notes after a primary signs-and-songs label
			// (e.g. "Signs & Songs (English Dialogue)" or "(for dubbed dialogue)")
			// describe the audio track the signs accompany, not full dialogue subtitles.
			if tw.group > 0 && signsOutside && !groupHasSigns[tw.group] {
				continue
			}
			return false
		}
		if w == "full" || w == "complete" {
			// "Full Signs & Songs" and "Complete Signs/Songs" (space-only before
			// signs/songs) modify the signs track; "Full & Signs", "Full (Signs &
			// Songs)", "Full / Signs", and "Full - Signs" are compounds.
			if i+1 < len(words) && isSignsOrSongsWord(words[i+1].text) && spaceOnlyBetween(normalized, tw, words[i+1]) {
				continue
			}
			// Trailing modifiers like "Songs & Signs - Complete" or "Signs & Songs [Full]"
			// stay signs-and-songs, while "Signs & Full Subtitles" and "Signs and Full" do not.
			if i > firstSigns {
				followedBySubs := i+1 < len(words) && (words[i+1].text == "subtitles" || words[i+1].text == "subs")
				if !followedBySubs && !joinedByConj(normalized, words[i-1], tw) {
					continue
				}
			}
			return false
		}
	}
	return true
}

// IsForcedTitle reports whether a subtitle track title names forced as its own
// word, excluding negated forms such as "non-forced", "no forced", or
// "without forced".
func IsForcedTitle(title string) bool {
	words := subtitleWords(title)
	for i, word := range words {
		if word == "forced" && !(i > 0 && isNegator(words[i-1])) {
			return true
		}
	}
	return false
}

// Track is one stored audio or subtitle track of a reading: inside a film, or
// from a file beside it.
type Track struct {
	Index           int    `json:"index"`
	Kind            string `json:"kind"`
	Codec           string `json:"codec,omitempty"`
	Profile         string `json:"profile,omitempty"`
	Language        string `json:"language,omitempty"`
	Title           string `json:"title,omitempty"`
	Channels        int    `json:"channels,omitempty"`
	SampleRate      int    `json:"sampleRate,omitempty"`
	BitRate         int64  `json:"bitrate,omitempty"`
	Width           int    `json:"width,omitempty"`
	Height          int    `json:"height,omitempty"`
	Text            bool   `json:"text,omitempty"`
	Image           bool   `json:"image,omitempty"`
	Default         bool   `json:"default,omitempty"`
	Forced          bool   `json:"forced,omitempty"`
	HearingImpaired bool   `json:"hearingImpaired,omitempty"`
	// HearingImpairedFromTitle records SDH inferred from a subtitle's title or
	// container name tag (such as MP4/MOV tags.name). Keeping it separate from
	// HearingImpaired preserves the container disposition flag and track IDs.
	HearingImpairedFromTitle bool   `json:"hearingImpairedFromTitle,omitempty"`
	AudioDescription         bool   `json:"audioDescription,omitempty"`
	Commentary               bool   `json:"commentary,omitempty"`
	Beside                   bool   `json:"beside,omitempty"`
	Key                      string `json:"key,omitempty"`
	Version                  string `json:"version,omitempty"`
	PartnerKey               string `json:"partnerKey,omitempty"`
	PartnerVersion           string `json:"partnerVersion,omitempty"`
	Fingerprint              string `json:"fingerprint,omitempty"`
	PairPosition             int    `json:"pairPosition,omitempty"`
	Unreadable               bool   `json:"unreadable,omitempty"`
	// Original is what the film's own Matroska file says of a sound track: true
	// when it marks it as in the original language, false when it marks it a dub,
	// nil when it says nothing. Only the file's mark is kept: what follows from it
	// is worked out when it is asked for.
	Original *bool `json:"original,omitempty"`
	// StartTicks is the first audio packet's presentation timestamp on the
	// file's clock in 100 ns ticks, matching the value checked before copying
	// an independent audio rendition. Nil when unknown (such as readings
	// recorded before it was stored).
	StartTicks *int64 `json:"startTicks,omitempty"`
}

var engineImageCodecs = map[string]string{
	"hdmv_pgs_subtitle": "PGSSUB",
	"dvd_subtitle":      "DVDSUB",
	"dvb_subtitle":      "DVBSUB",
}

// Stream is the engine's in-memory form of the track.
func (t Track) Stream() MediaStream {
	stream := MediaStream{
		Index:                t.Index,
		Codec:                t.Codec,
		Profile:              t.Profile,
		Language:             t.Language,
		Title:                t.Title,
		Channels:             t.Channels,
		SampleRate:           t.SampleRate,
		BitRate:              t.BitRate,
		Width:                t.Width,
		Height:               t.Height,
		StartTicks:           t.StartTicks,
		IsTextSubtitleStream: t.Text,
		IsDefault:            t.Default,
		IsForced:             t.Forced,
		IsHearingImpaired:    t.HearingImpaired,
		IsAudioDescription:   t.AudioDescription,
		IsCommentary:         t.Commentary,
		IsBeside:             t.Beside,
		IsExternal:           t.Beside,
		Path:                 t.Key,
		FileETag:             t.Version,
		SubPath:              t.PartnerKey,
		SubETag:              t.PartnerVersion,
		Fingerprint:          t.Fingerprint,
		PairPosition:         t.PairPosition,
		Unreadable:           t.Unreadable,
	}
	switch t.Kind {
	case "audio":
		stream.Type = "Audio"
	case "subtitle":
		stream.Type = "Subtitle"
		if engineCodec, ok := engineImageCodecs[t.Codec]; ok {
			stream.Codec = engineCodec
		}
		stream.IsImageSubtitleStream = Ptr(t.Image)
		stream.SupportsExternalStream = t.Text || t.Codec == "hdmv_pgs_subtitle" || t.Beside
	}
	return stream
}

// Attachment is one stored attachment of a reading, such as an embedded font or
// cover image.
type Attachment struct {
	Index    int    `json:"index"`
	FileName string `json:"fileName,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// Stream is the engine's in-memory form of the attachment.
func (a Attachment) Stream() MediaStream {
	return MediaStream{
		Index:    a.Index,
		Type:     "Attachment",
		FileName: a.FileName,
		MimeType: a.MimeType,
	}
}

// Chapter is a chapter's start on the file's own clock in whole milliseconds,
// and its name as the file gives it, nil for none.
type Chapter struct {
	StartMs int64   `json:"startMs"`
	Name    *string `json:"name"`
}

// Reading is the stored track form of one reading: the real picture (omitted on
// readings of files beside a film), its audio and subtitle tracks, and
// attachments apart from them.
type Reading struct {
	Picture     *Picture     `json:"picture,omitempty"`
	Tracks      []Track      `json:"tracks"`
	Attachments []Attachment `json:"attachments"`
	// StartTicks is the container's format.start_time on the file's clock in
	// 100 ns ticks (sub-millisecond precision, unlike readings.start_ms). Nil
	// when unknown (such as readings recorded before it was stored).
	StartTicks *int64 `json:"startTicks,omitempty"`
}

// MarshalJSON always writes tracks and attachments as JSON arrays, never null.
func (reading Reading) MarshalJSON() ([]byte, error) {
	type storedReading Reading
	out := storedReading(reading)
	if out.Tracks == nil {
		out.Tracks = []Track{}
	}
	if out.Attachments == nil {
		out.Attachments = []Attachment{}
	}
	return json.Marshal(out)
}

// Streams is the full list the playback engine reads, in the file's order.
func (reading Reading) Streams() []MediaStream {
	extra := 0
	if reading.Picture != nil {
		extra = 1
	}
	streams := make([]MediaStream, 0, len(reading.Tracks)+len(reading.Attachments)+extra)
	if reading.Picture != nil {
		streams = append(streams, reading.Picture.Stream())
	}
	for _, track := range reading.Tracks {
		streams = append(streams, track.Stream())
	}
	for _, attachment := range reading.Attachments {
		streams = append(streams, attachment.Stream())
	}
	return streams
}

// MediaStream is the carried-over engine's in-memory form of one stream: a
// video, audio or subtitle track, an attachment, or a subtitle file beside the
// film. It is never stored.
type MediaStream struct {
	Index int
	Type  string

	IsDefault              bool
	IsForced               bool
	IsHearingImpaired      bool
	IsAudioDescription     bool
	IsCommentary           bool
	IsBeside               bool
	IsExternal             bool
	IsInterlaced           bool
	IsTextSubtitleStream   bool
	SupportsExternalStream bool

	Codec    string
	Profile  string
	Language string
	Title    string

	Width         int
	Height        int
	Level         int
	BitDepth      int
	Channels      int
	SampleRate    int
	BitRate       int64
	DurationTicks int64

	AverageFrameRate float64
	RFrameRate       string `json:"-"`
	StartTicks       *int64 `json:"-"`

	ColorTransfer  *string
	VideoRange     string
	VideoRangeType string

	DvProfile                 *int
	DvLevel                   *int
	DvBlSignalCompatibilityID *int
	Hdr10PlusPresentFlag      *bool

	IsImageSubtitleStream *bool

	Path         string
	SubPath      string
	Fingerprint  string
	FileETag     string
	Unreadable   bool
	SubETag      string
	PairPosition int

	FileName string
	MimeType string

	// File is where a worker put a copy of the external image track to read it
	// from. It is never stored.
	File string
	// OpenAt is set by a worker for a track inside the film whose cue points
	// the scan read. For a run whose first frame is at time t (seconds on the
	// film's clock) it says when the run must open the film to read the picture
	// showing there, t if none is. Nil: the times are not known, and the run
	// opens the film a fixed time early. It is never stored.
	OpenAt func(t float64) (float64, error)
	// Stored is set by a worker for a track inside the film that is stored in the
	// asset store as a file of its own, when the run begins mid-film. For
	// a run whose first frame is at time t (seconds on the film's clock) it opens
	// that file from the picture showing there, as a stream for a second input of
	// ffmpeg. The run then opens the film at its cut and no earlier. Nil: the run
	// reads the track from the film (OpenAt). It is never stored.
	Stored func(t float64) (io.ReadCloser, error)
}

// HasNoBaseLayerDolbyVision reports whether the stream is Dolby Vision with no
// standard SDR, HDR10, or HLG base layer (profile 5, or any Dolby Vision
// profile whose compatibility id is 0, such as profile 10.0 or 8.0).
func (s MediaStream) HasNoBaseLayerDolbyVision() bool {
	return s.VideoRangeType == "DOVI" ||
		(s.DvProfile != nil && (Val(s.DvProfile) == 5 || Val(s.DvBlSignalCompatibilityID) == 0))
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
