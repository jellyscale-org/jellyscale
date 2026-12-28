package contract

import (
	"encoding/json"
	"io/fs"
	"slices"
	"testing"
)

func TestListQueryParsesFiltersAndRejectsDuplicatesOrBadWatched(t *testing.T) {
	q, ok := listQuery("sort=year&order=desc&limit=20&genre=Drama&genre=Action&watched=true&audioLanguage=en-US&subtitleLanguage=spa")
	if !ok {
		t.Fatal("valid filtered list query rejected")
	}
	if q.Sort != "year" || q.Order != "desc" || q.Limit != 20 {
		t.Errorf("sort/order/limit = %q/%q/%d", q.Sort, q.Order, q.Limit)
	}
	if !slices.Equal(q.Filters.Genres, []string{"Drama", "Action"}) {
		t.Errorf("genres = %v", q.Filters.Genres)
	}
	if q.Filters.Watched == nil || !*q.Filters.Watched {
		t.Errorf("watched = %v, want true", q.Filters.Watched)
	}
	if !slices.Equal(q.Filters.AudioLanguages, []string{"en-US"}) || !slices.Equal(q.Filters.SubtitleLanguages, []string{"spa"}) {
		t.Errorf("languages = %v / %v", q.Filters.AudioLanguages, q.Filters.SubtitleLanguages)
	}

	unfiltered, ok := listQuery("")
	if !ok {
		t.Fatal("empty list query rejected")
	}
	if unfiltered.Filters.Watched != nil || len(unfiltered.Filters.Genres) != 0 ||
		len(unfiltered.Filters.AudioLanguages) != 0 || len(unfiltered.Filters.SubtitleLanguages) != 0 {
		t.Errorf("empty list query produced filters: %+v", unfiltered.Filters)
	}

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"watched=TRUE", true},
		{"watched=True", true},
		{"watched=FALSE", false},
		{"watched=False", false},
	} {
		parsed, ok := listQuery(tc.raw)
		if !ok || parsed.Filters.Watched == nil || *parsed.Filters.Watched != tc.want {
			t.Errorf("listQuery(%q) = (ok=%v, watched=%v), want (true, %v)", tc.raw, ok, parsed.Filters.Watched, tc.want)
		}
	}

	for _, bad := range []string{
		"watched=yes",
		"watched=1",
		"watched=true&watched=false",
		"sort=name&sort=year",
		"genre=Drama&watched=",
	} {
		if _, ok := listQuery(bad); ok {
			t.Errorf("listQuery(%q) accepted, want rejected", bad)
		}
	}
}

func TestFindingContractDeclaresFilterOperationsAndParams(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Parameters  []struct {
				Name string `json:"name"`
			} `json:"parameters"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/{version}/films", "/api/{version}/shows", "/api/{version}/films/letters", "/api/{version}/shows/letters"} {
		op, ok := doc.Paths[path]["get"]
		if !ok {
			t.Fatalf("missing GET %s", path)
		}
		var names []string
		for _, p := range op.Parameters {
			names = append(names, p.Name)
		}
		for _, want := range []string{"genre", "watched", "audioLanguage", "subtitleLanguage"} {
			if !slices.Contains(names, want) {
				t.Errorf("%s missing query param %s (have %v)", path, want, names)
			}
		}
	}
	for path, wantID := range map[string]string{
		"/api/{version}/films/filters": "listFilmFilters",
		"/api/{version}/shows/filters": "listShowFilters",
	} {
		op, ok := doc.Paths[path]["get"]
		if !ok || op.OperationID != wantID {
			t.Errorf("GET %s operationId = %q (exists=%v), want %q", path, op.OperationID, ok, wantID)
		}
	}
	schema, ok := doc.Components.Schemas["LibraryFilters"]
	if !ok {
		t.Fatal("missing LibraryFilters schema")
	}
	for _, field := range []string{"genres", "audioLanguages", "subtitleLanguages"} {
		if !slices.Contains(schema.Required, field) {
			t.Errorf("LibraryFilters missing required field %s", field)
		}
	}
}
