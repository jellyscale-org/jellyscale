package playback

import (
	"context"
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

// softPicks applies a preference to a version that already plays as it is. Each
// kind is guarded by its own explicit pick. It chooses only a declared track the
// device can have, and the answer names it as the honored track. Anything else
// keeps the default: a hint never refuses Play and never starts a picture
// conversion. A subtitle hint may be delivered as WebVTT, as an explicit pick
// is, but only while a worker can deliver it; with no worker the hint is left
// unmet rather than turning into a capacity refusal.
func (service *Service) softPicks(ctx context.Context, request Request, each *candidate) error {
	if each.refusal != "" || each.conversion != nil || request.MaxBitrate > 0 ||
		(request.PreferredAudioLanguage == "" && request.PreferredSubtitleLanguage == "") {
		return nil
	}
	trial := *each
	played, _ := defaultAudio(trial.version)
	picks := trial.picks
	if request.AudioTrackID == nil && request.Device.File.ChoosesAudio && request.PreferredAudioLanguage != "" {
		if track, ok := preferredTrack(request.Device, trial.version, played.ID, "audio", request.PreferredAudioLanguage, ""); ok {
			picks.audio = track
		}
	}
	webVTT := false
	if request.SubtitleTrackID == nil && request.PreferredSubtitleLanguage != "" {
		track, ok := preferredTrack(request.Device, trial.version, played.ID, "subtitle", request.PreferredSubtitleLanguage, "")
		if !ok {
			track, ok = preferredTrack(request.Device, trial.version, played.ID, "subtitle", request.PreferredSubtitleLanguage, "player-cannot-show")
			webVTT = ok
		}
		if ok {
			picks.subtitle = track
		}
	}
	if !picks.bind(trial.copy) {
		return nil
	}
	if _, plays := request.Device.playsAsItIs(trial.version, trial.copy, picks.audio); !plays {
		return nil
	}
	trial.picks = picks
	if webVTT {
		alive, err := service.workerAlive(ctx)
		if err != nil {
			return err
		}
		if !alive {
			return nil
		}
		trial.offerWebVTT()
		if trial.refusal != "" {
			return nil
		}
		trial.hintWebVTT = true
	}
	*each = trial
	return nil
}

// preferredTrack is the best declared track of the kind and language this device
// can be given, from getTitle's track facts and Play's device statement.
// allowedReason is the one in-file reason that still counts: a text subtitle the
// player cannot show can be delivered as WebVTT instead.
func preferredTrack(device Device, version collection.Version, defaultAudioID, kind, wanted, allowedReason string) (collection.Track, bool) {
	best, bestPriority := -1, 0
	for index, track := range version.Tracks {
		if track.Kind != kind || (kind == "audio" && (track.Commentary || track.AudioDescription)) ||
			(allowedReason == "player-cannot-show" && !track.Text) {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches {
			continue
		}
		if reason := unavailableBecause(device, version.ID, track, defaultAudioID); reason != "" && reason != allowedReason {
			continue
		}
		if best < 0 || priority < bestPriority {
			best, bestPriority = index, priority
		}
	}
	if best < 0 {
		return collection.Track{}, false
	}
	return version.Tracks[best], true
}

// languagePriority prefers an exact language to one that shares its base, and a
// full subtitle to a forced or hearing-impaired one. Lower is better; the first
// declared track wins a tie.
func languagePriority(track collection.Track, wanted string) (int, bool) {
	priority := 0
	switch {
	case wanted != "" && track.Language == wanted:
	case wanted != "" && track.Language != "" && baseLanguage(track.Language) == baseLanguage(wanted):
		priority = 2
	default:
		return 0, false
	}
	if track.Kind == "subtitle" && (track.Forced || track.HearingImpaired) {
		priority++
	}
	return priority, true
}

// baseLanguage is the ISO 639-3 code before any script or region subtag.
func baseLanguage(language string) string {
	base, _, _ := strings.Cut(language, "-")
	return base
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

// clearHintSubtitle leaves a hint's WebVTT subtitle unmet when the worker that
// could deliver it is gone by the time Play starts. The audio hint stands.
func (each *candidate) clearHintSubtitle() {
	each.picks.subtitle = collection.Track{}
	each.picks.subtitleStream = media.Track{}
	each.webVTT = nil
	each.hintWebVTT = false
}
