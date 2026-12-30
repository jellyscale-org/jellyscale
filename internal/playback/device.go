package playback

import (
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

// Device is what a player says it plays. A value it doesn't know is ignored,
// and a missing list means none.
type Device struct {
	Delivery   []string          `json:"delivery"`
	File       FileCapability    `json:"file"`
	Video      []VideoCapability `json:"video"`
	Audio      []AudioCapability `json:"audio"`
	CannotPlay []CannotPlay      `json:"cannotPlay"`
	// HLS, when given, is what the player takes over HLS in place of Video and Audio.
	HLS *HLSCapability `json:"hls"`
	// Subtitles is what the player draws from links, outside the file and HLS.
	// Omitting it means the player draws no external subtitles.
	Subtitles LinkedSubtitles `json:"subtitles"`
	// MisplacesMP4EmptyEdits is a player that reads an MP4's empty edit wrongly,
	// so plays a file whose clock starts late, or whose picture starts after its
	// sound, out of step. The server sets it from what it knows of the player; no
	// app states it.
	MisplacesMP4EmptyEdits bool `json:"-"`
}

// HLSCapability is what a player takes over HLS where it takes less than from a
// file, plus optional opt-in for separate video and audio HLS delivery.
type HLSCapability struct {
	Video         []VideoCapability `json:"video"`
	Audio         []AudioCapability `json:"audio"`
	SeparateAudio bool              `json:"separateAudio,omitempty"`
	// StreamMove is true when the player handles HTTP 409 (stream-moved /
	// reload-playlist) on a retired stream by reloading main.m3u8 and resuming
	// from its current position.
	StreamMove bool `json:"streamMove,omitempty"`
}

// supportsStreamMove says whether the player opted into in-session HLS stream
// moves (device.hls.streamMove: true).
func (device Device) supportsStreamMove() bool {
	return device.HLS != nil && device.HLS.StreamMove
}

// LinkedSubtitles are the formats a player draws from links: text and picture
// subtitles by the format's name. A value it doesn't know is ignored.
type LinkedSubtitles struct {
	ExternalText   []string `json:"externalText"`
	ExternalBitmap []string `json:"externalBitmap"`
	// UnselectedText opts into receiving per-track WebVTT links for unselected
	// deliverable text subtitles (embedded, beside, and OCR-derived) so the
	// viewer can turn one on or switch without restarting playback.
	UnselectedText bool `json:"unselectedText,omitempty"`
}

// bitmapCuesPNG is the picture subtitle format a player lists to be given a
// picture track as timed PNG cues.
const bitmapCuesPNG = "bitmap-cues-png"

// drawsBitmapCues says the player draws picture subtitles as bitmap cues.
func (device Device) drawsBitmapCues() bool {
	return slices.Contains(device.Subtitles.ExternalBitmap, bitmapCuesPNG)
}

// drawsWebVTT says the player draws text subtitles from WebVTT links.
func (device Device) drawsWebVTT() bool {
	return slices.Contains(device.Subtitles.ExternalText, "webvtt")
}

// offersUnselectedWebVTT says the player accepts per-track WebVTT links for
// unselected deliverable text subtitles.
func (device Device) offersUnselectedWebVTT() bool {
	return device.drawsWebVTT() && device.Subtitles.UnselectedText
}

// FileCapability is how the player takes a whole file.
type FileCapability struct {
	Containers           []string            `json:"containers"`
	ChoosesAudio         bool                `json:"choosesAudio"`
	SubtitlesByContainer map[string][]string `json:"subtitlesByContainer,omitempty"`
}

// showsFileSubtitle says whether the player shows a subtitle track of codec
// from inside a file of container, consulting SubtitlesByContainer. An exact
// container key wins over the wider kind covering it (mkv covers webm, mp4
// covers mov).
func (device Device) showsFileSubtitle(container, codec string) bool {
	if listed, ok := device.File.SubtitlesByContainer[container]; ok {
		return slices.Contains(listed, codec)
	}
	if wider, covered := widerKinds[container]; covered {
		return slices.Contains(device.File.SubtitlesByContainer[wider], codec)
	}
	return false
}

// VideoCapability is one kind of picture the player shows.
type VideoCapability struct {
	Codec               string   `json:"codec"`
	Profiles            []string `json:"profiles"`
	MaxLevel            int      `json:"maxLevel"`
	MaxWidth            int      `json:"maxWidth"`
	MaxHeight           int      `json:"maxHeight"`
	MaxFrameRate        float64  `json:"maxFrameRate"`
	Interlaced          bool     `json:"interlaced"`
	Ranges              []string `json:"ranges"`
	DolbyVisionProfiles []int    `json:"dolbyVisionProfiles"`
}

// AudioCapability is one kind of sound the player plays.
type AudioCapability struct {
	Codec       string `json:"codec"`
	MaxChannels int    `json:"maxChannels"`
}

// soundDidNotStart is the reason that says the player was sent a track and no
// sound began. It is also the why that names it in the answer.
const soundDidNotStart = "sound-did-not-start"

// CannotPlay is a version, or one of its audio tracks, the player failed on
// though it said it could play it. Picture says which picture failed it:
// "as-it-is" or "re-encoded", the how.picture.sent it was given, or "" for the
// film's own, which leaves the history rule to decide. Reason, for a track, may
// be soundDidNotStart; any other value, or none, is an ordinary report.
type CannotPlay struct {
	VersionID string  `json:"versionId"`
	TrackID   *string `json:"trackId"`
	Picture   string  `json:"picture"`
	Reason    string  `json:"reason,omitempty"`
}

// LearnFromUserAgent sets what the server knows of the player from its
// User-Agent. Firefox reads an MP4's empty edit in the track's timescale, not
// the movie's (Mozilla bug 2071559), so plays such a file out of step.
func (device *Device) LearnFromUserAgent(userAgent string) {
	device.MisplacesMP4EmptyEdits = strings.Contains(userAgent, "Firefox/")
}

// A frame rate stated as 60 covers a picture of 59.94 and of 60.
const frameRateSlack = 0.01

// playsAsItIs says whether the device plays the copy as it is, and the range it
// shows the picture in. It must play the chosen sound (or the default).
func (device Device) playsAsItIs(version collection.Version, found collection.Copy, sound collection.Track) (string, bool) {
	shown, why := device.fileFact(version, found, sound)
	return shown, why == ""
}

// widerKinds are the containers that cover another: a player of Matroska plays
// WebM, and a player of MP4 plays QuickTime.
var widerKinds = map[string]string{"webm": "mkv", "mov": "mp4"}

// playsContainer says whether the device lists the container, or the wider kind
// that covers it.
func (device Device) playsContainer(container string) bool {
	if slices.Contains(device.File.Containers, container) {
		return true
	}
	wider, covered := widerKinds[container]
	return covered && slices.Contains(device.File.Containers, wider)
}

// misreads says whether the player plays the file out of step: an MP4 or
// QuickTime file whose clock starts late, or whose picture starts after its
// sound.
func (device Device) misreads(found collection.Copy) bool {
	return device.MisplacesMP4EmptyEdits && (found.Container == "mp4" || found.Container == "mov") && (found.StartMs > 0 || found.PictureLate)
}

// cannot says whether the device named the version (trackID "") or one of its
// tracks as one it failed on.
func (device Device) cannot(versionID, trackID string) bool {
	return slices.ContainsFunc(device.CannotPlay, func(failed CannotPlay) bool {
		if !strings.EqualFold(failed.VersionID, versionID) {
			return false
		}
		if trackID == "" {
			return failed.TrackID == nil
		}
		return failed.TrackID != nil && strings.EqualFold(*failed.TrackID, trackID)
	})
}

// silent says whether the device reported the track as one whose sound did not
// start. Only that exact reason on that track says so.
func (device Device) silent(versionID, trackID string) bool {
	return slices.ContainsFunc(device.CannotPlay, func(failed CannotPlay) bool {
		return failed.Reason == soundDidNotStart && failed.TrackID != nil &&
			strings.EqualFold(failed.VersionID, versionID) && strings.EqualFold(*failed.TrackID, trackID)
	})
}

// failedOnReencode says whether the device named the version's re-encoded
// picture as one it failed on.
func (device Device) failedOnReencode(versionID string) bool {
	return slices.ContainsFunc(device.CannotPlay, func(failed CannotPlay) bool {
		return strings.EqualFold(failed.VersionID, versionID) && failed.TrackID == nil &&
			strings.EqualFold(failed.Picture, "re-encoded")
	})
}

func (device Device) playsAudio(track collection.Track) bool {
	return slices.ContainsFunc(device.Audio, func(audio AudioCapability) bool {
		return audio.Codec == track.Codec && track.Channels <= audio.MaxChannels
	})
}

// shows says whether this kind of picture covers the picture, and the range it
// is shown in.
func (video VideoCapability) shows(picture media.Picture) (string, bool) {
	fits := video.Codec == picture.Codec &&
		(picture.Profile == "" || slices.Contains(video.Profiles, profileName(picture.Profile))) &&
		picture.Level <= video.MaxLevel &&
		picture.Width <= video.MaxWidth && picture.Height <= video.MaxHeight &&
		picture.FrameRate <= video.MaxFrameRate+frameRateSlack &&
		(!picture.Interlaced || video.Interlaced)
	if !fits {
		return "", false
	}
	hdr := picture.HDR()
	if slices.Contains(video.Ranges, hdr) && (hdr != "dolby-vision" || slices.Contains(video.DolbyVisionProfiles, picture.DolbyVision.Profile)) {
		return hdr, true
	}
	base := baseRange(picture)
	if base != "" && slices.Contains(video.Ranges, base) {
		return base, true
	}
	return "", false
}

// baseRange is the range a screen that can't show the picture's own shows it
// in: HDR10+ as HDR10, and Dolby Vision profiles 7, 8 and 10 as their base
// layer. Profile 10.0 has no base layer, so a device that does not list
// profile 10 is not shown it.
func baseRange(picture media.Picture) string {
	if picture.DolbyVision == nil {
		if picture.HDR() == "hdr10-plus" {
			return "hdr10"
		}
		return ""
	}
	if picture.DolbyVision.Profile != 8 && picture.DolbyVision.Profile != 10 {
		// A profile 7 file's base layer is a plain HDR10 picture. The
		// enhancement layer and RPU can be dropped, leaving that base.
		if picture.DolbyVision.Profile == 7 && picture.DolbyVision.Compatibility == 6 {
			return "hdr10"
		}
		return ""
	}
	switch picture.DolbyVision.Compatibility {
	case 1:
		return "hdr10"
	case 2:
		return "sdr"
	case 4:
		return "hlg"
	}
	return ""
}

// stripsDolbyVision says the picture is a Dolby Vision profile 7 file that the
// player shows only as its base layer in shown, so the Dolby Vision layers must
// be removed before it is sent: the file's own markers would make the client
// pick a Dolby Vision decoder it cannot honour. shown is "" for no picture.
func stripsDolbyVision(picture media.Picture, shown string) bool {
	return picture.DolbyVision != nil && picture.DolbyVision.Profile == 7 &&
		shown != "" && shown != "dolby-vision"
}

// profileName is ffprobe's profile name as a statement gives it: "Main 10" is
// "main-10".
func profileName(profile string) string {
	return strings.ReplaceAll(strings.ToLower(profile), " ", "-")
}

// defaultAudio is the sound a player plays when it chooses none: the track
// inside the file marked the default, else its first.
func defaultAudio(version collection.Version) (collection.Track, bool) {
	var first *collection.Track
	for index, track := range version.Tracks {
		if track.Kind != "audio" || track.Beside {
			continue
		}
		if track.Default {
			return track, true
		}
		if first == nil {
			first = &version.Tracks[index]
		}
	}
	if first == nil {
		return collection.Track{}, false
	}
	return *first, true
}
