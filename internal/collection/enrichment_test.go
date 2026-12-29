package collection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func newEnricherForTest(server *httptest.Server, key string) *Enricher {
	enricher := &Enricher{
		Key:            key,
		APIBase:        server.URL,
		ImageBase:      server.URL + "/image",
		BackdropBase:   server.URL + "/backdrop",
		HTTPClient:     server.Client(),
		MinInterval:    time.Nanosecond,
		RequestTimeout: time.Second,
		Now:            func() time.Time { return time.Unix(1700000000, 0).UTC() },
	}
	enricher.prepare()
	return enricher
}

func stateValues(t *testing.T, enricher *Enricher) map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(enricher); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "jellyscale_metadata_enrichment_state" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			values[labels["state"]] = metric.GetGauge().GetValue()
		}
	}
	return values
}

// Observability reports disabled without a key, enabled with one, and
// unavailable after a provider failure, one state at a time.
func TestEnrichmentStateIsReportedOneHot(t *testing.T) {
	disabled := &Enricher{Log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	if got := stateValues(t, disabled); got["disabled"] != 1 || got["enabled"] != 0 || got["unavailable"] != 0 || len(got) != 3 {
		t.Errorf("disabled state metric = %v, want disabled=1 and the others 0", got)
	}
	enabled := &Enricher{Key: "a-key-not-logged", Log: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	if got := stateValues(t, enabled); got["enabled"] != 1 || got["disabled"] != 0 || len(got) != 3 {
		t.Errorf("enabled state metric = %v, want enabled=1 and the others 0", got)
	}
	enabled.prepare()
	enabled.setState(stateUnavailable, failureRejected)
	if got := stateValues(t, enabled); got["unavailable"] != 1 || got["enabled"] != 0 || len(got) != 3 {
		t.Errorf("unavailable state metric = %v, want unavailable=1 and the others 0", got)
	}

	var logged bytes.Buffer
	quiet := &Enricher{Log: slog.New(slog.NewJSONHandler(&logged, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	quiet.Run(ctx)
	if !strings.Contains(logged.String(), `"msg":"metadata enrichment disabled"`) {
		t.Errorf("disabled start logged %q", logged.String())
	}
}

type recordedRequest struct {
	path  string
	query url.Values
	auth  string
}

type providerRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (recorder *providerRecorder) add(request *http.Request) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.requests = append(recorder.requests, recordedRequest{
		path: request.URL.Path, query: request.URL.Query(), auth: request.Header.Get("Authorization"),
	})
}

func (recorder *providerRecorder) all() []recordedRequest {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return append([]recordedRequest(nil), recorder.requests...)
}

// A film match sends only its locally known name and year, then fetches the
// details with credits; facts come from those responses and are bounded.
func TestMovieEnrichmentSendsOnlyNameAndYearAndExtractsBoundedFacts(t *testing.T) {
	recorder := &providerRecorder{}
	var searchJSON = `{"results":[
		{"id":999,"title":"Another Film","release_date":"1961-01-01"},
		{"id":123,"title":"Quiet Coast","release_date":"1961-04-02"},
		{"id":124,"title":"Quiet Coast","release_date":"1999-04-02"}
	]}`
	var detailsJSON = `{"id":123,"overview":"  A keeper returns.  ",
		"genres":[{"name":"Drama"},{"name":"Mystery"},{"name":"Drama"}],
		"production_companies":[{"name":"Studio One"},{"name":"Studio Two"}],
		"vote_average":7.84,
		"credits":{"cast":[
			{"name":"Performer 1"},{"name":"Performer 2"},{"name":"Performer 3"},{"name":"Performer 4"},
			{"name":"Performer 5"},{"name":"Performer 6"},{"name":"Performer 7"},{"name":"Performer 8"},
			{"name":"Performer 9"},{"name":"Performer 10"},{"name":"Performer 11"},{"name":"Performer 2"}
		],"crew":[
			{"job":"Producer","name":"Producer One"},
			{"job":"Director","name":"Director A"},
			{"job":"Director","name":"Director B"}
		]}}`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.add(request)
		switch request.URL.Path {
		case "/3/search/movie":
			io.WriteString(writer, searchJSON)
		case "/3/movie/123":
			io.WriteString(writer, detailsJSON)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "v3-key-not-logged")
	result, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961)
	if err != nil {
		t.Fatal(err)
	}
	if result.NoMatch || result.ProviderID == nil || *result.ProviderID != 123 {
		t.Fatalf("movie result = %+v", result)
	}
	if result.Facts.Description == nil || *result.Facts.Description != "A keeper returns." {
		t.Errorf("description = %v", result.Facts.Description)
	}
	if got := result.Facts.Genres; len(got) != 2 || got[0] != "Drama" || got[1] != "Mystery" {
		t.Errorf("genres = %v", got)
	}
	if result.Facts.Director == nil || *result.Facts.Director != "Director A, Director B" {
		t.Errorf("director = %v", result.Facts.Director)
	}
	if got := result.Facts.Cast; len(got) != 10 || got[0] != "Performer 1" || got[9] != "Performer 10" {
		t.Errorf("cast = %v, want ten unique names", got)
	}
	if result.Facts.Rating == nil || *result.Facts.Rating != 7.8 {
		t.Errorf("rating = %v, want 7.8", result.Facts.Rating)
	}
	if result.Facts.Studio == nil || *result.Facts.Studio != "Studio One" {
		t.Errorf("studio = %v", result.Facts.Studio)
	}

	requests := recorder.all()
	if len(requests) != 2 {
		t.Fatalf("provider got %d requests, want 2: %+v", len(requests), requests)
	}
	search := requests[0]
	if search.path != "/3/search/movie" {
		t.Errorf("first path = %q", search.path)
	}
	if search.query.Get("query") != "Quiet Coast" || search.query.Get("primary_release_year") != "1961" {
		t.Errorf("search query = %v, want only the local name and year", search.query)
	}
	if len(search.query) != 4 || search.query.Get("api_key") != "v3-key-not-logged" || search.query.Get("language") != "en-US" {
		t.Errorf("search query = %v, want query, primary_release_year, language and authentication only", search.query)
	}
	details := requests[1]
	if details.path != "/3/movie/123" {
		t.Errorf("details path = %q", details.path)
	}
	if details.query.Get("append_to_response") != "credits" || details.query.Get("language") != "en-US" || len(details.query) != 3 {
		t.Errorf("details query = %v, want append_to_response, language and authentication only", details.query)
	}
}

// A TV match sends the show's name and year, then its episode numbers alone;
// episode facts inherit the show's genres, studio and cast.
func TestEpisodeEnrichmentUsesShowFactsAndValidExactMatches(t *testing.T) {
	recorder := &providerRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.add(request)
		switch request.URL.Path {
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":55,"name":"The Harbour","first_air_date":"2012-03-01"}]}`)
		case "/3/tv/55":
			io.WriteString(writer, `{"id":55,"overview":"A harbour town.",
				"genres":[{"name":"Drama"}],
				"created_by":[{"name":"Creator A"},{"name":"Creator B"},{"name":"creator a"}],
				"production_companies":[{"name":"Harbour Works"}],
				"networks":[{"name":"Network One"}],
				"vote_average":8.44,
				"aggregate_credits":{"cast":[{"name":"Performer A"},{"name":"Performer B"}]}}`)
		case "/3/tv/55/season/2/episode/4":
			io.WriteString(writer, `{"id":704,"overview":"  A storm.  ",
				"still_path":"/still.png","vote_average":8.14,
				"crew":[{"job":"Director","name":"Director B"}],
				"guest_stars":[{"name":"Performer C"},{"name":"Performer A"}]}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "v3-key-not-logged")
	show, err := enricher.client.show(context.Background(), "The Harbour", 2012)
	if err != nil || show.NoMatch || show.ProviderID == nil || *show.ProviderID != 55 {
		t.Fatalf("show result = %+v, err %v", show, err)
	}
	if show.Facts.Creator == nil || *show.Facts.Creator != "Creator A, Creator B" {
		t.Errorf("show creator = %v, want Creator A, Creator B", show.Facts.Creator)
	}
	if show.Facts.Rating == nil || *show.Facts.Rating != 8.4 {
		t.Errorf("show rating = %v, want 8.4", show.Facts.Rating)
	}
	episode, err := enricher.client.episode(context.Background(), *show.ProviderID, 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	merged := mergeShowFacts(episode.Facts, show.Facts)
	if merged.Creator != nil {
		t.Errorf("episode inherited show creator = %v", merged.Creator)
	}
	if merged.Genres == nil || len(merged.Genres) != 1 || merged.Genres[0] != "Drama" {
		t.Errorf("merged genres = %v", merged.Genres)
	}
	if merged.Studio == nil || *merged.Studio != "Harbour Works" {
		t.Errorf("merged studio = %v", merged.Studio)
	}
	if got := merged.Cast; len(got) != 3 || got[0] != "Performer A" || got[1] != "Performer B" || got[2] != "Performer C" {
		t.Errorf("merged cast = %v", got)
	}
	if merged.Director == nil || *merged.Director != "Director B" || merged.Rating == nil || *merged.Rating != 8.1 {
		t.Errorf("episode facts = %+v", merged)
	}
	if factsEmpty(Facts{Creator: show.Facts.Creator}) {
		t.Error("show with only creator was treated as empty facts")
	}
	if got := creatorOf(nil); got != nil {
		t.Errorf("creatorOf(nil) = %v, want nil", *got)
	}
	if got := creatorOf([]named{{Name: "  "}, {Name: "Creator X"}, {Name: "creator x"}, {Name: "Creator Y"}}); got == nil || *got != "Creator X, Creator Y" {
		t.Errorf("creatorOf(dupes) = %v, want Creator X, Creator Y", got)
	}
	if episode.StillPath != "/still.png" || episode.ProviderID == nil || *episode.ProviderID != 704 {
		t.Errorf("episode still/provenance = %+v", episode)
	}

	requests := recorder.all()
	if len(requests) != 3 {
		t.Fatalf("provider got %d requests, want 3: %+v", len(requests), requests)
	}
	tvSearch := requests[0]
	if tvSearch.query.Get("first_air_date_year") != "2012" || tvSearch.query.Get("query") != "The Harbour" || tvSearch.query.Get("language") != "en-US" || len(tvSearch.query) != 4 {
		t.Errorf("TV search query = %v", tvSearch.query)
	}
	if tvDetails := requests[1]; tvDetails.path != "/3/tv/55" || tvDetails.query.Get("append_to_response") != "aggregate_credits" || tvDetails.query.Get("language") != "en-US" || len(tvDetails.query) != 3 {
		t.Errorf("TV details request = %+v", tvDetails)
	}
	episodeRequest := requests[2]
	if episodeRequest.path != "/3/tv/55/season/2/episode/4" || episodeRequest.query.Get("api_key") != "v3-key-not-logged" || episodeRequest.query.Get("language") != "en-US" || len(episodeRequest.query) != 2 {
		t.Errorf("episode request = %+v", episodeRequest)
	}
}

// A JWT-shaped key goes in the Authorization header, never the URL.
func TestBearerKeyStaysOutOfTheURL(t *testing.T) {
	key := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.signature"
	recorder := &providerRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.add(request)
		io.WriteString(writer, `{"results":[]}`)
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, key)
	result, err := enricher.client.show(context.Background(), "No Such Show", 2001)
	if err != nil || !result.NoMatch {
		t.Fatalf("show result = %+v, err %v", result, err)
	}
	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("got %d requests", len(requests))
	}
	if requests[0].auth != "Bearer "+key {
		t.Errorf("Authorization = %q, want bearer token", requests[0].auth)
	}
	if requests[0].query.Has("api_key") {
		t.Errorf("bearer request carried api_key in its URL: %v", requests[0].query)
	}
}

// Matching requires one exact, case-insensitive name with the local year when
// known; no details call is made when nothing is certain.
func TestMatchingRequiresOneExactNameAndYear(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		year   int
		show   bool
		answer string
		wantID int64
	}{
		{"exact", "Quiet Coast", 1961, false, `{"results":[{"id":1,"title":"quiet coast","release_date":"1961-02-01"}]}`, 1},
		{"wrong year", "Quiet Coast", 1961, false, `{"results":[{"id":1,"title":"Quiet Coast","release_date":"1962-02-01"}]}`, 0},
		{"another name", "Quiet Coast", 1961, false, `{"results":[{"id":1,"title":"Quiet Coastline","release_date":"1961-02-01"}]}`, 0},
		{"ambiguous", "Quiet Coast", 1961, false, `{"results":[{"id":1,"title":"Quiet Coast","release_date":"1961-02-01"},{"id":2,"title":"Quiet Coast","release_date":"1961-03-01"}]}`, 0},
		{"no local year but ambiguous", "Quiet Coast", 0, false, `{"results":[{"id":1,"title":"Quiet Coast","release_date":"1961-02-01"},{"id":2,"title":"Quiet Coast","release_date":"1991-03-01"}]}`, 0},
		{"no local year unique", "Quiet Coast", 0, false, `{"results":[{"id":7,"title":"quiet coast","release_date":"1961-02-01"}]}`, 7},
		{"show exact", "The Harbour", 2012, true, `{"results":[{"id":9,"name":"The Harbour","first_air_date":"2012-04-01"}]}`, 9},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			var detailsCalls int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if strings.HasSuffix(request.URL.Path, "/alternative_titles") || strings.HasSuffix(request.URL.Path, "/translations") {
					io.WriteString(writer, "{}")
					return
				}
				if strings.Contains(request.URL.Path, "/tv/") || strings.Contains(request.URL.Path, "/movie/") {
					detailsCalls++
					io.WriteString(writer, "{}")
					return
				}
				if request.URL.Path == "/3/search/movie" || request.URL.Path == "/3/search/tv" {
					io.WriteString(writer, item.answer)
					return
				}
				http.NotFound(writer, request)
			}))
			defer server.Close()
			enricher := newEnricherForTest(server, "key")
			var result providerResult
			var err error
			if item.show {
				result, err = enricher.client.show(context.Background(), item.query, item.year)
			} else {
				result, err = enricher.client.movie(context.Background(), item.query, item.year)
			}
			if err != nil {
				t.Fatal(err)
			}
			if item.wantID == 0 {
				if !result.NoMatch {
					t.Errorf("result = %+v, want no-match", result)
				}
				if detailsCalls != 0 {
					t.Errorf("details called %d times for an uncertain match", detailsCalls)
				}
				return
			}
			if result.NoMatch || result.ProviderID == nil || *result.ProviderID != item.wantID {
				t.Errorf("result = %+v, want provider id %d", result, item.wantID)
			}
		})
	}
}

// Punctuation-only differences resolve one matching year, while ambiguity,
// different years, different words, distinguishing symbols and unspaced words
// stay refused; an exact match still wins over a punctuation variant.
func TestMatchingAcceptsOnlyUniquePunctuationDifference(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		year   int
		show   bool
		answer string
		wantID int64
	}{
		{
			"colon and dash", "Iron-Fox Into the Iron-Verse", 2011, false,
			`{"results":[{"id":11,"title":"Iron-Fox: Into the Iron-Verse","release_date":"2011-04-02"}]}`, 11,
		},
		{
			"unicode punctuation and spaces", "Iron-Fox:\tInto  the Iron-Verse!", 2011, false,
			`{"results":[{"id":12,"title":"  Iron-Fox – Into the Iron-Verse  ","release_date":"2011-04-02"}]}`, 12,
		},
		{
			"ampersand separates words", "Wind&Tide", 2004, false,
			`{"results":[{"id":13,"title":"Wind & Tide","release_date":"2004-03-05"}]}`, 13,
		},
		{
			"curly and straight apostrophe", "Can’t Turn Back", 1999, false,
			`{"results":[{"id":14,"title":"Can't Turn Back","release_date":"1999-08-07"}]}`, 14,
		},
		{
			"show punctuation", "Harbour the Lantern", 2003, true,
			`{"results":[{"id":15,"name":"Harbour: The Lantern","first_air_date":"2003-05-06"}]}`, 15,
		},
		{
			"ambiguous punctuation names", "Iron-Fox Into the Iron-Verse", 2011, false,
			`{"results":[{"id":21,"title":"Iron-Fox: Into the Iron-Verse","release_date":"2011-04-02"},{"id":22,"title":"Iron Fox Into the Iron Verse","release_date":"2011-04-03"}]}`, 0,
		},
		{
			"ambiguous exact names", "Lantern Coast", 2002, false,
			`{"results":[{"id":23,"title":"Lantern Coast","release_date":"2002-01-01"},{"id":24,"title":"Lantern Coast","release_date":"2002-02-02"}]}`, 0,
		},
		{
			"punctuation name wrong year", "Iron-Fox Into the Iron-Verse", 2011, false,
			`{"results":[{"id":25,"title":"Iron-Fox: Into the Iron-Verse","release_date":"2012-04-02"}]}`, 0,
		},
		{
			"punctuation name different film", "Iron-Fox Into the Iron-Verse", 2011, false,
			`{"results":[{"id":26,"title":"Iron-Fox Beyond the Iron-Verse","release_date":"2011-04-02"}]}`, 0,
		},
		{
			"missing word", "Iron-Fox Into the Iron-Verse", 2011, false,
			`{"results":[{"id":27,"title":"Iron-Fox Into Iron-Verse","release_date":"2011-04-02"}]}`, 0,
		},
		{
			"punctuation keeps word break", "Iron-Fox", 2001, false,
			`{"results":[{"id":28,"title":"IronFox","release_date":"2001-06-01"}]}`, 0,
		},
		{
			"ampersand is not and", "Wind & Tide", 2004, false,
			`{"results":[{"id":29,"title":"Wind and Tide","release_date":"2004-03-05"}]}`, 0,
		},
		{
			"contraction is not omitted apostrophe", "Its Time", 1998, false,
			`{"results":[{"id":30,"title":"It's Time","release_date":"1998-09-09"}]}`, 0,
		},
		{
			"show punctuation wrong year", "Harbour the Lantern", 2003, true,
			`{"results":[{"id":31,"name":"Harbour: The Lantern","first_air_date":"2004-05-06"}]}`, 0,
		},
		{
			"percent is preserved", "Orbit 100%", 2005, false,
			`{"results":[{"id":32,"title":"Orbit 100","release_date":"2005-01-01"}]}`, 0,
		},
		{
			"hash is preserved", "Case #1", 2005, false,
			`{"results":[{"id":33,"title":"Case 1","release_date":"2005-01-01"}]}`, 0,
		},
		{
			"at sign is preserved", "Mail @ Home", 2005, false,
			`{"results":[{"id":34,"title":"Mail Home","release_date":"2005-01-01"}]}`, 0,
		},
		{
			"asterisk is preserved", "Star*", 2005, false,
			`{"results":[{"id":35,"title":"Star","release_date":"2005-01-01"}]}`, 0,
		},
		{
			"empty normalized punctuation refused", "...", 2006, false,
			`{"results":[{"id":36,"title":"---","release_date":"2006-01-01"}]}`, 0,
		},
		{
			"exact punctuation name matches", "...", 2006, false,
			`{"results":[{"id":37,"title":"...","release_date":"2006-01-01"}]}`, 37,
		},
		{
			"same ID duplicates across punctuation variants", "Iron Fox", 2007, false,
			`{"results":[{"id":38,"title":"Iron-Fox","release_date":"2007-01-01"},{"id":38,"title":"Iron: Fox","release_date":"2007-01-02"}]}`, 38,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			var searchCalls, detailsCalls int
			var searchQuery, detailsPath string
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch {
				case request.URL.Path == "/3/search/movie" || request.URL.Path == "/3/search/tv":
					searchCalls++
					searchQuery = request.URL.Query().Get("query")
					io.WriteString(writer, item.answer)
				case strings.HasSuffix(request.URL.Path, "/alternative_titles") || strings.HasSuffix(request.URL.Path, "/translations"):
					io.WriteString(writer, "{}")
				case strings.HasPrefix(request.URL.Path, "/3/movie/") || strings.HasPrefix(request.URL.Path, "/3/tv/"):
					detailsCalls++
					detailsPath = request.URL.Path
					io.WriteString(writer, "{}")
				default:
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			enricher := newEnricherForTest(server, "key")
			var result providerResult
			var err error
			if item.show {
				result, err = enricher.client.show(context.Background(), item.query, item.year)
			} else {
				result, err = enricher.client.movie(context.Background(), item.query, item.year)
			}
			if err != nil {
				t.Fatal(err)
			}
			if searchCalls != 1 || searchQuery != item.query {
				t.Errorf("search calls %d query %q, want one raw query %q", searchCalls, searchQuery, item.query)
			}
			if item.wantID == 0 {
				if !result.NoMatch || detailsCalls != 0 || detailsPath != "" {
					t.Errorf("result = %+v, details calls %d path %q, want no-match with no details", result, detailsCalls, detailsPath)
				}
				return
			}
			wantPath := "/3/movie/" + strconv.FormatInt(item.wantID, 10)
			if item.show {
				wantPath = "/3/tv/" + strconv.FormatInt(item.wantID, 10)
			}
			if result.NoMatch || result.ProviderID == nil || *result.ProviderID != item.wantID {
				t.Errorf("result = %+v, want provider id %d", result, item.wantID)
			}
			if detailsCalls != 1 || detailsPath != wantPath {
				t.Errorf("details calls %d path %q, want one request to %q", detailsCalls, detailsPath, wantPath)
			}
		})
	}
}

func TestExactTitleMatchWinsOverPunctuationVariant(t *testing.T) {
	var searchQuery, detailsPath string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			searchQuery = request.URL.Query().Get("query")
			io.WriteString(writer, `{"results":[
				{"id":31,"title":"Iron-Fox: Into the Iron-Verse","release_date":"2011-04-02"},
				{"id":32,"title":"Iron-Fox Into the Iron-Verse","release_date":"2011-04-02"}
			]}`)
		case "/3/movie/32":
			detailsPath = request.URL.Path
			io.WriteString(writer, "{}")
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "key")
	result, err := enricher.client.movie(context.Background(), "Iron-Fox Into the Iron-Verse", 2011)
	if err != nil {
		t.Fatal(err)
	}
	if result.NoMatch || result.ProviderID == nil || *result.ProviderID != 32 {
		t.Errorf("result = %+v, want exact match id 32", result)
	}
	if searchQuery != "Iron-Fox Into the Iron-Verse" || detailsPath != "/3/movie/32" {
		t.Errorf("search query %q, details path %q", searchQuery, detailsPath)
	}
}

// Every provider failure is a fixed reason with no key or provider text in it,
// and a Retry-After moves the client's next allowed request.
func TestProviderFailuresAreFixedReasonsWithoutTheKey(t *testing.T) {
	const key = "never-log-this-tmdb-key"
	fixed := time.Unix(1700000000, 0).UTC()
	cases := []struct {
		name       string
		status     int
		header     map[string]string
		body       func(http.ResponseWriter)
		timeout    time.Duration
		wantReason string
		wantRetry  time.Duration
	}{
		{"unauthorized", 401, nil, nil, 0, failureRejected, 0},
		{"forbidden", 403, nil, nil, 0, failureRejected, 0},
		{"rate limited", 429, map[string]string{"Retry-After": "7"}, nil, 0, failureRateLimited, 7 * time.Second},
		{"server failed", 503, nil, nil, 0, failureProvider, 0},
		{"bad status", 204, nil, nil, 0, failureBadResponse, 0},
		{"bad json", 200, nil, func(w http.ResponseWriter) { io.WriteString(w, "{not json") }, 0, failureBadResponse, 0},
		{"oversized json", 200, nil, func(w http.ResponseWriter) { io.WriteString(w, strings.Repeat(" ", tmdbJSONLimit+1)) }, 0, failureBadResponse, 0},
		{"timeout", 200, nil, nil, 30 * time.Millisecond, failureTimeout, 0},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				for name, value := range item.header {
					writer.Header().Set(name, value)
				}
				if item.timeout > 0 {
					writer.WriteHeader(http.StatusOK)
					if flusher, ok := writer.(http.Flusher); ok {
						flusher.Flush()
					}
					<-request.Context().Done()
					return
				}
				if item.body != nil {
					item.body(writer)
					return
				}
				writer.WriteHeader(item.status)
			}))
			defer server.Close()
			enricher := &Enricher{
				Key: key, APIBase: server.URL, ImageBase: server.URL, HTTPClient: server.Client(),
				MinInterval: time.Nanosecond, RequestTimeout: 5 * time.Second,
				Now: func() time.Time { return fixed },
			}
			if item.timeout > 0 {
				enricher.RequestTimeout = item.timeout
			}
			enricher.prepare()
			_, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961)
			if err == nil {
				t.Fatal("provider failure answered nil")
			}
			var failed *providerError
			if !errors.As(err, &failed) {
				t.Fatalf("error = %T %v, want providerError", err, err)
			}
			if failed.reason != item.wantReason {
				t.Errorf("reason = %q, want %q", failed.reason, item.wantReason)
			}
			if failed.retryAfter != item.wantRetry {
				t.Errorf("retryAfter = %v, want %v", failed.retryAfter, item.wantRetry)
			}
			if strings.Contains(err.Error(), key) {
				t.Errorf("error text carries the key: %q", err.Error())
			}
			if item.wantRetry > 0 {
				enricher.client.mu.Lock()
				next := enricher.client.next
				enricher.client.mu.Unlock()
				if next.Before(fixed.Add(item.wantRetry)) {
					t.Errorf("next request at %v, want at or after %v", next, fixed.Add(item.wantRetry))
				}
			}
		})
	}

	t.Run("redirects are refused and never followed", func(t *testing.T) {
		var reached int
		target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
		defer target.Close()
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, target.URL, http.StatusFound)
		}))
		defer server.Close()
		enricher := newEnricherForTest(server, key)
		_, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961)
		var failed *providerError
		if !errors.As(err, &failed) || failed.reason != failureBadResponse {
			t.Fatalf("redirect error = %v, want %s", err, failureBadResponse)
		}
		if reached != 0 {
			t.Errorf("redirect target reached %d times", reached)
		}
	})

	t.Run("unreachable provider", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		address := server.URL
		server.Close()
		enricher := &Enricher{Key: key, APIBase: address, ImageBase: address, HTTPClient: &http.Client{},
			MinInterval: time.Nanosecond, RequestTimeout: time.Second}
		enricher.prepare()
		_, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961)
		var failed *providerError
		if !errors.As(err, &failed) || failed.reason != failureUnreachable {
			t.Fatalf("unreachable error = %v, want %s", err, failureUnreachable)
		}
	})
}

func TestRetryAfterParsingIsBounded(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"7", 7 * time.Second},
		{"0", time.Second},
		{"-5", time.Second},
		{"999999", 24 * time.Hour},
		{"", time.Second},
		{"not a date", time.Second},
		{now.Add(30 * time.Second).Format(http.TimeFormat), 30 * time.Second},
	}
	for _, item := range cases {
		if got := parseRetryAfter(item.value, now); got != item.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", item.value, got, item.want)
		}
	}
}

func stillPNG(t *testing.T, shade uint8) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for x := range 8 {
		for y := range 6 {
			canvas.Set(x, y, color.RGBA{R: shade, G: 140, B: 200, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testStillPNG(t *testing.T) []byte { return stillPNG(t, 30) }

// A still is downloaded only from a bounded image path, its bytes are checked
// to be a real bounded image, and the key names its content.
func TestStillDownloadValidatesPathTypeAndBounds(t *testing.T) {
	valid := testStillPNG(t)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		switch request.URL.Path {
		case "/image/ok.png":
			writer.Write(valid)
		case "/image/bad.txt":
			io.WriteString(writer, "not an image")
		case "/image/truncated.png":
			writer.Write([]byte("\x89PNG\r\n\x1a\nshort"))
		case "/image/huge.png":
			writer.Write(bytes.Repeat([]byte{'x'}, tmdbImageLimit+1))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "key")

	for _, path := range []string{"", "/a?b", "/../ok.png", "//host/ok.png", "/ok.png\\x", "http://example.test/ok.png"} {
		if _, err := enricher.client.image(context.Background(), path); !errors.As(err, new(*providerError)) {
			t.Errorf("image path %q: err %v, want providerError", path, err)
		}
	}
	if requests != 0 {
		t.Fatalf("an invalid image path made %d requests", requests)
	}

	fetched, err := enricher.client.image(context.Background(), "/ok.png")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fetched.bytes, valid) || fetched.extension != ".png" {
		t.Fatalf("downloaded still = %d bytes, ext %q", len(fetched.bytes), fetched.extension)
	}
	named := fetched.forItem("episode-id")
	if !strings.HasPrefix(named.key, "metadata/stills/episode-id/") || !strings.HasSuffix(named.key, ".png") ||
		!strings.Contains(named.key, fetched.sha256) {
		t.Errorf("still key = %q, want item id, content digest and extension", named.key)
	}

	for _, path := range []string{"/bad.txt", "/truncated.png", "/huge.png"} {
		if _, err := enricher.client.image(context.Background(), path); !errors.As(err, new(*providerError)) {
			t.Errorf("image %s: err %v, want providerError", path, err)
		}
	}
	if _, err := enricher.client.image(context.Background(), "/missing.png"); !isNotFound(err) {
		t.Errorf("missing image error = %v, want not-found", err)
	}
}

func TestRatingFactsAreBoundedAndRounded(t *testing.T) {
	zero, eleven, nope, good := 0.0, 11.0, 7.84, 9.96
	for _, item := range []struct {
		value *float64
		want  *float64
	}{
		{nil, nil}, {&zero, nil}, {&eleven, nil}, {&nope, ptrFloat(7.8)}, {&good, ptrFloat(10)},
	} {
		got := ratingOf(item.value)
		if (got == nil) != (item.want == nil) || (got != nil && *got != *item.want) {
			t.Errorf("ratingOf(%v) = %v, want %v", item.value, got, item.want)
		}
	}
}

func ptrFloat(value float64) *float64 { return &value }

// A JWT-shaped key authorizes API calls only: an image request carries neither
// Authorization nor api_key.
func TestImageRequestsCarryNeitherBearerNorAPIKey(t *testing.T) {
	const key = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.super-secret-signature"
	recorder := &providerRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.add(request)
		if strings.HasPrefix(request.URL.Path, "/image/") {
			writer.Write(stillPNG(t, 40))
			return
		}
		io.WriteString(writer, `{"results":[]}`)
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, key)
	fetched, err := enricher.client.image(context.Background(), "/still.png")
	if err != nil {
		t.Fatal(err)
	}
	if fetched.extension != ".png" || len(fetched.bytes) == 0 {
		t.Fatalf("fetched still = %+v", fetched)
	}
	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("image made %d requests, want 1", len(requests))
	}
	if requests[0].auth != "" {
		t.Errorf("image request carried Authorization %q", requests[0].auth)
	}
	if requesting := requests[0].path; requesting != "/image/still.png" {
		t.Errorf("image path = %q", requesting)
	}
	if len(requests[0].query) != 0 {
		t.Errorf("image query = %v, want none", requests[0].query)
	}
	// The same key still authorizes an API call as a bearer token out of the URL.
	if _, err := enricher.client.movie(context.Background(), "No Such Film", 2000); err != nil {
		t.Fatal(err)
	}
	all := recorder.all()
	if len(all) != 2 || all[1].auth != "Bearer "+key || all[1].query.Has("api_key") {
		t.Errorf("API request after image = %+v", all)
	}
}

// Provider answers must be JSON objects, real images and bounded facts.
func TestProviderAnswersRejectNullForgedWebPAndBoundFacts(t *testing.T) {
	var mode string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			switch mode {
			case "null":
				io.WriteString(writer, "null")
			case "array":
				io.WriteString(writer, "[]")
			case "details-ready":
				io.WriteString(writer, `{"results":[{"id":7,"title":"Quiet Coast","release_date":"1961-01-01"}]}`)
			default:
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/7":
			if mode == "details-null" {
				io.WriteString(writer, "null")
				return
			}
			io.WriteString(writer, `{}`)
		case "/image/forged.webp":
			writer.Write([]byte("RIFF0000WEBP<html><body>not a webp image at all</body></html>"))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "v3-key-not-logged")

	for _, kind := range []string{"null", "array"} {
		mode = kind
		if _, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961); !errors.As(err, new(*providerError)) {
			t.Errorf("%s search answer error = %v, want providerError", kind, err)
		}
	}
	mode = "details-ready"
	enricher = newEnricherForTest(server, "v3-key-not-logged")
	// Turn the details answer into null by overwriting the handler's mode choice
	// through a server that answers null on the details path.
	nullServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/3/search/movie" {
			io.WriteString(writer, `{"results":[{"id":7,"title":"Quiet Coast","release_date":"1961-01-01"}]}`)
			return
		}
		io.WriteString(writer, "null")
	}))
	defer nullServer.Close()
	if _, err := newEnricherForTest(nullServer, "v3-key-not-logged").client.movie(context.Background(), "Quiet Coast", 1961); !errors.As(err, new(*providerError)) {
		t.Errorf("null details answer error = %v, want providerError", err)
	}

	if _, err := enricher.client.image(context.Background(), "/forged.webp"); !errors.As(err, new(*providerError)) {
		t.Errorf("forged WebP error = %v, want providerError", err)
	}

	long := strings.Repeat("x", 50000)
	if got := textPointer("  " + long + "  "); got == nil || len(*got) != maxDescriptionBytes {
		t.Errorf("bounded description length = %d, want %d", len(valueOf(got)), maxDescriptionBytes)
	}
	genres := make([]named, 100)
	for index := range genres {
		genres[index] = named{Name: strconv.Itoa(index) + strings.Repeat("g", 1000)}
	}
	boundedGenres := namesOf(genres, maxGenreCount)
	if len(boundedGenres) != maxGenreCount || len(boundedGenres[0]) != maxNameBytes {
		t.Errorf("bounded genres = %d entries, first %d bytes", len(boundedGenres), len(boundedGenres[0]))
	}
	cast := make([]castMember, 100)
	for index := range cast {
		cast[index] = castMember{Name: strconv.Itoa(index) + strings.Repeat("c", 1000)}
	}
	boundedCast := namesOfCast(cast, maxCastCount)
	if len(boundedCast) != maxCastCount || len(boundedCast[0]) != maxNameBytes {
		t.Errorf("bounded cast = %d entries, first %d bytes", len(boundedCast), len(boundedCast[0]))
	}
	crew := make([]crewMember, 300)
	for index := range crew {
		crew[index] = crewMember{Job: "Director", Name: "Director " + strconv.Itoa(index) + long}
	}
	director := directorOf(crew)
	if director == nil || len(*director) > maxDescriptionBytes || strings.Count(*director, ", ") != maxDirectorCount-1 {
		t.Errorf("bounded director %q: %d bytes, %d names", valueOf(director), len(valueOf(director)), strings.Count(valueOf(director), ", ")+1)
	}
	studio := studioOf([]named{{Name: " " + long}})
	if studio == nil || len(*studio) != maxNameBytes {
		t.Errorf("bounded studio length = %d, want %d", len(valueOf(studio)), maxNameBytes)
	}
}

func valueOf(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// A blank film name is no match without contacting the provider, and the
// search filters by primary release year.
func TestBlankMovieNameSkipsProviderAndSearchUsesPrimaryYear(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		io.WriteString(writer, `{"results":[]}`)
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "key")
	result, err := enricher.client.movie(context.Background(), "   ", 1961)
	if err != nil || !result.NoMatch || requests != 0 {
		t.Fatalf("blank movie = %+v, %v, requests %d", result, err, requests)
	}
	if _, err := enricher.client.movie(context.Background(), "Quiet Coast", 1961); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("search made %d requests", requests)
	}
}

// A movie's and a show's details name the poster and the backdrop the provider
// has for them, and none where it has none.
func TestMovieAndShowDetailsNameTheirPictures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			io.WriteString(writer, `{"results":[{"id":1,"title":"Named","release_date":"2001-01-01"},{"id":2,"title":"Bare","release_date":"2001-01-01"}]}`)
		case "/3/movie/1":
			io.WriteString(writer, `{"id":1,"overview":"A film.","poster_path":"/film-poster.png","backdrop_path":"/film-backdrop.jpg"}`)
		case "/3/movie/2":
			io.WriteString(writer, `{"id":2,"overview":"A film.","poster_path":null,"backdrop_path":null}`)
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":3,"name":"Named","first_air_date":"2001-01-01"},{"id":4,"name":"Bare","first_air_date":"2001-01-01"}]}`)
		case "/3/tv/3":
			io.WriteString(writer, `{"id":3,"overview":"A show.","poster_path":"/show-poster.png","backdrop_path":"/show-backdrop.jpg"}`)
		case "/3/tv/4":
			io.WriteString(writer, `{"id":4,"overview":"A show."}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "key")
	ctx := context.Background()
	for _, each := range []struct {
		what             string
		find             func(string) (providerResult, error)
		name             string
		poster, backdrop string
	}{
		{"a film with pictures", func(name string) (providerResult, error) { return enricher.client.movie(ctx, name, 2001) }, "Named", "/film-poster.png", "/film-backdrop.jpg"},
		{"a film without", func(name string) (providerResult, error) { return enricher.client.movie(ctx, name, 2001) }, "Bare", "", ""},
		{"a show with pictures", func(name string) (providerResult, error) { return enricher.client.show(ctx, name, 2001) }, "Named", "/show-poster.png", "/show-backdrop.jpg"},
		{"a show without", func(name string) (providerResult, error) { return enricher.client.show(ctx, name, 2001) }, "Bare", "", ""},
	} {
		got, err := each.find(each.name)
		if err != nil || got.NoMatch {
			t.Fatalf("%s: %+v, %v", each.what, got, err)
		}
		if got.PosterPath != each.poster || got.BackdropPath != each.backdrop {
			t.Errorf("%s: poster %q and backdrop %q, want %q and %q", each.what, got.PosterPath, got.BackdropPath, each.poster, each.backdrop)
		}
	}
}

func sizedPNG(t *testing.T, width, height int, shade uint8) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := range width {
		for y := range height {
			canvas.Set(x, y, color.RGBA{R: shade, G: 90, B: 160, A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func sizedJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// orientedJPEG is a JPEG with an EXIF segment first that gives its orientation.
func orientedJPEG(picture []byte, orientation int) []byte {
	order := binary.LittleEndian
	exif := order.AppendUint32([]byte("Exif\x00\x00II*\x00"), 8)
	exif = order.AppendUint16(exif, 1)      // One entry:
	exif = order.AppendUint16(exif, 0x0112) // the orientation,
	exif = order.AppendUint16(exif, 3)      // a short,
	exif = order.AppendUint32(exif, 1)      // one of them.
	exif = order.AppendUint32(exif, uint32(orientation))
	exif = order.AppendUint32(exif, 0) // No second directory.
	segment := binary.BigEndian.AppendUint16([]byte{0xff, 0xd8, 0xff, 0xe1}, uint16(len(exif)+2))
	return append(append(segment, exif...), picture[2:]...)
}

// A poster comes from the image base and a backdrop from its own, neither sent
// the credential; each is read for its size, and a backdrop that is not wider
// than tall is not one.
func TestPictureDownloadsReadTheirSizeAndABackdropIsWiderThanTall(t *testing.T) {
	recorder := &providerRecorder{}
	upright, wide, square := sizedPNG(t, 18, 32, 40), sizedPNG(t, 32, 18, 80), sizedPNG(t, 24, 24, 120)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.add(request)
		switch request.URL.Path {
		case "/image/poster.png", "/backdrop/upright.png":
			writer.Write(upright)
		case "/backdrop/wide.png":
			writer.Write(wide)
		case "/backdrop/square.png":
			writer.Write(square)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	enricher := newEnricherForTest(server, "key")
	ctx := context.Background()

	poster, err := enricher.client.image(ctx, "/poster.png")
	if err != nil || poster.width != 18 || poster.height != 32 {
		t.Fatalf("poster = %dx%d, %v, want 18x32", poster.width, poster.height, err)
	}
	backdrop, err := enricher.client.backdrop(ctx, "/wide.png")
	if err != nil || backdrop.width != 32 || backdrop.height != 18 || !bytes.Equal(backdrop.bytes, wide) {
		t.Fatalf("backdrop = %dx%d, %v, want 32x18", backdrop.width, backdrop.height, err)
	}
	for _, path := range []string{"/upright.png", "/square.png"} {
		var failed *providerError
		if _, err := enricher.client.backdrop(ctx, path); !errors.As(err, &failed) || failed.reason != failureBadResponse || failed.notFound {
			t.Errorf("the backdrop %s gave %v, want a bad response that is not a missing one", path, err)
		}
	}
	if _, err := enricher.client.backdrop(ctx, "/absent.png"); !isNotFound(err) {
		t.Errorf("a missing backdrop gave %v, want not found", err)
	}
	for _, request := range recorder.all() {
		if request.auth != "" || len(request.query) != 0 {
			t.Errorf("the picture request %s carried authorization %q and query %v", request.path, request.auth, request.query)
		}
	}
	if got := len(recorder.all()); got != 5 {
		t.Errorf("the pictures made %d requests, want 5", got)
	}
}

// The provider serves JPEG, which is read for its size and kept under its own
// extension like any other picture.
func TestAProviderJPEGIsReadForItsSizeAndKeepsItsExtension(t *testing.T) {
	var data bytes.Buffer
	if err := jpeg.Encode(&data, image.NewRGBA(image.Rect(0, 0, 20, 30)), nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Write(data.Bytes())
	}))
	defer server.Close()

	poster, err := newEnricherForTest(server, "key").client.image(context.Background(), "/poster.jpg")
	if err != nil || poster.width != 20 || poster.height != 30 || poster.extension != ".jpg" {
		t.Fatalf("poster = %dx%d %q, %v, want 20x30 .jpg", poster.width, poster.height, poster.extension, err)
	}
}

// A picture is sized as it is shown: EXIF orientations 5 to 8 turn a JPEG a
// quarter, so its width and height are the other way about, while any other
// JPEG, a PNG and a WebP are as stored.
func TestAPictureIsSizedAsItIsShown(t *testing.T) {
	type picture struct {
		name          string
		data          []byte
		width, height int // As shown.
	}
	stored := sizedJPEG(t, 32, 18)
	pictures := []picture{
		{"a JPEG with no orientation", stored, 32, 18},
		{"a PNG", sizedPNG(t, 32, 18, 40), 32, 18},
		// The head of an extended WebP, which states its size.
		{"a WebP", []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x1f\x00\x00\x11\x00\x00"), 32, 18},
	}
	for orientation := 1; orientation <= 8; orientation++ {
		width, height := 32, 18
		if orientation >= 5 {
			width, height = height, width
		}
		pictures = append(pictures, picture{"a JPEG of orientation " + strconv.Itoa(orientation), orientedJPEG(stored, orientation), width, height})
	}
	for _, each := range pictures {
		if _, width, height, ok := imageFormat(each.data); !ok || width != each.width || height != each.height {
			t.Errorf("%s is %dx%d (read: %v), want %dx%d", each.name, width, height, ok, each.width, each.height)
		}
	}
}

// A backdrop is wider than tall as it is shown: a JPEG stored upright that its
// EXIF turns wide is one, and a JPEG stored wide that its EXIF turns upright is
// not.
func TestABackdropIsWiderThanTallAsItIsShown(t *testing.T) {
	turnedWide, turnedUpright := orientedJPEG(sizedJPEG(t, 18, 32), 6), orientedJPEG(sizedJPEG(t, 32, 18), 6)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/backdrop/wide.jpg":
			writer.Write(turnedWide)
		case "/backdrop/upright.jpg":
			writer.Write(turnedUpright)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client := newEnricherForTest(server, "key").client

	backdrop, err := client.backdrop(context.Background(), "/wide.jpg")
	if err != nil || backdrop.width != 32 || backdrop.height != 18 {
		t.Errorf("a JPEG stored upright and turned wide = %dx%d, %v, want a 32x18 backdrop", backdrop.width, backdrop.height, err)
	}
	var failed *providerError
	if _, err := client.backdrop(context.Background(), "/upright.jpg"); !errors.As(err, &failed) || failed.reason != failureBadResponse || failed.notFound {
		t.Errorf("a JPEG stored wide and turned upright gave %v, want a bad response that is not a missing one", err)
	}
}

// Movie and show responses persist normalized ISO 639-3 original languages,
// episodes inherit the show's original language, and ambiguous codes such as
// xx, cn, mul, mis and zxx are dropped.
func TestEnrichmentStoresNormalizedOriginalLanguageAndDropsAmbiguousCodes(t *testing.T) {
	lang := "en"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			io.WriteString(writer, `{"results":[{"id":10,"title":"Sample","release_date":"2020-01-01"}]}`)
		case "/3/movie/10":
			io.WriteString(writer, `{"id":10,"original_language":"`+lang+`"}`)
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":20,"name":"Sample Show","first_air_date":"2020-01-01"}]}`)
		case "/3/tv/20":
			io.WriteString(writer, `{"id":20,"original_language":"`+lang+`"}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client := newEnricherForTest(server, "key").client

	for _, each := range []struct {
		raw  string
		want string
	}{
		{"en", "eng"},
		{"no", "nor"},
		{"nb", "nob"},
		{"nn", "nno"},
		{"zh", "zho"},
		{"cmn", "cmn"},
		{"pt-BR", "por"},
		{"xx", ""},
		{"cn", ""},
		{"sh", ""},
		{"sh-Latn", ""},
		{"hbs", ""},
		{"", ""},
		{"und", ""},
		{"mul", ""},
		{"mis", ""},
		{"zxx", ""},
		{"qaa", ""},
	} {
		lang = each.raw
		movie, err := client.movie(context.Background(), "Sample", 2020)
		if err != nil {
			t.Fatalf("movie(%q): %v", each.raw, err)
		}
		got := ""
		if movie.Facts.OriginalLanguage != nil {
			got = *movie.Facts.OriginalLanguage
		}
		if got != each.want {
			t.Errorf("movie original_language %q stored %q, want %q", each.raw, got, each.want)
		}
		if each.want != "" && factsEmpty(movie.Facts) {
			t.Errorf("movie with only original_language %q was treated as empty facts", each.raw)
		}
		show, err := client.show(context.Background(), "Sample Show", 2020)
		if err != nil {
			t.Fatalf("show(%q): %v", each.raw, err)
		}
		gotShow := ""
		if show.Facts.OriginalLanguage != nil {
			gotShow = *show.Facts.OriginalLanguage
		}
		if gotShow != each.want {
			t.Errorf("show original_language %q stored %q, want %q", each.raw, gotShow, each.want)
		}
		merged := mergeShowFacts(Facts{}, show.Facts)
		gotMerged := ""
		if merged.OriginalLanguage != nil {
			gotMerged = *merged.OriginalLanguage
		}
		if gotMerged != each.want {
			t.Errorf("merged episode original_language %q = %q, want %q", each.raw, gotMerged, each.want)
		}
	}
}

func TestMovieAndShowLookupByTMDBAndIMDbIDs(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		switch request.URL.Path {
		case "/3/movie/11":
			io.WriteString(writer, `{"id":11,"title":"Film Eleven","release_date":"2001-01-01","overview":"Eleven synopsis."}`)
		case "/3/movie/22":
			io.WriteString(writer, `{"id":22,"title":"Film Twenty Two","release_date":"2002-01-01","overview":"Twenty two synopsis."}`)
		case "/3/tv/101":
			io.WriteString(writer, `{"id":101,"name":"Show One Oh One","first_air_date":"2010-01-01","overview":"Show synopsis."}`)
		case "/3/tv/202":
			io.WriteString(writer, `{"id":202,"name":"Show Two Oh Two","first_air_date":"2011-01-01","overview":"Other show."}`)
		case "/3/find/tt0000011":
			io.WriteString(writer, `{"movie_results":[{"id":11,"title":"Film Eleven"}],"tv_results":[]}`)
		case "/3/find/tt0000022":
			io.WriteString(writer, `{"movie_results":[{"id":22,"title":"Film Twenty Two"}],"tv_results":[]}`)
		case "/3/find/tt0000101":
			io.WriteString(writer, `{"movie_results":[],"tv_results":[{"id":101,"name":"Show One Oh One"}]}`)
		case "/3/find/tt0000202":
			io.WriteString(writer, `{"movie_results":[],"tv_results":[{"id":202,"name":"Show Two Oh Two"}]}`)
		case "/3/find/tt9999999":
			io.WriteString(writer, `{"movie_results":[],"tv_results":[]}`)
		case "/3/search/movie":
			io.WriteString(writer, `{"results":[{"id":11,"title":"Auto Film","release_date":"2001-01-01"}]}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client := newEnricherForTest(server, "key").client

	checkNoSearch := func(label string) {
		t.Helper()
		for _, p := range paths {
			if strings.HasPrefix(p, "/3/search/") {
				t.Errorf("%s called search endpoint %s", label, p)
			}
		}
	}

	paths = nil
	res, err := client.movieFor(context.Background(), "", 0, "11", "")
	if err != nil || res.NoMatch || res.Conflict || res.ProviderID == nil || *res.ProviderID != 11 {
		t.Fatalf("movie TMDB lookup = (%+v, %v), want id 11", res, err)
	}
	checkNoSearch("movie TMDB")

	paths = nil
	res, err = client.movieFor(context.Background(), "Wrong Name", 1999, "", "tt0000022")
	if err != nil || res.NoMatch || res.Conflict || res.ProviderID == nil || *res.ProviderID != 22 {
		t.Fatalf("movie IMDb lookup = (%+v, %v), want id 22", res, err)
	}
	checkNoSearch("movie IMDb")

	paths = nil
	res, err = client.movieFor(context.Background(), "Film Eleven", 2001, "11", "tt0000011")
	if err != nil || res.NoMatch || res.Conflict || res.ProviderID == nil || *res.ProviderID != 11 {
		t.Fatalf("movie agreeing IDs = (%+v, %v), want id 11", res, err)
	}
	checkNoSearch("movie agreeing IDs")

	paths = nil
	res, err = client.movieFor(context.Background(), "Film Eleven", 2001, "11", "tt0000022")
	if err != nil || !res.Conflict || res.Reason != failureConflictingIDs {
		t.Fatalf("movie conflicting IDs = (%+v, %v), want conflict %s", res, err, failureConflictingIDs)
	}
	checkNoSearch("movie conflicting IDs")

	paths = nil
	res, err = client.movieFor(context.Background(), "Film Eleven", 2001, "999999", "")
	if err != nil || !res.NoMatch || res.Conflict || res.Reason != failureUnknownID {
		t.Fatalf("movie unknown TMDB = (%+v, %v), want no-match %s", res, err, failureUnknownID)
	}
	paths = nil
	res, err = client.movieFor(context.Background(), "Film Eleven", 2001, "", "tt9999999")
	if err != nil || !res.NoMatch || res.Conflict || res.Reason != failureUnknownID {
		t.Fatalf("movie unknown IMDb = (%+v, %v), want no-match %s", res, err, failureUnknownID)
	}
	paths = nil
	res, err = client.movieFor(context.Background(), "Film Eleven", 2001, "11", "tt9999999")
	if err != nil || !res.Conflict || res.Reason != unknownIDReason("imdb-tt9999999") {
		t.Fatalf("movie valid+unknown IDs = (%+v, %v), want conflict %s", res, err, unknownIDReason("imdb-tt9999999"))
	}
	// Name+year search whose details endpoint returns 404 reports no ID reason.
	serverNoDetail := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/3/search/movie" {
			io.WriteString(writer, `{"results":[{"id":999,"title":"Ghost Film","release_date":"2001-01-01"}]}`)
			return
		}
		http.NotFound(writer, request)
	}))
	defer serverNoDetail.Close()
	if res, err = newEnricherForTest(serverNoDetail, "key").client.movieFor(context.Background(), "Ghost Film", 2001, "", ""); err != nil || !res.NoMatch || res.Reason != "" {
		t.Fatalf("auto-search 404 details = (%+v, %v), want no-match with empty reason", res, err)
	}
	paths = nil
	res, err = client.movieFor(context.Background(), "Auto Film", 2001, "", "")
	if err != nil || res.NoMatch || res.ProviderID == nil || *res.ProviderID != 11 {
		t.Fatalf("movie no ID = (%+v, %v), want auto-match id 11", res, err)
	}
	if len(paths) == 0 || paths[0] != "/3/search/movie" {
		t.Errorf("movie no ID paths = %v, want search first", paths)
	}

	paths = nil
	res, err = client.showFor(context.Background(), "Wrong Show", 2000, "101", "")
	if err != nil || res.NoMatch || res.Conflict || res.ProviderID == nil || *res.ProviderID != 101 {
		t.Fatalf("show TMDB lookup = (%+v, %v), want id 101", res, err)
	}
	checkNoSearch("show TMDB")

	paths = nil
	res, err = client.showFor(context.Background(), "Wrong Show", 2000, "", "tt0000202")
	if err != nil || res.NoMatch || res.Conflict || res.ProviderID == nil || *res.ProviderID != 202 {
		t.Fatalf("show IMDb lookup = (%+v, %v), want id 202", res, err)
	}
	checkNoSearch("show IMDb")

	paths = nil
	res, err = client.showFor(context.Background(), "Show One Oh One", 2010, "101", "tt0000202")
	if err != nil || !res.Conflict || res.Reason != failureConflictingIDs {
		t.Fatalf("show conflicting IDs = (%+v, %v), want conflict %s", res, err, failureConflictingIDs)
	}
	checkNoSearch("show conflicting IDs")

	if got := showOfEpisode("S01E01.mkv", "Show Name (2010) [imdbid-tt0000202]/Season 01", episodeCode{}); got.IMDb != "tt0000202" {
		t.Errorf("showOfEpisode IMDb = %q, want tt0000202", got.IMDb)
	}

	// Folder IDs apply across common film and flat show layouts, and a file ID of
	// one kind does not drop a folder ID of the other.
	filmLayouts := []struct {
		key, tmdb, imdb string
		year            int
	}{
		{"Harbour Lantern (2001) {tmdb-22}/Harbour Lantern (2001).mkv", "22", "", 2001},
		{"Harbour Lantern (2001) {tmdb-22}/Harbour Lantern (2001) - 1080p.mkv", "22", "", 2001},
		{"Harbour Lantern {tmdb-22}/Harbour Lantern.mkv", "22", "", 0},
		{"Harbour Lantern (2001) {tmdb-22}/4K/Harbour Lantern (2001).mkv", "22", "", 2001},
		{"Harbour Lantern (2001) {tmdb-22}/Harbour Lantern {imdb-tt0000033}.mkv", "22", "tt0000033", 2001},
		{"Harbour Lantern (2001) {tmdb-22}/Harbour Lantern (2001) {imdb-tt0000033}.mkv", "22", "tt0000033", 2001},
	}
	for _, tc := range filmLayouts {
		read, reason := readVideo(video{Key: tc.key}, true, nil)
		if reason != "" || read.TMDB != tc.tmdb || read.IMDb != tc.imdb || read.Year != tc.year {
			t.Errorf("readVideo(%q) = (tmdb=%q imdb=%q year=%d reason=%q), want (%q %q %d \"\")",
				tc.key, read.TMDB, read.IMDb, read.Year, reason, tc.tmdb, tc.imdb, tc.year)
		}
	}
	showLayouts := []string{
		"Beacon Cove (2012) {tmdb-200}/Beacon Cove S01E01.mkv",
		"Beacon Cove (2012) {tmdb-200}/Beacon Cove - S01E01 - Title.mkv",
	}
	for _, key := range showLayouts {
		read, reason := readVideo(video{Key: key}, true, nil)
		if reason != "" || read.Show.TMDB != "200" || read.Show.Year != 2012 {
			t.Errorf("readVideo(%q) show = %+v (reason %q), want year=2012 tmdb=200", key, read.Show, reason)
		}
	}
	conflictRead, reason := readVideo(video{Key: "Harbour Lantern (2001) {tmdb-22}/Harbour Lantern (2001) {tmdb-33}.mkv"}, true, nil)
	if reason != "" || conflictRead.TMDB != "" || len(conflictRead.ConflictTMDB) != 2 {
		t.Errorf("folder/file same-kind conflict read = %+v (reason %q), want empty TMDB and 2 conflict IDs", conflictRead, reason)
	}
}

func TestQueryFingerprintTracksIDsAndKeepsEmptyIDHash(t *testing.T) {
	year := 2001
	base := queryFingerprint(kindFilm, "Example", &year, "", nil, nil, nil, "", "")
	legacy := sha256.Sum256([]byte("film\x1fExample\x1f2001\x1f\x1f\x1f\x1f"))
	if base != hex.EncodeToString(legacy[:]) {
		t.Fatalf("empty-ID fingerprint = %s, want legacy %x", base, legacy)
	}
	withTMDB := queryFingerprint(kindFilm, "Example", &year, "", nil, nil, nil, "11", "")
	withOtherTMDB := queryFingerprint(kindFilm, "Example", &year, "", nil, nil, nil, "22", "")
	withIMDb := queryFingerprint(kindFilm, "Example", &year, "", nil, nil, nil, "", "tt0000011")
	withBoth := queryFingerprint(kindFilm, "Example", &year, "", nil, nil, nil, "11", "tt0000011")
	seen := map[string]string{}
	for name, fp := range map[string]string{
		"base": base, "tmdb": withTMDB, "otherTMDB": withOtherTMDB, "imdb": withIMDb, "both": withBoth,
	} {
		if prev, dup := seen[fp]; dup {
			t.Errorf("fingerprint collision between %s and %s: %s", prev, name, fp)
		}
		seen[fp] = name
	}
}

func TestMatchingMatchesOriginalTitleAndOriginalName(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		year   int
		show   bool
		answer string
		wantID int64
	}{
		{
			"film exact original title", "Cais da Lanterna", 2024, false,
			`{"results":[{"id":41,"title":"Lantern Quay","original_title":"Cais da Lanterna","release_date":"2024-11-01"}]}`, 41,
		},
		{
			"film case-insensitive original title", "cáis da lanterna", 2024, false,
			`{"results":[{"id":42,"title":"Lantern Quay","original_title":"Cáis da Lanterna","release_date":"2024-05-12"}]}`, 42,
		},
		{
			"film normalized punctuation original title", "Cais da Lanterna O Retorno", 2024, false,
			`{"results":[{"id":43,"title":"Lantern Quay: The Return","original_title":"Cais da Lanterna: O Retorno","release_date":"2024-08-20"}]}`, 43,
		},
		{
			"film original title wrong year refused", "Cais da Lanterna", 2024, false,
			`{"results":[{"id":44,"title":"Lantern Quay","original_title":"Cais da Lanterna","release_date":"2023-11-01"}]}`, 0,
		},
		{
			"film ambiguous across title and original title refused", "Cais da Lanterna", 2024, false,
			`{"results":[{"id":45,"title":"Lantern Quay","original_title":"Cais da Lanterna","release_date":"2024-01-01"},{"id":46,"title":"Cais da Lanterna","original_title":"Cais da Lanterna","release_date":"2024-02-02"}]}`, 0,
		},
		{
			"film exact original title beats punctuation variant", "Cais da Lanterna", 2024, false,
			`{"results":[{"id":47,"title":"Lantern Quay","original_title":"Cais: da Lanterna","release_date":"2024-01-01"},{"id":48,"title":"Lantern Quay","original_title":"Cais da Lanterna","release_date":"2024-02-02"}]}`, 48,
		},
		{
			"show exact original name", "Ponte de Cobre", 2022, true,
			`{"results":[{"id":51,"name":"Copper Trestle","original_name":"Ponte de Cobre","first_air_date":"2022-03-10"}]}`, 51,
		},
		{
			"show normalized original name", "Ponte de Cobre Parte 2", 2022, true,
			`{"results":[{"id":52,"name":"Copper Trestle: Part 2","original_name":"Ponte de Cobre - Parte 2","first_air_date":"2022-09-01"}]}`, 52,
		},
		{
			"show original name wrong year refused", "Ponte de Cobre", 2022, true,
			`{"results":[{"id":53,"name":"Copper Trestle","original_name":"Ponte de Cobre","first_air_date":"2021-03-10"}]}`, 0,
		},
		{
			"show same id matching both fields deduplicates", "Ponte de Cobre", 2022, true,
			`{"results":[{"id":54,"name":"Ponte de Cobre","original_name":"Ponte de Cobre","first_air_date":"2022-03-10"}]}`, 54,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var detailsCalls int
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch {
				case request.URL.Path == "/3/search/movie" || request.URL.Path == "/3/search/tv":
					if got := request.URL.Query().Get("language"); got != "pt-BR" {
						t.Errorf("search language = %q, want pt-BR", got)
					}
					io.WriteString(writer, tc.answer)
				case strings.HasSuffix(request.URL.Path, "/alternative_titles") || strings.HasSuffix(request.URL.Path, "/translations"):
					io.WriteString(writer, `{}`)
				case strings.HasPrefix(request.URL.Path, "/3/movie/") || strings.HasPrefix(request.URL.Path, "/3/tv/"):
					detailsCalls++
					if got := request.URL.Query().Get("language"); got != "pt-BR" {
						t.Errorf("details language = %q, want pt-BR", got)
					}
					io.WriteString(writer, `{}`)
				default:
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			enricher := newEnricherForTest(server, "key")
			enricher.client.language = "pt-BR"
			var result providerResult
			var err error
			if tc.show {
				result, err = enricher.client.show(context.Background(), tc.query, tc.year)
			} else {
				result, err = enricher.client.movie(context.Background(), tc.query, tc.year)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantID == 0 {
				if !result.NoMatch || detailsCalls != 0 {
					t.Errorf("result = %+v, detailsCalls = %d; want no-match with 0 detail calls", result, detailsCalls)
				}
				return
			}
			if result.NoMatch || result.ProviderID == nil || *result.ProviderID != tc.wantID {
				t.Errorf("result = %+v, want provider id %d", result, tc.wantID)
			}
		})
	}
}

func TestMatchingThirdLanguageUsesAlternativeTitlesAndTranslations(t *testing.T) {
	cases := []struct {
		name        string
		query       string
		year        int
		show        bool
		searchJSON  string
		altJSON     string
		transJSON   string
		wantID      int64
		wantNoProbe bool
	}{
		{
			name:       "film third-language matches via translation",
			query:      "Lantern Quay",
			year:       2024,
			searchJSON: `{"results":[{"id":61,"title":"Quai de la Lanterne","original_title":"Cais da Lanterna","release_date":"2024-05-01"}]}`,
			altJSON:    `{"titles":[{"title":"Cais Velho"}]}`,
			transJSON:  `{"translations":[{"data":{"title":"Lantern Quay"}}]}`,
			wantID:     61,
		},
		{
			name:       "film third-language matches via alternative title",
			query:      "Lantern Quay: Harbor",
			year:       2024,
			searchJSON: `{"results":[{"id":62,"title":"Quai de la Lanterne","original_title":"Cais da Lanterna","release_date":"2024-05-01"}]}`,
			altJSON:    `{"titles":[{"title":"Lantern Quay - Harbor"}]}`,
			wantID:     62,
		},
		{
			name:       "show third-language matches via translation",
			query:      "Copper Trestle",
			year:       2022,
			show:       true,
			searchJSON: `{"results":[{"id":63,"name":"Viaduc de Cuivre","original_name":"Ponte de Cobre","first_air_date":"2022-03-10"}]}`,
			altJSON:    `{"results":[]}`,
			transJSON:  `{"translations":[{"data":{"name":"Copper Trestle"}}]}`,
			wantID:     63,
		},
		{
			name:       "single candidate with unrelated title stays refused",
			query:      "Unrelated Name",
			year:       2024,
			searchJSON: `{"results":[{"id":64,"title":"Quai de la Lanterne","original_title":"Cais da Lanterna","release_date":"2024-05-01"}]}`,
			altJSON:    `{"titles":[{"title":"Other Title"}]}`,
			transJSON:  `{"translations":[{"data":{"title":"Lantern Quay"}}]}`,
			wantID:     0,
		},
		{
			name:        "ambiguous same-year candidates do not probe alternative titles",
			query:       "Lantern Quay",
			year:        2024,
			searchJSON:  `{"results":[{"id":65,"title":"First","release_date":"2024-01-01"},{"id":66,"title":"Second","release_date":"2024-02-02"}]}`,
			altJSON:     `{"titles":[{"title":"Lantern Quay"}]}`,
			wantID:      0,
			wantNoProbe: true,
		},
		{
			name:        "wrong year candidate does not probe alternative titles",
			query:       "Lantern Quay",
			year:        2024,
			searchJSON:  `{"results":[{"id":67,"title":"Quai de la Lanterne","original_title":"Cais da Lanterna","release_date":"2023-05-01"}]}`,
			transJSON:   `{"translations":[{"data":{"title":"Lantern Quay"}}]}`,
			wantID:      0,
			wantNoProbe: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var probed, detailsCalls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/3/search/movie" || r.URL.Path == "/3/search/tv":
					io.WriteString(w, tc.searchJSON)
				case strings.HasSuffix(r.URL.Path, "/alternative_titles"):
					probed++
					io.WriteString(w, tc.altJSON)
				case strings.HasSuffix(r.URL.Path, "/translations"):
					probed++
					io.WriteString(w, tc.transJSON)
				case strings.HasPrefix(r.URL.Path, "/3/movie/") || strings.HasPrefix(r.URL.Path, "/3/tv/"):
					detailsCalls++
					if got := r.URL.Query().Get("language"); got != "fr-FR" {
						t.Errorf("details language = %q, want fr-FR", got)
					}
					io.WriteString(w, `{}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			enricher := newEnricherForTest(server, "key")
			enricher.client.language = "fr-FR"
			var res providerResult
			var err error
			if tc.show {
				res, err = enricher.client.show(context.Background(), tc.query, tc.year)
			} else {
				res, err = enricher.client.movie(context.Background(), tc.query, tc.year)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantNoProbe && probed != 0 {
				t.Errorf("unexpected alternative_titles/translations probes: %d", probed)
			}
			if tc.wantID == 0 {
				if !res.NoMatch || detailsCalls != 0 {
					t.Errorf("result = %+v detailsCalls=%d, want no-match", res, detailsCalls)
				}
				return
			}
			if res.NoMatch || res.ProviderID == nil || *res.ProviderID != tc.wantID || detailsCalls != 1 {
				t.Errorf("result = %+v detailsCalls=%d, want id %d with 1 details call", res, detailsCalls, tc.wantID)
			}
		})
	}
}

func TestDedicatedFilmFolderNaming(t *testing.T) {
	cases := []struct {
		name       string
		key        string
		alone      bool
		readBefore []string
		disc       bool
		wantName   string
		wantYear   int
		wantLabel  string
		wantTMDB   string
		wantIMDb   string
		conflict   int
	}{
		{
			name:     "dedicated folder beats original-language release filename",
			key:      "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.REPACK.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP.mkv",
			alone:    true,
			wantName: "Lantern Quay", wantYear: 2024,
		},
		{
			name:     "dedicated folder preserves edition label from filename",
			key:      "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.Extended.1080p.mkv",
			alone:    true,
			wantName: "Lantern Quay", wantYear: 2024, wantLabel: "Extended",
		},
		{
			name:     "dedicated folder merges file and folder ids",
			key:      "movies/Lantern Quay (2024) {tmdb-77}/Cais.da.Lanterna.2024.{imdb-tt0000077}.mkv",
			alone:    true,
			wantName: "Lantern Quay", wantYear: 2024, wantTMDB: "77", wantIMDb: "tt0000077",
		},
		{
			name:     "dedicated folder detects conflicting tmdb ids",
			key:      "movies/Lantern Quay (2024) {tmdb-77}/Cais.da.Lanterna.2024.{tmdb-88}.mkv",
			alone:    true,
			wantName: "Lantern Quay", wantYear: 2024, conflict: 2,
		},
		{
			name:     "multi-film folder keeps filename title",
			key:      "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.1080p.mkv",
			alone:    false,
			wantName: "Cais da Lanterna", wantYear: 2024,
		},
		{
			name:       "folder that already named file keeps naming it when another is added",
			key:        "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.1080p.mkv",
			alone:      false,
			readBefore: []string{nameKey(kindFilm, "Lantern Quay", 2024, "")},
			wantName:   "Lantern Quay", wantYear: 2024,
		},
		{
			name:     "mismatched file year keeps filename title",
			key:      "movies/Lantern Quay (2024)/Cais.da.Lanterna.2021.1080p.mkv",
			alone:    true,
			wantName: "Cais da Lanterna", wantYear: 2021,
		},
		{
			name:     "flat folder without year keeps filename title",
			key:      "movies/Cais.da.Lanterna.2024.1080p.mkv",
			alone:    true,
			wantName: "Cais da Lanterna", wantYear: 2024,
		},
		{
			name:     "disc folder keeps disc name",
			key:      "movies/Lantern Quay (2024)",
			alone:    true,
			disc:     true,
			wantName: "Lantern Quay", wantYear: 2024,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := readVideo(video{Key: tc.key, Disc: tc.disc}, tc.alone, tc.readBefore)
			if reason != "" {
				t.Fatalf("readVideo(%q) unexpected reason %q", tc.key, reason)
			}
			if got.Name != tc.wantName || got.Year != tc.wantYear || got.Label != tc.wantLabel ||
				got.TMDB != tc.wantTMDB || got.IMDb != tc.wantIMDb || len(got.ConflictTMDB) != tc.conflict {
				t.Errorf("readVideo(%q) = %+v, want name=%q year=%d label=%q tmdb=%q imdb=%q conflict=%d",
					tc.key, got, tc.wantName, tc.wantYear, tc.wantLabel, tc.wantTMDB, tc.wantIMDb, tc.conflict)
			}
		})
	}
}

func TestIsDedicatedFilmFolder(t *testing.T) {
	cases := []struct {
		name   string
		folder string
		files  []video
		want   bool
	}{
		{"single video", "movies/Lantern Quay (2024)", []video{{Key: "movies/Lantern Quay (2024)/a.mkv"}}, true},
		{"two versions same name and folder year", "movies/Lantern Quay (2024)", []video{
			{Key: "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.1080p.mkv"},
			{Key: "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.2160p.mkv"},
		}, true},
		{"two distinct films", "movies/Lantern Quay (2024)", []video{
			{Key: "movies/Lantern Quay (2024)/Film Alpha (2024).mkv"},
			{Key: "movies/Lantern Quay (2024)/Film Beta (2024).mkv"},
		}, false},
		{"yearless multi-file folder", "movies/Lantern Quay (2024)", []video{
			{Key: "movies/Lantern Quay (2024)/movie.mkv"},
			{Key: "movies/Lantern Quay (2024)/movie2.mkv"},
		}, false},
		{"mismatched year", "movies/Lantern Quay (2024)", []video{
			{Key: "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.1080p.mkv"},
			{Key: "movies/Lantern Quay (2024)/Cais.da.Lanterna.2023.2160p.mkv"},
		}, false},
		{"root folder", "", []video{
			{Key: "Cais.da.Lanterna.2024.1080p.mkv"},
			{Key: "Cais.da.Lanterna.2024.2160p.mkv"},
		}, false},
		{"episode files rejected", "shows/Copper Trestle (2022)", []video{
			{Key: "shows/Copper Trestle (2022)/Copper Trestle S01E01.mkv"},
			{Key: "shows/Copper Trestle (2022)/Copper Trestle S01E02.mkv"},
		}, false},
		{"disc rejected in multi-entry folder", "movies/Lantern Quay (2024)", []video{
			{Key: "movies/Lantern Quay (2024)/Cais.da.Lanterna.2024.1080p.mkv"},
			{Key: "movies/Lantern Quay (2024)/Cais da Lanterna (2024)", Disc: true},
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDedicatedFilmFolder(tc.folder, tc.files); got != tc.want {
				t.Errorf("isDedicatedFilmFolder(%q, %v) = %v, want %v", tc.folder, tc.files, got, tc.want)
			}
		})
	}
}

func TestLanguageAndUnmatchedFingerprints(t *testing.T) {
	year := 2024
	legacy := queryFingerprint(kindFilm, "Cais da Lanterna", &year, "", nil, nil, nil, "", "")
	defaultMatched := queryFingerprintForLanguage(kindFilm, "Cais da Lanterna", &year, "", nil, nil, nil, "", "", "en-US")
	if defaultMatched != legacy {
		t.Errorf("default matched fingerprint changed: got %s, want %s", defaultMatched, legacy)
	}
	ptMatched := queryFingerprintForLanguage(kindFilm, "Cais da Lanterna", &year, "", nil, nil, nil, "", "", "pt-BR")
	if ptMatched == defaultMatched {
		t.Errorf("non-default language matched fingerprint collided with default")
	}
	defaultUnmatched := unmatchedQueryFingerprint(kindFilm, "Cais da Lanterna", &year, "", nil, nil, nil, "", "", "en-US")
	if defaultUnmatched == legacy {
		t.Errorf("unmatched fingerprint must differ from legacy hash so upgrade re-checks unmatched rows")
	}
	ptUnmatched := unmatchedQueryFingerprint(kindFilm, "Cais da Lanterna", &year, "", nil, nil, nil, "", "", "pt-BR")
	if ptUnmatched == defaultUnmatched || ptUnmatched == ptMatched {
		t.Errorf("unmatched fingerprint for pt-BR collided with default or matched hash")
	}
}
