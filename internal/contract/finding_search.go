package contract

import (
	"net/http"

	"jellyscale/internal/finding"
)

func init() {
	registerIn("finding.json", "searchTitles", (*Server).searchTitles)
}

// foundAnswer is an entry of a search: a film or a show.
type foundAnswer struct {
	Film *film `json:"film,omitempty"`
	Show *show `json:"show,omitempty"`
}

func (server *Server) searchTitles(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	query, from, limit, ok := searchQuery(request.URL.RawQuery)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	page, err := finding.Search(request.Context(), server.deps.DB, server.findingViewer(request), query, from, limit)
	if err != nil {
		server.refuseFinding(writer, "searchTitles", err)
		return
	}
	entries := make([]foundAnswer, len(page.Entries))
	for index, entry := range page.Entries {
		entries[index] = foundOf(entry)
	}
	var next *string
	if page.Next != "" {
		next = &page.Next
	}
	writeJSON(writer, http.StatusOK, map[string]any{"entries": entries, "next": next})
}

// searchQuery reads what is looked for and the page of it. finding checks the
// values it knows.
func searchQuery(rawQuery string) (query, from string, limit int, ok bool) {
	values, ok := onceEach(rawQuery, "q", "from", "limit")
	if !ok {
		return "", "", 0, false
	}
	given, sent := values["q"]
	if !sent {
		return "", "", 0, false
	}
	from, limit, ok = pageOf(values)
	return given[0], from, limit, ok
}

func foundOf(entry finding.Found) foundAnswer {
	if entry.Kind == finding.Shows {
		series := showOf(entry.Entry)
		return foundAnswer{Show: &series}
	}
	movie := filmOf(entry.Entry)
	return foundAnswer{Film: &movie}
}
