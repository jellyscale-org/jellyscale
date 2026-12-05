package contract

import (
	"net/http"

	"jellyscale/internal/finding"
)

func init() {
	registerIn("finding.json", "listContinueWatching", (*Server).listContinueWatching)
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
	page, err := finding.ContinueWatching(request.Context(), server.deps.DB, findingViewer(request), from, limit)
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

func continuingOf(entry finding.Continuing) continuingAnswer {
	answer := continuingAnswer{PositionMs: entry.PositionMs, LengthMs: entry.LengthMs}
	if entry.Film != nil {
		found := entry.Film
		answer.Film = &film{ID: found.ID, Name: found.Name, Label: found.Label, Year: found.Year}
		return answer
	}
	episode := episodeOf(*entry.Episode)
	answer.Show = &show{ID: entry.Show.ID, Name: entry.Show.Name, Year: entry.Show.Year}
	answer.Episode = &episode
	return answer
}
