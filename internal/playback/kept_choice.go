package playback

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
)

// The values of keptChoice.
const (
	keptUsed         = "used"
	keptNoMatch      = "no-match"
	keptNotDelivered = "not-delivered"
)

// KeptChoice says what Play did with the profile's kept choice. A part is ""
// where nothing is kept, or the request named its own. A track id is given only
// beside not-delivered.
type KeptChoice struct {
	Audio           string `json:"audio,omitempty"`
	AudioTrackID    string `json:"audioTrackId,omitempty"`
	Subtitles       string `json:"subtitles,omitempty"`
	SubtitleTrackID string `json:"subtitleTrackId,omitempty"`
}

// keptChoice is what of the profile's kept choice this Play applies. It is never
// a pick of the request's: it restricts no version and refuses nothing.
type keptChoice struct {
	film            bool
	audio, subtitle *people.KeptTrack // nil where there is none to apply.
	off             bool
	// noSound says the kept sound is given up on every version yet to be weighed.
	noSound bool
	// failed are the picks that could not start, by version.
	failed map[failedPick]bool
}

// keptPick are the ids of one version's tracks that answer the kept choice, ""
// for a side that is not applied.
type keptPick struct{ audio, subtitle string }

type failedPick struct {
	version string
	keptPick
}

var errPersonChanged = errors.New("the kept choice was read for another person")

// titleKept is what a profile keeps for one title.
type titleKept struct {
	film  bool
	picks people.TrackPicks
}

// keptFor reads what the profile keeps for each of the titles, in two
// statements however many there are, by lower-case title id.
func (service *Service) keptFor(ctx context.Context, who Who, titleIDs ...string) (map[string]titleKept, error) {
	if who.ProfileID == "" {
		return nil, nil
	}
	listed, err := collection.KeptUnder(ctx, service.Pool, titleIDs)
	if err != nil {
		return nil, err
	}
	under := map[string][]string{}
	for title, each := range listed {
		under[title] = each.Under
	}
	picks, err := people.KeptPicks(ctx, service.Pool, who.ProfileID, under)
	if err != nil {
		return nil, err
	}
	found := map[string]titleKept{}
	for title, each := range listed {
		found[title] = titleKept{film: each.Film, picks: picks[title]}
	}
	return found, nil
}

// asking is the request as the profile asks it: with what it keeps for the
// title, and with Off, which it or the request says, wishing no subtitle.
func (request Request) asking(who Who, found titleKept) Request {
	request.readAs = who.ProfileID
	kept := &keptChoice{film: found.film, failed: map[failedPick]bool{}}
	if request.AudioTrackID == nil {
		kept.audio = found.picks.Audio
	}
	if request.SubtitleTrackID == nil && !request.SubtitlesOff {
		kept.subtitle, kept.off = found.picks.Subtitle, found.picks.SubtitlesOff
	}
	if kept.audio != nil || kept.subtitle != nil || kept.off {
		request.kept = kept
	}
	if request.SubtitlesOff || kept.off {
		request.SubtitlesOff = true
		request.PreferredSubtitleLanguage, request.SubtitleMode, request.ShowSigns = "", "", false
	}
	return request
}

// with is the request carrying a version's kept tracks as its picks.
func (request Request) with(pick keptPick) Request {
	request.applied = pick
	if pick.audio != "" {
		request.AudioTrackID = &pick.audio
	}
	if pick.subtitle != "" {
		request.SubtitleTrackID = &pick.subtitle
	}
	return request
}

// picks are the version's answers to the kept choice to try in turn: both
// tracks, then one alone, then neither, which is always the last.
func (kept *keptChoice) picks(device Device, version collection.Version) []keptPick {
	if kept == nil {
		return []keptPick{{}}
	}
	matches := func(kind string, track *people.KeptTrack) []string {
		if track == nil {
			return []string{""}
		}
		found := keptTracks(device, version, kind, *track, kept.film)
		// shortcut: only the three closest are tried, so a file with many alike
		// weighs no more than sixteen times; raise it if a fourth is ever the only one sent.
		return append(found[:min(len(found), 3)], "")
	}
	sound := kept.audio
	if kept.noSound {
		sound = nil
	}
	var picks []keptPick
	for _, audio := range matches("audio", sound) {
		for _, subtitle := range matches("subtitle", kept.subtitle) {
			if pick := (keptPick{audio, subtitle}); !kept.failed[failedPick{version.ID, pick}] {
				picks = append(picks, pick)
			}
		}
	}
	return picks
}

// weighKept weighs a version with as much of the kept choice as it can be sent
// with. A candidate that carries some can be weighed again with less, should it
// not start.
func (service *Service) weighKept(ctx context.Context, who Who, request Request, version collection.Version, copies []collection.Copy) (candidate, error) {
	var each candidate
	for _, pick := range request.kept.picks(request.Device, version) {
		asking := request.with(pick)
		var err error
		if each, err = service.weigh(ctx, who, asking, version, copies); err != nil {
			return candidate{}, err
		}
		each.picked = pick
		if pick != (keptPick{}) {
			if each.refusal != "" {
				continue
			}
			each.reweigh = func(ctx context.Context) (candidate, error) {
				request.kept.failed[failedPick{version.ID, pick}] = true
				return service.weighKept(ctx, who, request, version, copies)
			}
		}
		return each, service.copyForPreferredAudio(ctx, asking, &each)
	}
	return each, nil
}

// markKeptSound says which versions lack the kept sound another one has, so
// that the ranking holds it as the sound the viewer wants.
func markKeptSound(all []candidate) {
	held := slices.ContainsFunc(all, func(each candidate) bool { return each.refusal == "" && each.picked.audio != "" })
	for index := range all {
		all[index].lacksKeptSound = held && all[index].picked.audio == ""
	}
}

// dropUnsentSound keeps a kept sound that is not sent from costing the picture:
// where the version that would play lacks it, those carrying it are weighed again
// without, so the choice is the one Play makes without it. A version the request
// names keeps it, since no ranking chose that one.
func dropUnsentSound(ctx context.Context, request Request, all []candidate) error {
	order := bestPictureFirst(request.Device, all)
	if len(order) == 0 || all[order[0]].picked.audio != "" {
		return nil
	}
	for index, each := range all {
		if each.refusal != "" || each.picked.audio == "" || strings.EqualFold(each.version.ID, request.VersionID) {
			continue
		}
		request.kept.noSound = true
		again, err := each.reweigh(ctx)
		if err != nil {
			return err
		}
		all[index] = again
	}
	markKeptSound(all)
	return nil
}

// report says what became of the kept choice on the version that plays.
func (request Request) report(chosen candidate) *KeptChoice {
	kept := request.kept
	if kept == nil {
		return nil
	}
	outcome := func(kind string, track *people.KeptTrack, picked string) (string, string) {
		switch {
		case track == nil:
			return "", ""
		case picked != "":
			return keptUsed, ""
		}
		found := keptTracks(request.Device, chosen.version, kind, *track, kept.film)
		if len(found) == 0 {
			return keptNoMatch, ""
		}
		return keptNotDelivered, found[0]
	}
	var said KeptChoice
	said.Audio, said.AudioTrackID = outcome("audio", kept.audio, chosen.picked.audio)
	said.Subtitles, said.SubtitleTrackID = outcome("subtitle", kept.subtitle, chosen.picked.subtitle)
	if kept.off {
		said.Subtitles = keptUsed
	}
	return &said
}

// Described is a track as a kept choice remembers it: its language and what it
// is for, which a file may say by flag or only by title.
func Described(track collection.Track) people.KeptTrack {
	commentary, description := media.TitleFlags(track.Title)
	return people.KeptTrack{ID: track.ID, Language: track.Language, Title: track.Title,
		Forced:           track.Kind == "subtitle" && forcedSubtitle(track),
		HearingImpaired:  track.HearingImpaired,
		AudioDescription: track.AudioDescription || description,
		Commentary:       track.Commentary || commentary,
	}
}

// keptTracks are the version's tracks that answer a kept one, best first: the
// very track, else those of its language and purpose, exact language before
// base. A derived text track is never one, and a film offers no commentary.
func keptTracks(device Device, version collection.Version, kind string, kept people.KeptTrack, film bool) []string {
	type match struct {
		id   string
		rank int
	}
	var matches []match
	firstLine := func(title string) string { line, _, _ := strings.Cut(title, "\n"); return strings.TrimSpace(line) }
	for _, track := range version.Tracks {
		found := Described(track)
		if track.Kind != kind || film && found.Commentary || track.Beside && !track.Text {
			continue
		}
		if track.ID == kept.ID {
			matches = append(matches, match{track.ID, -1})
			continue
		}
		if kept.Language == "" || baseLanguage(found.Language) != baseLanguage(kept.Language) ||
			found.Commentary != kept.Commentary || found.AudioDescription != kept.AudioDescription || found.Forced != kept.Forced {
			continue
		}
		rank := 0
		if found.Language != kept.Language {
			rank = 8
		}
		if kept.Commentary && firstLine(found.Title) != firstLine(kept.Title) {
			rank += 4
		}
		switch {
		case kind == "audio":
			if device.cannot(version.ID, track.ID) || !device.playsAudio(track) {
				rank++
			}
		default:
			if found.HearingImpaired != kept.HearingImpaired {
				rank += 2
			}
			if track.Image {
				rank++
			}
		}
		matches = append(matches, match{track.ID, rank})
	}
	slices.SortStableFunc(matches, func(left, right match) int { return cmp.Compare(left.rank, right.rank) })
	var ids []string
	for _, each := range matches {
		ids = append(ids, each.id)
	}
	return ids
}
