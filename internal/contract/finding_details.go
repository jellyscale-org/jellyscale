package contract

import (
	"cmp"
	"net/http"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/media"
)

// The details of each kind of title.
type filmDetails struct {
	Kind string `json:"kind"`
	film
	Ready      bool            `json:"ready"`
	PositionMs int64           `json:"positionMs"`
	LengthMs   *int64          `json:"lengthMs"`
	Versions   []versionAnswer `json:"versions"`
	factsAnswer
}

type showDetails struct {
	Kind string `json:"kind"`
	show
	Seasons         []seasonAnswer      `json:"seasons"`
	ContinueEpisode *showContinueAnswer `json:"continueEpisode"`
	factsAnswer
}

type showContinueAnswer struct {
	Episode    episodeAnswer `json:"episode"`
	PositionMs int64         `json:"positionMs"`
	LengthMs   *int64        `json:"lengthMs"`
}

type seasonAnswer struct {
	ID       string                `json:"id"`
	Number   int                   `json:"number"`
	Specials bool                  `json:"specials"`
	Name     *string               `json:"name"`
	Episodes []seasonEpisodeAnswer `json:"episodes"`
}

type seasonDetails struct {
	Kind string `json:"kind"`
	seasonAnswer
	ShowID   string `json:"showId"`
	ShowName string `json:"showName"`
}

type episodeAnswer struct {
	ID             string  `json:"id"`
	Number         *int    `json:"number"`
	LastNumber     *int    `json:"lastNumber"`
	Name           *string `json:"name"`
	SeasonNumber   int     `json:"seasonNumber"`
	SeasonSpecials bool    `json:"seasonSpecials"`
	SeasonName     *string `json:"seasonName"`
	ShowName       string  `json:"showName"`
	Ready          bool    `json:"ready"`
	Watched        *bool   `json:"watched,omitempty"`
	// Set in lists alone: an episode's own details give its versions.
	PictureFormats []pictureFormat `json:"pictureFormats,omitempty"`
}

// seasonEpisodeAnswer is an episode in its season's list, with what a row
// shows of it. These stay off episodeAnswer: episodeDetails embeds that beside
// factsAnswer, and encoding/json drops a name two embedded structs share.
type seasonEpisodeAnswer struct {
	episodeAnswer
	Description *string `json:"description,omitempty"`
	Still       *string `json:"still,omitempty"`
	LengthMs    *int64  `json:"lengthMs,omitempty"`
}

type episodeDetails struct {
	Kind string `json:"kind"`
	episodeAnswer
	ShowID     string          `json:"showId"`
	SeasonID   string          `json:"seasonId"`
	PositionMs int64           `json:"positionMs"`
	LengthMs   *int64          `json:"lengthMs"`
	Versions   []versionAnswer `json:"versions"`
	factsAnswer
}

// factsAnswer are a title's optional TMDB facts, omitted when not known.
// creator is given for a show alone, director for a film or an episode, and
// still is given for an episode alone when one is cached.
type factsAnswer struct {
	Description *string  `json:"description,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	Director    *string  `json:"director,omitempty"`
	Creator     *string  `json:"creator,omitempty"`
	Cast        []string `json:"cast,omitempty"`
	Rating      *float64 `json:"rating,omitempty"`
	Studio      *string  `json:"studio,omitempty"`
	Still       *string  `json:"still,omitempty"`
}

func showEnrichmentOf(enrichment collection.Enrichment) factsAnswer {
	return factsAnswer{
		Description: enrichment.Facts.Description,
		Genres:      enrichment.Facts.Genres,
		Creator:     enrichment.Facts.Creator,
		Cast:        enrichment.Facts.Cast,
		Rating:      enrichment.Facts.Rating,
		Studio:      enrichment.Facts.Studio,
	}
}

func enrichmentOf(titleID string, enrichment collection.Enrichment, withStill bool) factsAnswer {
	answer := factsAnswer{
		Description: enrichment.Facts.Description,
		Genres:      enrichment.Facts.Genres,
		Director:    enrichment.Facts.Director,
		Cast:        enrichment.Facts.Cast,
		Rating:      enrichment.Facts.Rating,
		Studio:      enrichment.Facts.Studio,
	}
	if withStill && enrichment.Still.Key != "" {
		link := picturePath(titleID, stillKind+"/"+enrichment.Still.Digest())
		answer.Still = &link
	}
	return answer
}

// versionAnswer's facts are null unless it is ready.
type versionAnswer struct {
	ID       string          `json:"id"`
	State    string          `json:"state"`
	Reason   string          `json:"reason,omitempty"`
	LengthMs *int64          `json:"lengthMs"`
	Picture  *pictureAnswer  `json:"picture"`
	Tracks   []trackAnswer   `json:"tracks"`
	Chapters []chapterAnswer `json:"chapters"`
	// Play never sends a version marked so at that size.
	OverServerLimit bool `json:"overServerLimit,omitempty"`
}

type pictureAnswer struct {
	Codec  string `json:"codec"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	HDR    string `json:"hdr"`
}

type trackAnswer struct {
	ID               string  `json:"id"`
	Kind             string  `json:"kind"`
	Codec            string  `json:"codec"`
	Profile          *string `json:"profile,omitempty"`
	Atmos            *bool   `json:"atmos,omitempty"`
	Language         *string `json:"language"`
	Original         *bool   `json:"original,omitempty"`
	OriginalSource   *string `json:"originalSource,omitempty"`
	Title            *string `json:"title"`
	Channels         *int    `json:"channels"`
	Text             bool    `json:"text"`
	Image            bool    `json:"image"`
	Beside           bool    `json:"beside"`
	Default          bool    `json:"default"`
	Forced           bool    `json:"forced"`
	HearingImpaired  bool    `json:"hearingImpaired"`
	SignsAndSongs    bool    `json:"signsAndSongs,omitempty"`
	AudioDescription bool    `json:"audioDescription"`
	Commentary       bool    `json:"commentary"`
	DerivedFrom      string  `json:"derivedFrom,omitempty"`
}

type chapterAnswer struct {
	StartMs      int64   `json:"startMs"`
	Name         *string `json:"name"`
	PictureState string  `json:"pictureState"` // ready, waiting or none; Picture is set for ready.
	Picture      *string `json:"picture"`
}

func (server *Server) getTitle(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	details, err := finding.Title(request.Context(), server.deps.DB, server.findingViewer(request), params["titleId"])
	if err != nil {
		server.refuseFinding(writer, "getTitle", err)
		return
	}
	writeJSON(writer, http.StatusOK, detailsAnswer(details, server.deps.ChapterLocations))
}

func detailsAnswer(details finding.Details, chapterLocations []string) any {
	switch {
	case details.Show != nil:
		found := details.Show
		seasons := make([]seasonAnswer, len(found.Seasons))
		for index, season := range found.Seasons {
			seasons[index] = seasonOf(season)
		}
		var cont *showContinueAnswer
		if found.ContinueEpisode != nil {
			cont = &showContinueAnswer{
				Episode:    episodeOf(found.ContinueEpisode.Episode),
				PositionMs: found.ContinueEpisode.PositionMs,
				LengthMs:   found.ContinueEpisode.LengthMs,
			}
		}
		return showDetails{Kind: "show", show: showOf(found.Entry), Seasons: seasons,
			ContinueEpisode: cont, factsAnswer: showEnrichmentOf(found.Enrichment)}
	case details.Season != nil:
		found := details.Season
		return seasonDetails{Kind: "season", seasonAnswer: seasonOf(found.Season), ShowID: found.ShowID, ShowName: found.ShowName}
	case details.Episode != nil:
		found := details.Episode
		return episodeDetails{Kind: "episode", episodeAnswer: episodeOf(found.Episode), ShowID: found.ShowID,
			SeasonID: found.SeasonID, PositionMs: found.PositionMs, LengthMs: found.LengthMs, Versions: versionsOf(found.ID, found.Versions, chapterLocations),
			factsAnswer: enrichmentOf(found.ID, found.Enrichment, true)}
	}
	found := details.Film
	return filmDetails{Kind: "film", film: filmOf(found.Entry),
		Ready: found.Ready, PositionMs: found.PositionMs, LengthMs: found.LengthMs, Versions: versionsOf(found.ID, found.Versions, chapterLocations),
		factsAnswer: enrichmentOf(found.ID, found.Enrichment, false)}
}

// Season 0 holds the specials.
func seasonOf(season finding.Season) seasonAnswer {
	episodes := make([]seasonEpisodeAnswer, len(season.Episodes))
	for index, episode := range season.Episodes {
		facts := enrichmentOf(episode.ID, episode.Enrichment, true)
		episodes[index] = seasonEpisodeAnswer{episodeAnswer: episodeOf(episode),
			Description: facts.Description, Still: facts.Still, LengthMs: episode.LengthMs}
	}
	return seasonAnswer{ID: season.ID, Number: season.Number, Specials: season.Number == 0, Name: season.Name, Episodes: episodes}
}

func episodeOf(episode finding.Episode) episodeAnswer {
	return episodeAnswer{ID: episode.ID, Number: episode.Number, LastNumber: episode.LastNumber, Name: episode.Name,
		SeasonNumber: episode.SeasonNumber, SeasonSpecials: episode.SeasonNumber == 0, SeasonName: episode.SeasonName,
		ShowName: episode.ShowName, Ready: episode.Ready, Watched: episode.Watched,
		PictureFormats: pictureFormatsOf(episode.PictureFormats)}
}

func versionsOf(titleID string, versions []collection.Version, chapterLocations []string) []versionAnswer {
	answers := make([]versionAnswer, len(versions))
	for index, version := range versions {
		answers[index] = versionOf(titleID, version, chapterLocations)
	}
	return answers
}

// failureReasons are the reasons of a failed version an app is told apart. Any
// other is unreadable.
var failureReasons = map[string]string{"over-limit": "limit", "not-a-video": "not-a-video", "no-picture": "no-picture"}

func versionOf(titleID string, version collection.Version, chapterLocations []string) versionAnswer {
	answer := versionAnswer{ID: version.ID, State: version.State, OverServerLimit: version.OverServerLimit}
	if version.State == "failed" {
		answer.Reason = cmp.Or(failureReasons[version.Reason], "unreadable")
	}
	if version.State != "read" {
		return answer
	}
	answer.State, answer.LengthMs = "ready", version.LengthMs
	picture := pictureAnswer(version.Picture)
	answer.Picture = &picture
	answer.Tracks = make([]trackAnswer, len(version.Tracks))
	for index, track := range version.Tracks {
		answer.Tracks[index] = trackOf(track)
	}
	answer.Chapters = make([]chapterAnswer, len(version.Chapters))
	for index, chapter := range version.Chapters {
		item := chapterAnswer{StartMs: chapter.StartMs, Name: chapter.Name, PictureState: "none"}
		// Paired here, before the sort moves the chapter from its picture.
		digest := ""
		if index < len(version.ChapterPictures) {
			digest = version.ChapterPictures[index].Digest()
		}
		switch {
		case digest != "":
			link := picturePath(titleID, chapterKind+"/"+digest)
			item.PictureState, item.Picture = "ready", &link
		case slices.ContainsFunc(chapterLocations, func(location string) bool {
			from, found := version.ChapterPicturesToCome[location]
			return found && index >= from
		}):
			item.PictureState = "waiting"
		}
		answer.Chapters[index] = item
	}
	// The file's list need not be in order.
	slices.SortStableFunc(answer.Chapters, func(one, other chapterAnswer) int { return cmp.Compare(one.StartMs, other.StartMs) })
	return answer
}

// The exact ffprobe 9.1 profiles that name Atmos. No profile, or a profile
// that does not name Atmos, is not evidence that a track lacks it: ffprobe
// omits the profile when its capped decode did not see the marker. The flag is
// therefore absent, never false.
const (
	trueHDAtmos = "Dolby TrueHD + Dolby Atmos"
	eac3Atmos   = "Dolby Digital Plus + Dolby Atmos"
)

func trackOf(track collection.Track) trackAnswer {
	answer := trackAnswer{ID: track.ID, Kind: track.Kind, Codec: track.Codec,
		Text: track.Text, Image: track.Image, Beside: track.Beside, Default: track.Default, Forced: track.Forced,
		HearingImpaired: track.HearingImpaired, AudioDescription: track.AudioDescription, Commentary: track.Commentary,
		DerivedFrom: track.DerivedFrom}
	if track.Kind == "audio" && track.Profile != "" {
		answer.Profile = &track.Profile
		if track.Profile == trueHDAtmos || track.Profile == eac3Atmos {
			atmos := true
			answer.Atmos = &atmos
		}
	}
	if track.Kind == "subtitle" && media.IsSignsAndSongsTitle(track.Title) {
		answer.SignsAndSongs = true
	}
	if track.Language != "" {
		answer.Language = &track.Language
	}
	if track.Original != nil {
		answer.Original, answer.OriginalSource = track.Original, &track.OriginalSource
	}
	if track.Title != "" {
		answer.Title = &track.Title
	}
	if track.Channels > 0 {
		answer.Channels = &track.Channels
	}
	return answer
}
