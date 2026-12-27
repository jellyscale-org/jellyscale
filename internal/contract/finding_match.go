package contract

import (
	"errors"
	"net/http"
	"strconv"

	"jellyscale/internal/collection"
)

func init() {
	registerIn("match.json", "getTitleMatch", (*Server).getTitleMatch)
	registerIn("match.json", "getTitleMatchSuggestions", (*Server).getTitleMatchSuggestions)
	registerIn("match.json", "getTitleMatchSuggestionPoster", (*Server).getTitleMatchSuggestionPoster)
}

type currentMatchAnswer struct {
	ProviderID    string   `json:"providerId"`
	Title         *string  `json:"title,omitempty"`
	OriginalTitle *string  `json:"originalTitle,omitempty"`
	Year          *int     `json:"year,omitempty"`
	RuntimeMs     *int64   `json:"runtimeMs,omitempty"`
	Description   *string  `json:"description,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	Director      *string  `json:"director,omitempty"`
	Creator       *string  `json:"creator,omitempty"`
	Cast          []string `json:"cast,omitempty"`
	Rating        *float64 `json:"rating,omitempty"`
	Studio        *string  `json:"studio,omitempty"`
	Poster        *string  `json:"poster,omitempty"`
}

type titleMatchAnswer struct {
	TitleID      string              `json:"titleId"`
	Kind         string              `json:"kind"`
	Name         string              `json:"name"`
	Year         *int                `json:"year"`
	FileName     *string             `json:"fileName"`
	FolderName   *string             `json:"folderName"`
	FileCount    *int                `json:"fileCount"`
	RuntimeMs    *int64              `json:"runtimeMs"`
	ProviderName string              `json:"providerName"`
	ChosenByHand bool                `json:"chosenByHand"`
	CurrentMatch *currentMatchAnswer `json:"currentMatch"`
}

type matchSuggestionAnswer struct {
	ID            string   `json:"id"`
	Poster        *string  `json:"poster,omitempty"`
	Title         string   `json:"title"`
	OriginalTitle *string  `json:"originalTitle,omitempty"`
	Year          *int     `json:"year"`
	Director      *string  `json:"director,omitempty"`
	Creator       *string  `json:"creator,omitempty"`
	Cast          []string `json:"cast,omitempty"`
	RuntimeMs     *int64   `json:"runtimeMs"`
	Description   *string  `json:"description,omitempty"`
	SeasonCount   *int     `json:"seasonCount,omitempty"`
	EpisodeCount  *int     `json:"episodeCount,omitempty"`
}

type titleMatchSuggestionsAnswer struct {
	TitleID      string                  `json:"titleId"`
	Kind         string                  `json:"kind"`
	ProviderName string                  `json:"providerName"`
	Query        string                  `json:"query"`
	Year         *int                    `json:"year"`
	Suggestions  []matchSuggestionAnswer `json:"suggestions"`
}

func matchPosterPath(token string) string {
	return "/api/" + version + "/titles/match/posters/" + token
}

func (server *Server) refuseMatch(writer http.ResponseWriter, operation string, err error) {
	switch {
	case errors.Is(err, collection.ErrInvalidMatchRequest):
		server.refuse(writer, "invalid-request", "")
	case errors.Is(err, collection.ErrMatchTitleNotFound):
		server.refuse(writer, "title-not-found", "")
	case errors.Is(err, collection.ErrNoMatchPoster):
		server.refuse(writer, "picture-not-found", "")
	case errors.Is(err, collection.ErrMatchBusy):
		server.refuse(writer, "too-busy", "")
	case errors.Is(err, collection.ErrMetadataProviderNotConfigured):
		server.refuse(writer, "metadata-provider-not-configured", "")
	case errors.Is(err, collection.ErrMetadataProviderUnavailable):
		server.refuse(writer, "metadata-provider-unavailable", "")
	default:
		server.refuseError(writer, operation, err)
	}
}

func (server *Server) getTitleMatch(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if server.deps.Match == nil {
		server.refuse(writer, "unavailable", "")
		return
	}
	match, err := server.deps.Match.CurrentMatch(request.Context(), params["titleId"])
	if err != nil {
		server.refuseMatch(writer, "getTitleMatch", err)
		return
	}
	answer := titleMatchAnswer{
		TitleID:      match.TitleID,
		Kind:         match.Kind,
		Name:         match.Name,
		Year:         match.Year,
		FileName:     match.FileName,
		FolderName:   match.FolderName,
		FileCount:    match.FileCount,
		RuntimeMs:    match.RuntimeMs,
		ProviderName: match.ProviderName,
		ChosenByHand: match.ChosenByHand,
	}
	if match.Current != nil {
		current := &currentMatchAnswer{
			ProviderID:    match.Current.ProviderID,
			Title:         match.Current.Facts.Title,
			OriginalTitle: match.Current.Facts.OriginalTitle,
			Year:          match.Current.Facts.Year,
			RuntimeMs:     match.Current.Facts.RuntimeMs,
			Description:   match.Current.Facts.Description,
			Genres:        match.Current.Facts.Genres,
			Cast:          match.Current.Facts.Cast,
			Rating:        match.Current.Facts.Rating,
			Studio:        match.Current.Facts.Studio,
		}
		if match.Kind == "show" {
			current.Creator = match.Current.Facts.Creator
		} else {
			current.Director = match.Current.Facts.Director
		}
		if match.Current.PosterDigest != "" {
			link := picturePath(match.TitleID, match.Current.PosterDigest)
			current.Poster = &link
		}
		answer.CurrentMatch = current
	}
	writeJSON(writer, http.StatusOK, answer)
}

func (server *Server) getTitleMatchSuggestions(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	query, queryProvided, year, yearProvided, ok := matchSuggestionsQuery(request.URL.RawQuery)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if server.deps.Match == nil {
		server.refuse(writer, "metadata-provider-not-configured", "")
		return
	}
	found, err := server.deps.Match.Suggestions(request.Context(), params["titleId"], query, queryProvided, year, yearProvided)
	if err != nil {
		server.refuseMatch(writer, "getTitleMatchSuggestions", err)
		return
	}
	suggestions := make([]matchSuggestionAnswer, len(found.Suggestions))
	for index, item := range found.Suggestions {
		entry := matchSuggestionAnswer{
			ID:            item.ID,
			Title:         item.Title,
			OriginalTitle: item.OriginalTitle,
			Year:          item.Year,
			Director:      item.Director,
			Creator:       item.Creator,
			Cast:          item.Cast,
			RuntimeMs:     item.RuntimeMs,
			Description:   item.Description,
			SeasonCount:   item.SeasonCount,
			EpisodeCount:  item.EpisodeCount,
		}
		if item.PosterToken != "" {
			link := matchPosterPath(item.PosterToken)
			entry.Poster = &link
		}
		suggestions[index] = entry
	}
	writeJSON(writer, http.StatusOK, titleMatchSuggestionsAnswer{
		TitleID:      found.TitleID,
		Kind:         found.Kind,
		ProviderName: found.ProviderName,
		Query:        found.Query,
		Year:         found.Year,
		Suggestions:  suggestions,
	})
}

func matchSuggestionsQuery(rawQuery string) (query string, queryProvided bool, year int, yearProvided bool, ok bool) {
	values, ok := onceEach(rawQuery, "q", "year")
	if !ok {
		return "", false, 0, false, false
	}
	if given, sent := values["q"]; sent {
		query = given[0]
		queryProvided = true
	}
	if given, sent := values["year"]; sent {
		number, err := strconv.Atoi(given[0])
		if err != nil || number <= 0 || strconv.Itoa(number) != given[0] {
			return "", false, 0, false, false
		}
		year = number
		yearProvided = true
	}
	return query, queryProvided, year, yearProvided, true
}

func (server *Server) getTitleMatchSuggestionPoster(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if server.deps.Match == nil {
		server.refuse(writer, "metadata-provider-not-configured", "")
		return
	}
	picture, err := server.deps.Match.Poster(request.Context(), params["posterToken"])
	if err != nil {
		server.refuseMatch(writer, "getTitleMatchSuggestionPoster", err)
		return
	}
	header := writer.Header()
	header.Set("Content-Type", picture.ContentType)
	header.Set("Content-Length", strconv.Itoa(len(picture.Data)))
	// Safe only because the poster is a public provider image behind an operator
	// check; the short private cache stays well below provider retention limits.
	header.Set("Cache-Control", "private, max-age=3600")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(picture.Data)
}
