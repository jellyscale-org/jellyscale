package playback

import (
	"slices"
	"strconv"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func (request Request) hasTrackPicks() bool {
	return request.AudioTrackID != nil || request.SubtitleTrackID != nil
}

// trackPicks keeps the public identities separate from the stream indexes of the checked copy.
type trackPicks struct {
	audio, subtitle collection.Track
	audioIndex      int
	subtitleStream  media.Track
}

func picksFor(request Request, version collection.Version) (trackPicks, bool) {
	audio, audioFound := findPick(version, request.AudioTrackID, "audio")
	subtitle, subtitleFound := findPick(version, request.SubtitleTrackID, "subtitle")
	return trackPicks{audio: audio, subtitle: subtitle}, audioFound && subtitleFound
}

func findPick(version collection.Version, id *string, kind string) (collection.Track, bool) {
	if id == nil {
		return collection.Track{}, true
	}
	index := slices.IndexFunc(version.Tracks, func(track collection.Track) bool {
		return track.ID == *id && track.Kind == kind
	})
	if index < 0 {
		return collection.Track{}, false
	}
	return version.Tracks[index], true
}

func (picks *trackPicks) bind(copy collection.Copy) bool {
	audio, audioFound := copyTrack(copy, picks.audio)
	subtitle, subtitleFound := copyTrack(copy, picks.subtitle)
	picks.audioIndex, picks.subtitleStream = audio.Index, subtitle
	return audioFound && subtitleFound
}

func copyTrack(copy collection.Copy, pick collection.Track) (media.Track, bool) {
	if pick.ID == "" {
		return media.Track{}, true
	}
	list, ordinal, split := strings.Cut(pick.ID, ".")
	index, err := strconv.Atoi(ordinal)
	if pick.Beside || !split || list != copy.TrackList || err != nil || index < 0 || index >= len(copy.Reading.Tracks) {
		return media.Track{}, false
	}
	track := copy.Reading.Tracks[index]
	return track, track.Kind == pick.Kind && !track.Beside
}

func (picks trackPicks) sound(version collection.Version) (collection.Track, bool) {
	if picks.audio.ID != "" {
		return picks.audio, true
	}
	return defaultAudio(version)
}

func (each *candidate) offerWebVTT() {
	if each.picks.subtitle.ID == "" || each.refusal != "" {
		return
	}
	track := each.picks.subtitleStream
	if !track.Text || track.Unreadable {
		each.refusal = TrackUnavailable
		return
	}
	each.webVTT = &track.Index
}
