package contract

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"jellyscale/internal/finding"
	"jellyscale/internal/people"
)

const defaultLimit = 60

func init() {
	registerIn("finding.json", "listFilms", listing("listFilms", finding.Films, "films", filmAnswer))
	registerIn("finding.json", "listShows", listing("listShows", finding.Shows, "shows", showAnswer))
	registerIn("finding.json", "listFilmLetters", letterIndex("listFilmLetters", finding.Films))
	registerIn("finding.json", "listShowLetters", letterIndex("listShowLetters", finding.Shows))
	registerIn("finding.json", "listFilmFilters", filterFacets("listFilmFilters", finding.Films))
	registerIn("finding.json", "listShowFilters", filterFacets("listShowFilters", finding.Shows))
	registerIn("finding.json", "getTitle", (*Server).getTitle)
}

// film and show are list entries.
type film struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Label   *string `json:"label"`
	Year    *int    `json:"year"`
	Poster  *string `json:"poster"`
	Wide    *wide   `json:"widePicture"`
	Watched *bool   `json:"watched,omitempty"`
	// Absent means unknown.
	PictureFormats []pictureFormat `json:"pictureFormats,omitempty"`
}

type pictureFormat struct {
	Size               string `json:"size"`
	HDR                string `json:"hdr"`
	WithoutDolbyVision string `json:"withoutDolbyVision,omitempty"`
	OverServerLimit    bool   `json:"overServerLimit,omitempty"`
}

func pictureFormatsOf(formats []finding.PictureFormat) []pictureFormat {
	var answers []pictureFormat
	for _, format := range formats {
		answers = append(answers, pictureFormat(format))
	}
	return answers
}

type show struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Year   *int    `json:"year"`
	Poster *string `json:"poster"`
	Wide   *wide   `json:"widePicture"`
}

func filmAnswer(entry finding.Entry) any { return filmOf(entry) }

func showAnswer(entry finding.Entry) any { return showOf(entry) }

func filmOf(entry finding.Entry) film {
	return film{ID: entry.ID, Name: entry.Name, Label: entry.Label, Year: entry.Year, Poster: posterLink(entry), Wide: wideOf(entry), Watched: entry.Watched,
		PictureFormats: pictureFormatsOf(entry.PictureFormats)}
}

func showOf(entry finding.Entry) show {
	return show{ID: entry.ID, Name: entry.Name, Year: entry.Year, Poster: posterLink(entry), Wide: wideOf(entry)}
}

// posterLink is a path, never an address: the app resolves it against the
// address it reached the server at, which is where it is answered.
func posterLink(entry finding.Entry) *string {
	if entry.Poster == "" {
		return nil
	}
	link := picturePath(entry.ID, posterKind+"/"+entry.Poster)
	return &link
}

type wide struct {
	Link      string `json:"link"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Lettering bool   `json:"lettering"`
}

func wideOf(entry finding.Entry) *wide {
	if entry.Wide.Key == "" {
		return nil
	}
	return &wide{Link: picturePath(entry.ID, wideKind+"/"+entry.Wide.Digest()), Width: entry.Wide.Width,
		Height: entry.Wide.Height, Lettering: entry.Wide.Lettering}
}

func picturePath(titleID, rest string) string {
	return "/api/stream/" + version + "/pictures/" + titleID + "/" + rest
}

func (server *Server) findingViewer(request *http.Request) finding.Viewer {
	viewer := viewerOf(request)
	if viewer.DeviceID == "" && viewer.ProfileID == "" {
		return finding.Viewer{}
	}
	return finding.Viewer{
		AccountID: viewer.AccountID,
		ProfileID: viewer.ProfileID,
		DeviceID:  viewer.DeviceID,

		MaxPicture: server.deps.MaxPicture,

		Access: &people.AccessState{
			AccountID:       viewer.AccountID,
			ProfileID:       viewer.ProfileID,
			AccountApproved: viewer.AccountApproved,
			Limited:         viewer.Limited,
		},
	}
}

func listing(operation string, kind finding.Kind, field string, shape func(finding.Entry) any) handler {
	return func(server *Server, writer http.ResponseWriter, request *http.Request, _ map[string]string) {
		query, ok := listQuery(request.URL.RawQuery)
		if !ok {
			server.refuse(writer, "invalid-request", "")
			return
		}
		page, err := finding.List(request.Context(), server.deps.DB, server.findingViewer(request), kind, query)
		if err != nil {
			server.refuseFinding(writer, operation, err)
			return
		}
		entries := make([]any, len(page.Entries))
		for index, entry := range page.Entries {
			entries[index] = shape(entry)
		}
		var next *string
		if page.Next != "" {
			next = &page.Next
		}
		writeJSON(writer, http.StatusOK, map[string]any{field: entries, "next": next})
	}
}

func letterIndex(operation string, kind finding.Kind) handler {
	return func(server *Server, writer http.ResponseWriter, request *http.Request, _ map[string]string) {
		values, err := parseDeclaredQuery(request.URL.RawQuery, "order", "genre", "watched", "audioLanguage", "subtitleLanguage")
		if err != nil || len(values["order"]) > 1 || len(values["watched"]) > 1 {
			server.refuse(writer, "invalid-request", "")
			return
		}
		order := "asc"
		if given, sent := values["order"]; sent {
			order = given[0]
		}
		filters, ok := filtersOf(values)
		if !ok {
			server.refuse(writer, "invalid-request", "")
			return
		}
		letters, err := finding.Letters(request.Context(), server.deps.DB, server.findingViewer(request), kind, order, filters)
		if err != nil {
			server.refuseFinding(writer, operation, err)
			return
		}
		answer := make([]map[string]string, len(letters))
		for index, letter := range letters {
			answer[index] = map[string]string{"letter": letter.Letter, "from": letter.From}
		}
		writeJSON(writer, http.StatusOK, map[string]any{"letters": answer})
	}
}

func filterFacets(operation string, kind finding.Kind) handler {
	return func(server *Server, writer http.ResponseWriter, request *http.Request, _ map[string]string) {
		facets, err := finding.ListFacets(request.Context(), server.deps.DB, server.findingViewer(request), kind)
		if err != nil {
			server.refuseFinding(writer, operation, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"genres":            facets.Genres,
			"audioLanguages":    facets.AudioLanguages,
			"subtitleLanguages": facets.SubtitleLanguages,
		})
	}
}

func (server *Server) refuseFinding(writer http.ResponseWriter, operation string, err error) {
	switch {
	case errors.Is(err, finding.ErrNotFound):
		server.refuse(writer, "title-not-found", "")
	case errors.Is(err, finding.ErrCollectionNotFound):
		server.refuse(writer, "collection-not-found", "")
	case errors.Is(err, finding.ErrTooManyCollections):
		server.refuse(writer, "too-many-collections", "")
	case errors.Is(err, finding.ErrCollectionFull):
		server.refuse(writer, "collection-full", "")
	case errors.Is(err, finding.ErrCollectionChanged):
		server.refuse(writer, "collection-changed", "")
	case errors.Is(err, finding.ErrListChanged):
		server.refuse(writer, "list-changed", "")
	case errors.Is(err, finding.ErrInvalid):
		server.refuse(writer, "invalid-request", "")
	default:
		server.refuseError(writer, operation, err)
	}
}

// onceEach reads the declared parameters, refusing one given twice.
func onceEach(rawQuery string, declared ...string) (url.Values, bool) {
	query, err := parseDeclaredQuery(rawQuery, declared...)
	if err != nil {
		return nil, false
	}
	for _, given := range query {
		if len(given) != 1 {
			return nil, false
		}
	}
	return query, true
}

// listQuery reads a list's parameters. finding checks the values it knows.
func listQuery(rawQuery string) (finding.Query, bool) {
	values, err := parseDeclaredQuery(rawQuery, "sort", "order", "from", "limit", "genre", "watched", "audioLanguage", "subtitleLanguage")
	if err != nil {
		return finding.Query{}, false
	}
	for _, single := range []string{"sort", "order", "from", "limit", "watched"} {
		if len(values[single]) > 1 {
			return finding.Query{}, false
		}
	}
	query := finding.Query{Sort: "name", Order: "asc"}
	if given, sent := values["sort"]; sent {
		query.Sort = given[0]
	}
	if given, sent := values["order"]; sent {
		query.Order = given[0]
	}
	var ok bool
	query.From, query.Limit, ok = pageOf(values)
	if !ok {
		return finding.Query{}, false
	}
	query.Filters, ok = filtersOf(values)
	return query, ok
}

// filtersOf reads the optional filter parameters shared by lists and letter jumps.
func filtersOf(values url.Values) (finding.Filters, bool) {
	filters := finding.Filters{
		Genres:            values["genre"],
		AudioLanguages:    values["audioLanguage"],
		SubtitleLanguages: values["subtitleLanguage"],
	}
	if given, sent := values["watched"]; sent {
		var watched bool
		switch strings.ToLower(given[0]) {
		case "true":
			watched = true
		case "false":
			watched = false
		default:
			return finding.Filters{}, false
		}
		filters.Watched = &watched
	}
	return filters, true
}

// pageOf reads where a page starts and how many entries it may hold.
func pageOf(values url.Values) (from string, limit int, ok bool) {
	limit = defaultLimit
	if given, sent := values["from"]; sent {
		from = given[0]
		if from == "" {
			return "", 0, false
		}
	}
	if given, sent := values["limit"]; sent {
		number, err := strconv.Atoi(given[0])
		if err != nil || strconv.Itoa(number) != given[0] {
			return "", 0, false
		}
		limit = number
	}
	return from, limit, true
}
