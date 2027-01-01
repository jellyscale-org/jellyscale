package playback

import (
	"cmp"
	"slices"

	"jellyscale/internal/collection"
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
			wishes.Language, wishes.LanguageTrackID = each.showFirst(request, languageSubtitles(each.version, wanted), converted)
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
		if converted {
			_, webVTT, ok = preferredConvertedSubtitle(request.Device, alone, each.copy, each.bitmap, track.Language, !each.noWebVTT)
		} else {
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

// languageSubtitles is the version's full subtitles of a language, best first.
func languageSubtitles(version collection.Version, wanted string) []collection.Track {
	return rankedSubtitles(version, func(track collection.Track) (int, bool) {
		return languagePriority(track, wanted)
	})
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
		if !track.Forced || baseLanguage(track.Language) != baseLanguage(sound.Language) {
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
// commentary or a file beside the film.
func rankedSubtitles(version collection.Version, rank func(collection.Track) (int, bool)) []collection.Track {
	var tracks []collection.Track
	for _, track := range version.Tracks {
		if track.Kind != "subtitle" || track.Beside || commentarySubtitle(track) {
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
		over := chosen.subtitleOver(request, chosen.version.Tracks[index], chosen.conversion != nil)
		if id := over.picks.subtitle.ID; id != "" {
			started.Audio[at].AutomaticSubtitleTrackID, started.Audio[at].AutomaticSubtitleNeedsNewPlay = id, !shown[id]
		}
	}
}
