package contract

import (
	"net/http"

	"jellyscale/internal/finding"
)

func init() {
	registerIn("finding.json", "listContinueWatching", (*Server).listContinueWatching)
	registerIn("finding.json", "removeFromContinueWatching", (*Server).removeFromContinueWatching)
	registerIn("finding.json", "setTitleWatched", (*Server).setTitleWatched)
}

// continuingAnswer is an entry of Continue watching: film, or show and episode.
type continuingAnswer struct {
	Film       *film          `json:"film,omitempty"`
	Show       *show          `json:"show,omitempty"`
	Episode    *episodeAnswer `json:"episode,omitempty"`
	PositionMs int64          `json:"positionMs"`
	LengthMs   *int64         `json:"lengthMs"`
}

func (server *Server) listContinueWatching(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	values, ok := onceEach(request.URL.RawQuery, "from", "limit")
	from, limit, valid := pageOf(values)
	if !ok || !valid {
		server.refuse(writer, "invalid-request", "")
		return
	}
	page, err := finding.ContinueWatching(request.Context(), server.deps.DB, server.findingViewer(request), from, limit)
	if err != nil {
		server.refuseFinding(writer, "listContinueWatching", err)
		return
	}
	entries := make([]continuingAnswer, len(page.Entries))
	for index, entry := range page.Entries {
		entries[index] = continuingOf(entry)
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	writeJSON(writer, http.StatusOK, map[string]any{"entries": entries, "next": next})
}

func (server *Server) removeFromContinueWatching(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err := finding.RemoveFromContinueWatching(request.Context(), server.deps.DB, server.findingViewer(request), params["titleId"]); err != nil {
		server.refuseFinding(writer, "removeFromContinueWatching", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) setTitleWatched(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var body *struct {
		Watched *bool `json:"watched"`
	}
	if !server.readBody(writer, request, "setTitleWatched", bodyLimit, &body) {
		return
	}
	if body == nil || body.Watched == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err := finding.SetTitleWatched(request.Context(), server.deps.DB, server.findingViewer(request), params["titleId"], *body.Watched); err != nil {
		server.refuseFinding(writer, "setTitleWatched", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func continuingOf(entry finding.Continuing) continuingAnswer {
	answer := continuingAnswer{PositionMs: entry.PositionMs, LengthMs: entry.LengthMs}
	if entry.Film != nil {
		found := filmOf(*entry.Film)
		answer.Film = &found
		return answer
	}
	series, episode := showOf(*entry.Show), episodeOf(*entry.Episode)
	answer.Show = &series
	answer.Episode = &episode
	return answer
}
