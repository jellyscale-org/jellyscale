package playback

import (
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func (request Request) hasTrackPicks() bool {
	return request.AudioTrackID != nil || request.SubtitleTrackID != nil
}

// hasPicks says Play carries an exact choice, which is never traded for another
// version's track or rendition.
func (request Request) hasPicks() bool {
	return request.hasTrackPicks() || request.RenditionID != nil
}

// trackPicks keeps the public identities separate from the stream indexes of the checked copy.
type trackPicks struct {
	audio, subtitle collection.Track
	audioIndex      int
	subtitleStream  media.Track
	// skipOriginal keeps the file's default track in place of a marked original
	// track (for a matching preferredAudioLanguage hint, or a sound-did-not-start
	// report on the file's default track).
	skipOriginal bool
}

func picksFor(request Request, version collection.Version) (picks trackPicks, audioFound, subtitleFound bool) {
	audio, audioFound := findPick(version, request.AudioTrackID, "audio")
	subtitle, subtitleFound := findPick(version, request.SubtitleTrackID, "subtitle")
	return trackPicks{
		audio:        audio,
		subtitle:     subtitle,
		skipOriginal: !shouldUseOriginal(request, version),
	}, audioFound, subtitleFound
}

// preferredAudioSkipsOriginal reports whether a matching
// preferredAudioLanguage hint should skip the marked original track and use
// the default/hint selection path instead.
//
// On a player that cannot choose audio inside a file, skip the original only
// when the container's default track itself matches and can play in-file. On a
// player that can choose audio inside a file, skip the original when the best
// matching non-special in-file track (preferring playable tracks only when no
// HLS copy can be made, or when the playable track keeps the same language tier
// and at least the channels conversion would deliver) is not the original
// itself, including when that track needs audio conversion over HLS or keeps
// the file default without forcing a conversion.
func preferredAudioSkipsOriginal(device Device, version collection.Version, orig collection.Track, wanted string, copyable bool) bool {
	if wanted == "" {
		return false
	}
	played, hasDefault := defaultAudio(version)
	if !device.File.ChoosesAudio {
		if !hasDefault || played.ID == orig.ID || specialSound(played) {
			return false
		}
		if _, matches := languagePriority(played, wanted); !matches {
			return false
		}
		return !device.cannot(version.ID, played.ID) && device.playsAudio(played)
	}
	best, ok := bestAudioHintTrack(device, version, wanted, copyable, true)
	return ok && best.ID != orig.ID
}

// bestAudioHintTrack returns the best non-special in-file audio track matching
// wanted. When copyable is false (no HLS copy can be made without picture work
// or refusal), any playable track beats an unplayable one. When copyable is
// true, a playable track beats an unplayable one only when it keeps the same
// language tier (exact before base) and at least the channels HLS conversion
// would deliver.
func bestAudioHintTrack(device Device, version collection.Version, wanted string, copyable, includeCannot bool) (collection.Track, bool) {
	best, bestPriority, bestPlayable := -1, 0, false
	for index, track := range version.Tracks {
		if track.Kind != "audio" || track.Beside || specialSound(track) {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches {
			continue
		}
		cannot := device.cannot(version.ID, track.ID)
		if !includeCannot && cannot {
			continue
		}
		playable := !cannot && device.playsAudio(track)
		if best < 0 {
			best, bestPriority, bestPlayable = index, priority, playable
			continue
		}
		if !copyable {
			if (playable && !bestPlayable) || (playable == bestPlayable && priority < bestPriority) {
				best, bestPriority, bestPlayable = index, priority, playable
			}
			continue
		}
		if priority < bestPriority {
			best, bestPriority, bestPlayable = index, priority, playable
			continue
		}
		if priority == bestPriority && playable && !bestPlayable {
			_, wantChannels, _ := device.convertedSound(version.Tracks[best])
			if track.Channels >= min(version.Tracks[best].Channels, wantChannels) {
				best, bestPriority, bestPlayable = index, priority, playable
			}
		}
	}
	if best < 0 {
		return collection.Track{}, false
	}
	return version.Tracks[best], true
}

// audioTrackMatchesHint reports whether soundID names a declared non-special
// in-file audio track of version that matches wanted.
func audioTrackMatchesHint(version collection.Version, soundID, wanted string) bool {
	if soundID == "" || wanted == "" {
		return false
	}
	for _, track := range version.Tracks {
		if track.ID == soundID && track.Kind == "audio" && !track.Beside && !specialSound(track) {
			_, matches := languagePriority(track, wanted)
			return matches
		}
	}
	return false
}

// defaultBeatsOriginalForHint reports whether the file's non-special default
// audio track matches wanted more closely than its marked original track
// (matching beats unmet, and exact language beats base language).
func defaultBeatsOriginalForHint(version collection.Version, wanted string) bool {
	if wanted == "" {
		return false
	}
	def, hasDef := defaultAudio(version)
	if !hasDef || specialSound(def) {
		return false
	}
	defPrio, defOK := languagePriority(def, wanted)
	if !defOK {
		return false
	}
	orig, hasOrig := originalAudio(version)
	if !hasOrig || orig.ID == def.ID {
		return false
	}
	origPrio, origOK := languagePriority(orig, wanted)
	return !origOK || defPrio < origPrio
}

// defaultSkipOriginal reports whether a no-request evaluation (such as
// playability or soundKind) must keep the file's default track because the
// device reported sound-did-not-start on the default track alone.
func defaultSkipOriginal(device Device, version collection.Version) bool {
	orig, ok := originalAudio(version)
	if !ok {
		return true
	}
	if device.File.ChoosesAudio {
		return false
	}
	played, hasDefault := defaultAudio(version)
	return hasDefault && played.ID != orig.ID &&
		device.silent(version.ID, played.ID) && !device.silent(version.ID, orig.ID)
}

// shouldUseOriginal reports whether a no-pick selection for request should use
// version's marked original audio track rather than the file's default.
func shouldUseOriginal(request Request, version collection.Version) bool {
	return shouldUseOriginalWithCopy(request, version, true)
}

func shouldUseOriginalWithCopy(request Request, version collection.Version, copyable bool) bool {
	if request.AudioTrackID != nil {
		return false
	}
	orig, ok := originalAudio(version)
	if !ok {
		return false
	}
	if preferredAudioSkipsOriginal(request.Device, version, orig, request.PreferredAudioLanguage, copyable) {
		return false
	}
	return !defaultSkipOriginal(request.Device, version)
}

// originalAudio returns the non-special in-file audio track marked original
// when the version settles it. Among multiple qualifying original tracks, one
// marked default wins; else the first declared.
func originalAudio(version collection.Version) (collection.Track, bool) {
	var first *collection.Track
	for index, track := range version.Tracks {
		if track.Kind != "audio" || track.Beside || specialSound(track) ||
			track.Original == nil || !*track.Original {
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

// fileOriginalAudio returns the in-file audio track Direct Play selects for
// orig: orig itself if playable as-is on device, else the best playable
// non-special in-file track marked original or sharing orig's language. When
// orig was reported sound-did-not-start, nothing is substituted in-file so HLS
// recovery emits sound-did-not-start in how.why.
func fileOriginalAudio(device Device, version collection.Version, defaultAudioID string, orig collection.Track) (collection.Track, bool) {
	if device.silent(version.ID, orig.ID) {
		return collection.Track{}, false
	}
	if unavailableBecause(device, version.ID, "", orig, defaultAudioID) == "" {
		return orig, true
	}
	best := -1
	for index, track := range version.Tracks {
		if track.Kind != "audio" || track.Beside || specialSound(track) || track.ID == orig.ID {
			continue
		}
		sameLang := orig.Language != "" && track.Language == orig.Language
		isOrig := track.Original != nil && *track.Original
		if !sameLang && !isOrig {
			continue
		}
		if unavailableBecause(device, version.ID, "", track, defaultAudioID) != "" {
			continue
		}
		if best < 0 || (track.Default && !version.Tracks[best].Default) ||
			(track.Default == version.Tracks[best].Default && betterSound(track, version.Tracks[best])) {
			best = index
		}
	}
	if best < 0 {
		return collection.Track{}, false
	}
	return version.Tracks[best], true
}

// originalDefault selects the playable original (or same-language) in-file
// audio track for Direct Play when no explicit audio pick or matching language
// hint applies and the player can choose audio tracks inside a file. It leaves
// hintAudio false because no preferredAudioLanguage hint matched.
func originalDefault(request Request, each *candidate) {
	if each.refusal != "" || each.conversion != nil || each.picks.skipOriginal ||
		request.AudioTrackID != nil || !request.Device.File.ChoosesAudio {
		return
	}
	played, _ := defaultAudio(each.version)
	orig, ok := originalAudio(each.version)
	if !ok || orig.ID == played.ID {
		return
	}
	track, ok := fileOriginalAudio(request.Device, each.version, played.ID, orig)
	if !ok || track.ID == played.ID {
		return
	}
	picks := each.picks
	picks.audio = track
	if hintFits(request, *each, &picks) {
		each.picks = picks
	}
}

// selectedAudio returns the audio track and copy stream index for a conversion
// or prepared rendition: the explicit or hinted pick when set, else the
// non-special original in-file track when allowed, known, and present in found,
// else the file's default audio track with defaultIndex.
func selectedAudio(version collection.Version, found collection.Copy, picks trackPicks, defaultIndex int) (collection.Track, int, bool) {
	if picks.audio.ID != "" {
		return picks.audio, picks.audioIndex, true
	}
	if !picks.skipOriginal {
		if track, ok := originalAudio(version); ok {
			if stream, bound := copyTrack(found, track); bound {
				return track, stream.Index, true
			}
		}
	}
	if track, ok := defaultAudio(version); ok {
		return track, defaultIndex, true
	}
	return collection.Track{}, defaultIndex, false
}

// softPicks applies a preference to a version that plays as it is or converted
// (including capped and re-encoded playbacks). Each kind is guarded by its own
// explicit pick and checked on its own, so one hint that cannot bind never
// drops the other. It chooses only a declared track the device can have, and
// the answer names it as the honored track (including when it is the container
// default). Anything else keeps the default: a hint never refuses Play and
// never starts a picture conversion. A subtitle hint may be delivered as
// WebVTT, as an explicit pick is, but worker liveness is checked only once, on
// the chosen version.
func softPicks(request Request, each *candidate) {
	if each.refusal != "" ||
		(request.PreferredAudioLanguage == "" && request.PreferredSubtitleLanguage == "") {
		return
	}
	if each.conversion != nil {
		softPicksConverted(request, each)
		return
	}
	trial := *each
	played, hasDefault := defaultAudio(trial.version)
	if request.AudioTrackID == nil && !request.Device.File.ChoosesAudio && hasDefault && !specialSound(played) {
		_, trial.hintAudio = languagePriority(played, request.PreferredAudioLanguage)
	}
	if request.AudioTrackID == nil && request.Device.File.ChoosesAudio && request.PreferredAudioLanguage != "" {
		if track, ok := preferredAudio(request.Device, trial.version, played.ID, request.PreferredAudioLanguage); ok {
			picks := trial.picks
			picks.audio = track
			if hintFits(request, trial, &picks) {
				trial.picks = picks
				trial.hintAudio = true
			}
		}
	}
	if request.SubtitleTrackID == nil && request.PreferredSubtitleLanguage != "" {
		if track, webVTT, ok := preferredSubtitle(request.Device, trial.version, trial.copy, trial.bitmap, played.ID, request.PreferredSubtitleLanguage, true); ok {
			picks := trial.picks
			picks.subtitle = track
			if hintFits(request, trial, &picks) {
				trial.picks = picks
				trial.hintSubtitle = true
				if webVTT {
					offered := trial
					offered.refusal = ""
					offered.offerWebVTT()
					if offered.refusal == "" {
						trial = offered
						trial.hintWebVTT = true
					} else {
						trial.clearHintSubtitle()
					}
				}
			}
		}
	}
	*each = trial
}

// softPicksConverted applies soft language hints to a converted or re-encoded
// HLS candidate, where the server muxes audio and serves external subtitles.
func softPicksConverted(request Request, each *candidate) {
	trial := *each
	if request.AudioTrackID == nil && request.PreferredAudioLanguage != "" {
		if track, ok := preferredConvertedAudio(request.Device, trial.version, trial.copy, request.PreferredAudioLanguage); ok {
			picks := trial.picks
			picks.audio = track
			if picks.bind(trial.copy) {
				trial.picks = picks
				trial.hintAudio = true
			}
		}
	}
	if request.SubtitleTrackID == nil && request.PreferredSubtitleLanguage != "" {
		if track, webVTT, ok := preferredConvertedSubtitle(request.Device, trial.version, trial.copy, trial.bitmap, request.PreferredSubtitleLanguage, true); ok {
			picks := trial.picks
			picks.subtitle = track
			if picks.bind(trial.copy) {
				trial.picks = picks
				trial.hintSubtitle = true
				if webVTT {
					offered := trial
					offered.refusal = ""
					offered.offerWebVTT()
					if offered.refusal == "" {
						trial = offered
						trial.hintWebVTT = true
					} else {
						trial.clearHintSubtitle()
					}
				}
			}
		}
	}
	*each = trial
}

func preferredConvertedAudio(device Device, version collection.Version, copy collection.Copy, wanted string) (collection.Track, bool) {
	best, bestPriority, bestPlayable := -1, 0, false
	for index, track := range version.Tracks {
		if track.Kind != "audio" || specialSound(track) || track.Beside {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches || device.cannot(version.ID, track.ID) {
			continue
		}
		stream, ok := copyTrack(copy, track)
		playable := ok && device.canCopyAudioOverHLS(stream.Stream(), track)
		if best < 0 || priority < bestPriority {
			best, bestPriority, bestPlayable = index, priority, playable
			continue
		}
		if priority == bestPriority {
			switch {
			case playable && !bestPlayable:
				_, wantChannels, _ := device.convertedSound(version.Tracks[best])
				if track.Channels >= min(version.Tracks[best].Channels, wantChannels) {
					best, bestPriority, bestPlayable = index, priority, playable
				}
			case playable && bestPlayable:
				if betterSound(track, version.Tracks[best]) {
					best, bestPriority, bestPlayable = index, priority, playable
				}
			}
		}
	}
	if best < 0 {
		return collection.Track{}, false
	}
	return version.Tracks[best], true
}

func webVTTDeliverable(device Device, copy collection.Copy, track collection.Track) bool {
	if !track.Text || !device.drawsWebVTT() {
		return false
	}
	stream, ok := copyTrack(copy, track)
	return ok && stream.Text && !stream.Unreadable
}

func preferredConvertedSubtitle(device Device, version collection.Version, copy collection.Copy, bitmap map[string]int, wanted string, allowWebVTT bool) (collection.Track, bool, bool) {
	best, bestPriority := -1, 0
	for index, track := range version.Tracks {
		if track.Kind != "subtitle" || track.Beside || commentarySubtitle(track) {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches {
			continue
		}
		_, cues := bitmap[track.ID]
		if !cues && (!allowWebVTT || !webVTTDeliverable(device, copy, track)) {
			continue
		}
		if best < 0 || priority < bestPriority {
			best, bestPriority = index, priority
		}
	}
	if best < 0 {
		return collection.Track{}, false, false
	}
	track := version.Tracks[best]
	_, cues := bitmap[track.ID]
	return track, !cues, true
}

// hintFits says whether one hint's pick binds to the checked copy and the
// version still plays as it is with that pick (honoring picks.skipOriginal).
func hintFits(request Request, each candidate, picks *trackPicks) bool {
	if !picks.bind(each.copy) {
		return false
	}
	_, why := request.Device.fileFor(each.version, each.copy, *picks)
	return why == ""
}

// preferredAudio is the best declared audio track of the language this device
// can play, from getTitle's track facts and Play's device statement.
func preferredAudio(device Device, version collection.Version, defaultAudioID, wanted string) (collection.Track, bool) {
	best, bestPriority := -1, 0
	for index, track := range version.Tracks {
		if track.Kind != "audio" || specialSound(track) {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches {
			continue
		}
		if unavailableBecause(device, version.ID, "", track, defaultAudioID) != "" {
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

// specialSound keeps a commentary or audio-description track out of an audio
// hint. Published flags decide; the title is the fallback for a file read
// before the reader published those flags.
func specialSound(track collection.Track) bool {
	commentary, audioDescription := media.TitleFlags(track.Title)
	return track.Commentary || track.AudioDescription || commentary || audioDescription
}

// commentarySubtitle keeps a commentary subtitle track out of automatic
// subtitle selection. Published flags decide; the title is the fallback for a
// file read before the reader published that flag.
func commentarySubtitle(track collection.Track) bool {
	commentary, _ := media.TitleFlags(track.Title)
	return track.Commentary || commentary
}

// preferredSubtitle ranks every declared deliverable non-commentary subtitle
// of the language by languagePriority before choosing how it is delivered: a
// readable text subtitle the player cannot show joins that same ranking as a
// WebVTT candidate when allowWebVTT is true, and a readable picture subtitle
// joins as a bitmap-cues candidate when the app declares bitmap-cue support,
// so an exact language never loses to a base-language in-file track and an
// unreadable text track never blocks a deliverable picture subtitle.
func preferredSubtitle(device Device, version collection.Version, copy collection.Copy, bitmap map[string]int, defaultAudioID, wanted string, allowWebVTT bool) (collection.Track, bool, bool) {
	best, bestPriority := -1, 0
	for index, track := range version.Tracks {
		if track.Kind != "subtitle" || commentarySubtitle(track) {
			continue
		}
		if stream, ok := copyTrack(copy, track); !ok || stream.Unreadable {
			continue
		}
		priority, matches := languagePriority(track, wanted)
		if !matches {
			continue
		}
		_, cues := bitmap[track.ID]
		if !cues {
			reason := unavailableBecause(device, version.ID, copy.Container, track, defaultAudioID)
			if reason != "" && (reason != "player-cannot-show" || !allowWebVTT || !webVTTDeliverable(device, copy, track)) {
				continue
			}
		}
		if best < 0 || priority < bestPriority {
			best, bestPriority = index, priority
		}
	}
	if best < 0 {
		return collection.Track{}, false, false
	}
	track := version.Tracks[best]
	_, cues := bitmap[track.ID]
	webVTT := !cues && unavailableBecause(device, version.ID, copy.Container, track, defaultAudioID) == "player-cannot-show"
	return track, webVTT, true
}

// languagePriority prefers an exact language to one that shares its base, and
// for subtitles within each language tier prefers plain full dialogue, then
// hearing-impaired (SDH), then title-word forced or signs-and-songs, then
// disposition-flagged forced, preferring text over picture subtitles within
// the same language and kind. Lower is better; the first declared track wins
// a tie.
func languagePriority(track collection.Track, wanted string) (int, bool) {
	priority := 0
	switch {
	case wanted != "" && track.Language == wanted:
	case wanted != "" && track.Language != "" && baseLanguage(track.Language) == baseLanguage(wanted):
		priority = 8
	default:
		return 0, false
	}
	if track.Kind == "subtitle" {
		switch {
		case track.Forced:
			priority += 6
		case media.IsSignsAndSongsTitle(track.Title) || media.IsForcedTitle(track.Title):
			priority += 4
		case track.HearingImpaired:
			priority += 2
		}
		if !track.Text {
			priority++
		}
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
	switch {
	case index >= 0:
		return version.Tracks[index], true
	case kind == "subtitle":
		return derivedPick(version, *id)
	}
	return collection.Track{}, false
}

// derivedPick is the text track read from a picture subtitle of the version. No
// version lists it among its tracks: it is made from the picture subtitle, so an
// id that names none the version's subtitles give is not found, and a pick of
// one is never stored as a track.
func derivedPick(version collection.Version, id string) (collection.Track, bool) {
	for _, source := range version.Tracks {
		if derived, ok := collection.DerivedTrack(source); ok && derived.ID == id {
			return derived, true
		}
	}
	return collection.Track{}, false
}

func (picks *trackPicks) bind(copy collection.Copy) bool {
	audioFound, subtitleFound := picks.bindChecked(copy)
	return audioFound && subtitleFound
}

func (picks *trackPicks) bindChecked(copy collection.Copy) (audioFound, subtitleFound bool) {
	audio, audioFound := copyTrack(copy, picks.audio)
	subtitle, subtitleFound := copyTrack(copy, picks.subtitle)
	picks.audioIndex, picks.subtitleStream = audio.Index, subtitle
	return audioFound, subtitleFound
}

func copyTrack(copy collection.Copy, pick collection.Track) (media.Track, bool) {
	if pick.ID == "" {
		return media.Track{}, true
	}
	if pick.Beside {
		// A file beside the film has a list of its own; only a text subtitle in one
		// is delivered.
		return copy.Besides.TextTrack(pick.ID)
	}
	list, index, _, ok := collection.ParseTrackID(pick.ID)
	if !ok || list != copy.TrackList || index >= len(copy.Reading.Tracks) {
		return media.Track{}, false
	}
	// The stream of a derived pick is the picture subtitle it is read from.
	track := copy.Reading.Tracks[index]
	return track, track.Kind == pick.Kind && !track.Beside
}

// copyHolding is the place of the earliest copy of a version that is there and
// has every track picked, -1 when none has. A file beside the film is beside one
// copy of it, so a pick of one plays from that copy, whichever comes first.
func copyHolding(copies []collection.Copy, versionID string, picks trackPicks) int {
	return slices.IndexFunc(copies, func(found collection.Copy) bool {
		return found.VersionID == versionID && !found.Held && picks.bind(found)
	})
}

func (picks trackPicks) sound(version collection.Version) (collection.Track, bool) {
	if picks.audio.ID != "" {
		return picks.audio, true
	}
	return defaultAudio(version)
}

// webVTTCarries says the picked subtitle can be sent as WebVTT: a text subtitle
// as it is, or a picture subtitle as the text read from it, from a stream that
// was not unreadable when the film was read. An image a player may show from the
// file is not text, which is why a copy of the picture can fall short of the file.
func (picks trackPicks) webVTTCarries() bool {
	stream := picks.subtitleStream
	if picks.subtitle.Derived {
		return stream.Image && !stream.Unreadable
	}
	return stream.Text && !stream.Unreadable
}

func (each *candidate) offerWebVTT() {
	if each.picks.subtitle.ID == "" || each.refusal != "" {
		return
	}
	if _, cues := each.bitmap[each.picks.subtitle.ID]; cues {
		// Cues are read once and served from the store, never for this Play alone.
		return
	}
	if !each.carriesSubtitle() {
		each.refuseTrack("subtitle", each.picks.subtitle.ID)
		switch {
		case each.picks.subtitleStream.Unreadable:
			each.cause = subtitleUnreadable
		case !each.picks.subtitle.Derived && each.picks.subtitle.Image:
			each.cause = subtitleBitmapUnsupported
		case !each.drawsWebVTT:
			each.cause = subtitleWebVTTUnsupported
		default:
			each.cause = subtitleNotWebVTT
		}
		return
	}
	track := each.picks.subtitleStream
	each.webVTT = &track.Index
}

// clearHintAudio leaves a hint's audio unmet when it cannot be delivered
// without refusing Play or forcing a re-encode.
func (each *candidate) clearHintAudio() {
	each.picks.audio = collection.Track{}
	each.picks.audioIndex = 0
	each.hintAudio = false
}

// clearHintSubtitle leaves a hint's subtitle unmet when its WebVTT cannot be
// delivered. The audio hint stands.
func (each *candidate) clearHintSubtitle() {
	each.picks.subtitle = collection.Track{}
	each.picks.subtitleStream = media.Track{}
	each.webVTT = nil
	each.hintWebVTT = false
	each.hintSubtitle = false
}

// fallbackHintSubtitleWithoutWebVTT replaces an undeliverable WebVTT subtitle
// hint with the best matching subtitle track that needs no WebVTT worker
// (in-file or bitmap cues), leaving the hint unmet only when none exists.
func (each *candidate) fallbackHintSubtitleWithoutWebVTT(request Request) {
	each.clearHintSubtitle()
	if request.SubtitleTrackID != nil || request.PreferredSubtitleLanguage == "" {
		return
	}
	if each.conversion != nil {
		if track, _, ok := preferredConvertedSubtitle(request.Device, each.version, each.copy, each.bitmap, request.PreferredSubtitleLanguage, false); ok {
			picks := each.picks
			picks.subtitle = track
			if picks.bind(each.copy) {
				each.picks = picks
				each.hintSubtitle = true
			}
		}
		return
	}
	played, _ := defaultAudio(each.version)
	if track, _, ok := preferredSubtitle(request.Device, each.version, each.copy, each.bitmap, played.ID, request.PreferredSubtitleLanguage, false); ok {
		picks := each.picks
		picks.subtitle = track
		if hintFits(request, *each, &picks) {
			each.picks = picks
			each.hintSubtitle = true
		}
	}
}
