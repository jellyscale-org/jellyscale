package contract

import (
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"jellyscale/internal/finding"
)

// A search is for a signed-in device and no one else, apps are told it is
// offered with every other operation, and it is read, never written.
func TestSearchTitlesIsOfferedToSignedInDevicesOnly(t *testing.T) {
	captureLog(t, io.Discard)
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	search := func(method string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(method, "/api/v1/search?q=quiet", nil))
		return recorder
	}

	before := search(http.MethodGet)
	assertRefusal(t, before, http.StatusServiceUnavailable, "unavailable", "retry")
	assertNoStoreAndVary(t, before)

	server.Ready()
	unsigned := search(http.MethodGet)
	assertRefusal(t, unsigned, http.StatusUnauthorized, "not-signed-in", "sign-in")
	assertNoStoreAndVary(t, unsigned)
	assertRefusal(t, search(http.MethodPost), http.StatusNotFound, "not-offered", "ask-operator")

	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api", nil))
	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &identity); err != nil || len(identity.Versions) == 0 {
		t.Fatalf("identity = %d %s, %v", recorder.Code, recorder.Body.String(), err)
	}
	if !slices.Contains(identity.Versions[0].Operations, "searchTitles") {
		t.Errorf("identity operations = %v, want searchTitles", identity.Versions[0].Operations)
	}
}

// What is looked for and the page of it are read as a list's page is: each
// parameter once, a cursor never empty and a limit written as a plain number.
func TestSearchQueryIsReadWithTheListsPageRules(t *testing.T) {
	for _, tc := range []struct {
		name, raw   string
		query, from string
		limit       int
		ok          bool
	}{
		{name: "a word", raw: "q=quiet", query: "quiet", limit: defaultLimit, ok: true},
		{name: "spaces as plus signs", raw: "q=quiet+coast", query: "quiet coast", limit: defaultLimit, ok: true},
		{name: "spaces escaped", raw: "q=quiet%20coast", query: "quiet coast", limit: defaultLimit, ok: true},
		{name: "marks escaped", raw: "q=100%25+%26+%3B", query: "100% & ;", limit: defaultLimit, ok: true},
		{name: "letters with accents", raw: "q=%C3%A9clair", query: "éclair", limit: defaultLimit, ok: true},
		{name: "a page", raw: "q=a&from=abc&limit=5", query: "a", from: "abc", limit: 5, ok: true},
		{name: "names in any case", raw: "Q=a&LIMIT=7", query: "a", limit: 7, ok: true},
		{name: "what is not declared", raw: "q=a&sort=year&x=1", query: "a", limit: defaultLimit, ok: true},
		{name: "nothing", raw: ""},
		{name: "a page without a query", raw: "limit=5&from=abc"},
		{name: "a query twice", raw: "q=a&q=b"},
		{name: "a limit twice", raw: "q=a&limit=1&limit=2"},
		{name: "a cursor twice", raw: "q=a&from=b&from=c"},
		{name: "an empty cursor", raw: "q=a&from="},
		{name: "a limit with a leading zero", raw: "q=a&limit=05"},
		{name: "a limit with a sign", raw: "q=a&limit=%2B5"},
		{name: "a limit that is not a number", raw: "q=a&limit=5x"},
		{name: "a semicolon", raw: "q=a;b"},
		{name: "a bad escape", raw: "q=%zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, from, limit, ok := searchQuery(tc.raw)
			if ok != tc.ok || (ok && (query != tc.query || from != tc.from || limit != tc.limit)) {
				t.Errorf("searchQuery(%q) = %q, %q, %d, %v; want %q, %q, %d, %v",
					tc.raw, query, from, limit, ok, tc.query, tc.from, tc.limit, tc.ok)
			}
		})
	}
}

// The contract states the bounds the server holds, so that an app that keeps
// to the contract is never refused for what it states.
func TestSearchTitlesStatesTheBoundsItHolds(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	type parameter struct {
		Name     string `json:"name"`
		Required bool   `json:"required"`
		Schema   struct {
			MinLength int `json:"minLength"`
			MaxLength int `json:"maxLength"`
			Minimum   int `json:"minimum"`
			Maximum   int `json:"maximum"`
			Default   int `json:"default"`
		} `json:"schema"`
	}
	var document struct {
		Paths map[string]map[string]struct {
			Parameters []parameter `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	parameters := map[string]parameter{}
	for _, each := range document.Paths["/api/{version}/search"]["get"].Parameters {
		parameters[each.Name] = each
	}
	if query := parameters["q"]; !query.Required || query.Schema.MinLength != 1 || query.Schema.MaxLength != finding.MaxQueryRunes {
		t.Errorf("the contract's q = %+v, want it required, of 1 to %d characters", query, finding.MaxQueryRunes)
	}
	if from := parameters["from"]; from.Schema.MaxLength != 1024 {
		t.Errorf("the contract's from = %+v, want it of at most 1024 characters, as a list's", from)
	}
	if limit := parameters["limit"]; limit.Schema.Minimum != 1 || limit.Schema.Maximum != finding.MaxLimit || limit.Schema.Default != defaultLimit {
		t.Errorf("the contract's limit = %+v, want 1 to %d and %d when not given", limit, finding.MaxLimit, defaultLimit)
	}
}

// A found title is answered as the film or the show it is, as a list gives it.
func TestAFoundTitleIsAnsweredAsAFilmOrAShow(t *testing.T) {
	year := 1961
	for _, tc := range []struct {
		found finding.Found
		want  string
	}{
		{finding.Found{Kind: finding.Films, Entry: finding.Entry{ID: "a", Name: "Quiet Coast", Year: &year}},
			`{"film":{"id":"a","name":"Quiet Coast","label":null,"year":1961,"poster":null,"widePicture":null}}`},
		{finding.Found{Kind: finding.Shows, Entry: finding.Entry{ID: "b", Name: "Harbour"}},
			`{"show":{"id":"b","name":"Harbour","year":null,"poster":null,"widePicture":null}}`},
	} {
		got, err := json.Marshal(foundOf(tc.found))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s answered as %s, %v; want %s", tc.found.Name, got, err, tc.want)
		}
	}
}
