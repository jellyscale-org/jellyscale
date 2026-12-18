//go:build integration

package finding_test

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/finding"
	"jellyscale/internal/testenv/servertest"
)

// searched reads one page of a search: each entry as its kind and its name, and
// the cursor of the next page, empty at the end.
func (deploy *deployment) searched(query url.Values) (found []string, next string) {
	deploy.t.Helper()
	var body struct {
		Entries []map[string]struct {
			Name string `json:"name"`
		} `json:"entries"`
		Next *string `json:"next"`
	}
	deploy.decode("/api/v1/search?"+query.Encode(), &body)
	if body.Entries == nil {
		deploy.t.Fatalf("a search for %v answered no entries; it answers an empty list when it finds nothing", query)
	}
	found = []string{}
	for _, entry := range body.Entries {
		if len(entry) != 1 {
			deploy.t.Fatalf("a search for %v answered an entry of %d kinds, want one: %v", query, len(entry), entry)
		}
		for kind, title := range entry {
			found = append(found, kind+" "+title.Name)
		}
	}
	if body.Next != nil {
		next = *body.Next
	}
	return found, next
}

func (deploy *deployment) wantSearch(query string, want ...string) {
	deploy.t.Helper()
	if want == nil {
		want = []string{}
	}
	if got, next := deploy.searched(url.Values{"q": {query}}); !slices.Equal(got, want) || next != "" {
		deploy.t.Errorf("search %q = %q, next %q; want %q and no next", query, got, next, want)
	}
}

// A search finds a film by its name, and by the director and the cast that the
// enricher stored for it, a show by its name and its cast, and a film the
// provider knew nothing of by its name alone. It reads what is stored: a
// provider that is down changes nothing it finds.
func TestSearchFindsByNameAndByThePeopleTheEnricherStored(t *testing.T) {
	deploy := started(t)
	fake := newFakeTMDB(t)
	deploy.put("Quiet Coast (1961).mkv", "Bare Field (2000).mkv", "Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv")
	deploy.scan()

	// With no facts stored yet, as with metadata lookups off, the titles are
	// found by name, and no person finds any.
	deploy.wantSearch("quiet", "film Quiet Coast")
	deploy.wantSearch("QUIET coast", "film Quiet Coast")
	deploy.wantSearch("bare field", "film Bare Field")
	deploy.wantSearch("harb", "show Harbour")
	for _, person := range []string{"performer a", "director a", "performer"} {
		deploy.wantSearch(person)
	}

	clock := newFakeClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	var logs bytes.Buffer
	startEnricher(t, testPool(t, deploy), deploy, fake, clock, "search-test-key", &logs)
	servertest.WaitUntil(t, "the people of the film and of the show", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM title_enrichment e JOIN items i ON i.id = e.item_id
			WHERE i.kind IN ('film', 'show') AND e.facts->'cast' IS NOT NULL`) == 2
	})

	deploy.wantSearch("performer a", "show Harbour", "film Quiet Coast")
	deploy.wantSearch("Performer B", "show Harbour", "film Quiet Coast")
	deploy.wantSearch("director a", "film Quiet Coast")
	deploy.wantSearch("quiet", "film Quiet Coast")
	deploy.wantSearch("bare field", "film Bare Field")
	deploy.wantSearch("nobody known")

	// A film is answered as a list answers it, a show too, so that an app shows
	// each as it shows a list's.
	var entries struct {
		Entries []map[string]map[string]any `json:"entries"`
	}
	deploy.decode("/api/v1/search?q=performer+a", &entries)
	show, film := entries.Entries[0]["show"], entries.Entries[1]["film"]
	if _, labelled := show["label"]; labelled || show["year"] != float64(2012) || show["id"] == nil {
		t.Errorf("a found show = %v, want a show's list entry", show)
	}
	if label, labelled := film["label"]; !labelled || label != nil || film["year"] != float64(1961) || film["id"] == nil {
		t.Errorf("a found film = %v, want a film's list entry", film)
	}

	// A provider that fails leaves the stored facts, and search finds by them.
	fake.setMode("fail")
	clock.Add(7*24*time.Hour + time.Hour)
	servertest.WaitUntil(t, "a recorded provider failure", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM title_enrichment WHERE failure_count > 0 AND last_failure = 'provider-failed'") > 0
	})
	deploy.wantSearch("performer a", "show Harbour", "film Quiet Coast")
	deploy.wantSearch("director a", "film Quiet Coast")
}

// Pages of a search follow each other as a list's do, and a cursor is a
// search's own: no other query's, and no list's, is taken for it.
func TestSearchPagesFollowNextAndRefuseWhatIsNotTheirCursor(t *testing.T) {
	deploy := started(t)
	for _, name := range []string{"Lantern", "Lantern Hill", "Lantern Row", "Moonlit Harbour"} {
		deploy.put(name + " (2001).mkv")
	}
	deploy.scan()

	var read []string
	query := url.Values{"q": {"lantern"}, "limit": {"1"}}
	for pages := 0; ; pages++ {
		found, next := deploy.searched(query)
		if len(found) != 1 {
			t.Fatalf("a page of limit 1 holds %q", found)
		}
		read = append(read, found...)
		if next == "" {
			break
		}
		if pages > 5 {
			t.Fatalf("a search for lantern did not end: %q", read)
		}
		query.Set("from", next)
	}
	if want := []string{"film Lantern", "film Lantern Hill", "film Lantern Row"}; !slices.Equal(read, want) {
		t.Errorf("pages of one read %q, want %q", read, want)
	}

	_, searchCursor := deploy.searched(url.Values{"q": {"lantern"}, "limit": {"1"}})
	list := deploy.page("films", url.Values{"limit": {"1"}})
	for label, path := range map[string]string{
		"another query's cursor":      "/api/v1/search?q=lantern+hill&from=" + url.QueryEscape(searchCursor),
		"a list's cursor":             "/api/v1/search?q=lantern&from=" + url.QueryEscape(list.next),
		"a search's cursor in a list": "/api/v1/films?from=" + url.QueryEscape(searchCursor),
		"no cursor at all":            "/api/v1/search?q=lantern&from=",
		"a cursor of nothing":         "/api/v1/search?q=lantern&from=not-a-cursor",
	} {
		wantInvalid(t, label, deploy.get(path))
	}
}

// A search is for a signed-in device, is offered by the identity, and refuses
// what a list refuses, and a query that is none, as an invalid request; what
// has no letter or digit in it is no refusal but finds nothing.
func TestSearchIsOfferedToSignedInDevicesAndRefusesWhatItCannotRead(t *testing.T) {
	deploy := started(t)
	deploy.put("Quiet Coast (1961).mkv")
	deploy.scan()

	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	deploy.decode("/api", &identity)
	if len(identity.Versions) == 0 || !slices.Contains(identity.Versions[0].Operations, "searchTitles") {
		t.Errorf("identity does not offer searchTitles: %+v", identity.Versions)
	}
	if maximum, standard := publishedLimit(t, deploy, "/api/{version}/search"); maximum != finding.MaxLimit || standard != 60 {
		t.Errorf("the contract states a largest page of %d and a default of %d for a search, want %d and 60", maximum, standard, finding.MaxLimit)
	}

	for label, credential := range map[string]string{"no credential": "", "a credential nobody holds": "not-a-credential-4f8a2c"} {
		got := getAt(t, deploy.base, credential, "/api/v1/search?q=quiet")
		wantRefused(t, "a search with "+label, got, http.StatusUnauthorized, "not-signed-in", "sign-in")
	}

	for label, query := range map[string]string{
		"no query":                  "",
		"an empty query":            "q=",
		"a query of spaces":         "q=%20%20",
		"a query given twice":       "q=quiet&q=coast",
		"a query too long":          "q=" + strings.Repeat("a", finding.MaxQueryRunes+1),
		"a query of bytes no text":  "q=%FF%FE",
		"a null in the query":       "q=qui%00et",
		"a line break in the query": "q=qui%0Aet",
		"a limit of none":           "q=quiet&limit=0",
		"a limit above the largest": "q=quiet&limit=201",
		"a limit with a zero first": "q=quiet&limit=060",
		"a limit given twice":       "q=quiet&limit=1&limit=2",
	} {
		wantInvalid(t, label, deploy.get("/api/v1/search?"+query))
	}

	// A page found is never stored by a cache or shared across credentials.
	found := deploy.get("/api/v1/search?q=quiet")
	vary := strings.ToLower(strings.Join(found.header.Values("Vary"), ", "))
	if found.status != http.StatusOK || !strings.Contains(found.header.Get("Cache-Control"), "no-store") || !strings.Contains(vary, "authorization") {
		t.Errorf("a search: status %d, Cache-Control %q, Vary %q; want 200, no-store and a Vary on the credential", found.status, found.header.Get("Cache-Control"), vary)
	}

	// The longest query is taken; what is not a parameter is no one's concern.
	deploy.wantSearch(strings.Repeat("a", finding.MaxQueryRunes))
	if got, _ := deploy.searched(url.Values{"q": {"quiet"}, "sort": {"year"}, "elsewhere": {"1"}}); !slices.Equal(got, []string{"film Quiet Coast"}) {
		t.Errorf("a search with parameters it does not know found %q", got)
	}
	// Text that holds no letter or digit, or a mark of a pattern, finds nothing.
	for _, query := range []string{"%", "_", `\`, "'", "...", "—", "' OR 1=1 --"} {
		deploy.wantSearch(query)
	}
}
