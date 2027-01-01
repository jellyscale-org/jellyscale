package playback

import (
	"cmp"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// The values of Play's subtitleMode and of what subtitleWishes says of a wish.
const (
	subtitlesWhenNeeded = "when-needed"

	wishShown        = "shown"
	wishNotNeeded    = "not-needed"
	wishNoTrack      = "no-track"
	wishNotDelivered = "not-delivered"
)

// SubtitleWishes is what became of the subtitle wishes of a Play that picked no
// subtitle. A wish that was not asked, or not reached, is "". A track id is
// given only beside not-delivered.
type SubtitleWishes struct {
	Language        string `json:"language,omitempty"`
	LanguageTrackID string `json:"languageTrackId,omitempty"`
	Signs           string `json:"signs,omitempty"`
	SignsTrackID    string `json:"signsTrackId,omitempty"`
}

func (request Request) wishesSubtitles() bool {
	return request.PreferredSubtitleLanguage != "" || request.ShowSigns
}

// hasHints says Play carries a wish a candidate may act on.
func (request Request) hasHints() bool {
	return request.PreferredAudioLanguage != "" || request.wishesSubtitles()
}

// settleSubtitle gives a Play that picked no subtitle the one its wishes call
// for over the sound this candidate plays, replacing what an earlier look at the
// candidate chose. converted says the sound and subtitle are sent over HLS,
// which a candidate still being weighed does not yet show.
func (each *candidate) settleSubtitle(request Request, converted bool) {
	if request.SubtitleTrackID != nil || !request.wishesSubtitles() {
		return
	}
	*each = each.subtitleOver(request, each.playingSound(converted), converted)
}

// playingSound is the sound this candidate plays, the zero track when there is
// none.
func (each candidate) playingSound(converted bool) collection.Track {
	if each.conversion != nil {
		at := slices.IndexFunc(each.version.Tracks, func(track collection.Track) bool { return track.ID == each.conversion.soundID })
		if at < 0 {
			return collection.Track{}
		}
		return each.version.Tracks[at]
	}
	if converted {
		track, _, _ := selectedAudio(each.version, each.copy, each.picks, 0)
		return track
	}
	track, _ := each.picks.sound(each.version)
	return track
}

// subtitleOver is the one rule that chooses a subtitle for a sound: the language
// wished for where it is needed, else the signs. Play, a move and each sound of
// an answer all ask it.
func (each candidate) subtitleOver(request Request, sound collection.Track, converted bool) candidate {
	each.clearHintSubtitle()
	wishes := SubtitleWishes{}
	if wanted := request.PreferredSubtitleLanguage; wanted != "" {
		if request.SubtitleMode == subtitlesWhenNeeded && sound.Language != "" &&
			baseLanguage(sound.Language) == baseLanguage(wanted) {
			wishes.Language = wishNotNeeded
		} else {
			wishes.Language, wishes.LanguageTrackID = each.showFirst(request, each.languageOrder(request, wanted, converted), converted)
		}
	}
	// The version ranking reads this: a wish that needs nothing shown is met.
	each.hintSubtitle = wishes.Language == wishShown || wishes.Language == wishNotNeeded
	if request.ShowSigns && wishes.Language != wishShown {
		wishes.Signs, wishes.SignsTrackID = each.showFirst(request, signsSubtitles(each.version, sound), converted)
	}
	each.wishes = wishes
	return each
}

// showFirst shows the first of tracks, in order, that can be sent now to this
// player, and says what became of the wish they answer.
func (each *candidate) showFirst(request Request, tracks []collection.Track, converted bool) (outcome, undelivered string) {
	if len(tracks) == 0 {
		return wishNoTrack, ""
	}
	played, _ := defaultAudio(each.version)
	for _, track := range tracks {
		// The ranker of a delivery says whether it can send a track: ask it of
		// this one alone, so the order here is the only order.
		alone := each.version
		alone.Tracks = []collection.Track{track}
		var webVTT, ok bool
		switch {
		case track.Beside:
			// A file beside the film is only ever sent as WebVTT.
			webVTT, ok = true, !each.noWebVTT && webVTTDeliverable(request.Device, each.copy, track)
		case converted:
			_, webVTT, ok = preferredConvertedSubtitle(request.Device, alone, each.copy, each.bitmap, track.Language, !each.noWebVTT)
		default:
			_, webVTT, ok = preferredSubtitle(request.Device, alone, each.copy, each.bitmap, played.ID, track.Language, !each.noWebVTT)
		}
		if !ok {
			continue
		}
		trial := *each
		trial.picks.subtitle = track
		if converted && !trial.picks.bind(trial.copy) || !converted && !hintFits(request, trial, &trial.picks) {
			continue
		}
		if webVTT {
			// A converted candidate is weighed with the refusal its file gave:
			// WebVTT it can offer lifts that.
			trial.refusal = ""
			trial.offerWebVTT()
			if trial.refusal != "" {
				continue
			}
			trial.hintWebVTT = true
		}
		*each = trial
		return wishShown, ""
	}
	return wishNotDelivered, tracks[0].ID
}

// languageOrder is the order a language wish tries subtitles in: those inside
// the film, and the text files beside it only when no full one inside can be
// shown, then ahead of the forced ones.
func (each candidate) languageOrder(request Request, wanted string, converted bool) []collection.Track {
	var full, signs, files []collection.Track
	ranked := rankedSubtitles(each.version, func(track collection.Track) (int, bool) {
		return languagePriority(track, wanted)
	})
	for _, track := range ranked {
		switch {
		case track.Beside:
			if track.Text && !forcedSubtitle(track) {
				files = append(files, track)
			}
		case forcedSubtitle(track):
			signs = append(signs, track)
		default:
			full = append(full, track)
		}
	}
	inside := slices.DeleteFunc(ranked, func(track collection.Track) bool { return track.Beside })
	if len(files) == 0 {
		return inside
	}
	// each is a copy, so asking it whether a full one shows changes nothing.
	if outcome, _ := each.showFirst(request, full, converted); outcome == wishShown {
		return inside
	}
	return slices.Concat(full, files, signs)
}

// forcedSubtitle says a track holds only what is forced or signs, by the file's
// flag or by its title: it is not full dialogue.
func forcedSubtitle(track collection.Track) bool {
	return track.Forced || media.IsSignsAndSongsTitle(track.Title) || media.IsForcedTitle(track.Title)
}

// signsSubtitles is the version's signs for a sound, best first: the tracks the
// file marks forced in its language, never a title's word for it. Text comes
// before picture, then the exact language, then not hearing-impaired. A sound of
// unknown language has none, nor has a commentary.
func signsSubtitles(version collection.Version, sound collection.Track) []collection.Track {
	if sound.Language == "" || commentarySubtitle(sound) {
		return nil
	}
	return rankedSubtitles(version, func(track collection.Track) (int, bool) {
		if track.Beside || !track.Forced || baseLanguage(track.Language) != baseLanguage(sound.Language) {
			return 0, false
		}
		rank := 0
		if !track.Text {
			rank += 4
		}
		if track.Language != sound.Language {
			rank += 2
		}
		if track.HearingImpaired {
			rank++
		}
		return rank, true
	})
}

// rankedSubtitles is the version's subtitles a wish may choose that rank takes,
// lowest first; a tie keeps the order declared. A wish never chooses a
// commentary.
func rankedSubtitles(version collection.Version, rank func(collection.Track) (int, bool)) []collection.Track {
	var tracks []collection.Track
	for _, track := range version.Tracks {
		if track.Kind != "subtitle" || commentarySubtitle(track) {
			continue
		}
		if _, ok := rank(track); ok {
			tracks = append(tracks, track)
		}
	}
	slices.SortStableFunc(tracks, func(left, right collection.Track) int {
		leftRank, _ := rank(left)
		rightRank, _ := rank(right)
		return cmp.Compare(leftRank, rightRank)
	})
	return tracks
}

// markAutomaticSubtitles says, on each sound the player can switch to without a
// new Play, which subtitle the same rule gives it and whether that one can be
// shown without a new Play either.
func markAutomaticSubtitles(request Request, chosen candidate, started *Started) {
	if request.SubtitleTrackID != nil || !request.wishesSubtitles() {
		return
	}
	shown := map[string]bool{}
	for _, sent := range started.Subtitles {
		shown[sent.TrackID] = sent.Delivery != "unavailable"
	}
	for at, sent := range started.Audio {
		index := slices.IndexFunc(chosen.version.Tracks, func(track collection.Track) bool { return track.ID == sent.TrackID })
		if sent.Delivery == "unavailable" || index < 0 {
			continue
		}
		sound := chosen.version.Tracks[index]
		over := chosen.subtitleOver(request, sound, chosen.conversion != nil)
		// A new Play with another sound may send the film as it is, which can show a
		// track inside it that this playback can't, or not one that it can. Where
		// either has the file beside the film, the new Play's answer is said.
		if chosen.conversion != nil && sound.ID != chosen.conversion.soundID && chosen.sentAsItIs(request, sound) {
			direct := chosen
			direct.conversion, direct.picks.audio = nil, sound
			if again := direct.subtitleOver(request, sound, false); over.picks.subtitle.Beside || again.picks.subtitle.Beside {
				over = again
			}
		}
		if id := over.picks.subtitle.ID; id != "" {
			started.Audio[at].AutomaticSubtitleTrackID, started.Audio[at].AutomaticSubtitleNeedsNewPlay = id, !shown[id]
		}
	}
}

// sentAsItIs says a Play picking this sound would send the copy as it is. A
// picked rendition is sent over HLS whatever the sound.
func (each candidate) sentAsItIs(request Request, sound collection.Track) bool {
	_, why := request.Device.fileFor(each.version, each.copy, trackPicks{audio: sound})
	return why == "" && request.RenditionID == nil && (request.MaxBitrate == 0 || each.copy.Peak.Measured() &&
		spec.CapHolds(request.MaxBitrate, each.copy.Peak.Bps) && startsPromptly(each.copy.Peak, request.MaxBitrate))
}
