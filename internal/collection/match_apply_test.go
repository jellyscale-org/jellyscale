package collection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateProviderIDAndVersionAndProvider(t *testing.T) {
	for _, valid := range []string{"1", "42", "1234567890"} {
		if id, ok := ValidateProviderID(valid); !ok || id <= 0 {
			t.Errorf("ValidateProviderID(%q) = (%d, %v), want valid positive id", valid, id, ok)
		}
	}
	for _, bad := range []string{"", "0", "-1", "+1", "0123", "12a", "12/34", "../1", " 12", "12 ", "99999999999999999999"} {
		if id, ok := ValidateProviderID(bad); ok {
			t.Errorf("ValidateProviderID(%q) = (%d, true), want false", bad, id)
		}
	}

	goodVersion := strings.Repeat("a0", 32)
	if !ValidateMatchVersion(goodVersion) {
		t.Errorf("ValidateMatchVersion(%q) = false, want true", goodVersion)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("A0", 32), strings.Repeat("g0", 32), goodVersion + "a"} {
		if ValidateMatchVersion(bad) {
			t.Errorf("ValidateMatchVersion(%q) = true, want false", bad)
		}
	}

	for _, good := range []string{"", "tmdb", "TMDB", " tmdb "} {
		if !ValidateMatchProvider(good) {
			t.Errorf("ValidateMatchProvider(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"imdb", "other", "tvdb"} {
		if ValidateMatchProvider(bad) {
			t.Errorf("ValidateMatchProvider(%q) = true, want false", bad)
		}
	}
}

func TestComputeMatchVersionSensitiveToAllState(t *testing.T) {
	y1984 := 1984
	y1985 := 1985
	id100 := int64(100)
	id200 := int64(200)
	base := computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "100", "tt0000100", "tmdb", &id100, false, 1)
	if !ValidateMatchVersion(base) {
		t.Fatalf("base matchVersion %q failed validation", base)
	}
	variants := []struct {
		label string
		value string
	}{
		{"name", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Silent Fog", &y1984, "100", "tt0000100", "tmdb", &id100, false, 1)},
		{"year", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1985, "100", "tt0000100", "tmdb", &id100, false, 1)},
		{"tmdbID", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "200", "tt0000100", "tmdb", &id100, false, 1)},
		{"imdbID", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "100", "tt0000200", "tmdb", &id100, false, 1)},
		{"providerID", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "100", "tt0000100", "tmdb", &id200, false, 1)},
		{"chosenByHand", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "100", "tt0000100", "tmdb", &id100, true, 1)},
		{"revision", computeMatchVersion("5eb97db7-0e14-4f7e-a883-38f7173f875f", "film", "Harbour Mist", &y1984, "100", "tt0000100", "tmdb", &id100, false, 2)},
	}
	for _, v := range variants {
		if v.value == base {
			t.Errorf("changing %s did not change matchVersion", v.label)
		}
	}
}

func TestResolveFileIDAndResponseProjection(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           222,
				"title":        "Right Coast",
				"release_date": "2001-09-12",
			})
		case "/3/movie/333":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           333,
				"title":        "Third Harbour",
				"release_date": "2005-11-20",
			})
		case "/3/movie/111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           111,
				"title":        "Wrong Lantern",
				"release_date": "1998-05-01",
			})
		case "/3/find/tt0000111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{{"id": 111}},
			})
		case "/3/find/tt0000222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{{"id": 222}},
			})
		case "/3/find/tt0000333":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{{"id": 333}},
			})
		case "/3/movie/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/3/movie/404", "/3/movie/999999":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := &tmdbClient{
		key:         "test-key",
		apiBase:     server.URL,
		http:        server.Client(),
		minInterval: 0,
		timeout:     2 * time.Second,
		now:         time.Now,
	}

	id222 := int64(222)
	title222 := "Right Coast"
	year2001 := 2001
	known222 := &providerResult{ProviderID: &id222, Facts: Facts{Title: &title222, Year: &year2001}}

	// Fast path: matching known TMDB id makes no HTTP call.
	same, err := resolveFileID(context.Background(), client, false, "222", "", known222, nil)
	if err != nil || same == nil || !same.Resolved || same.ProviderID != "222" || same.Title != "Right Coast" || calls.Load() != 0 {
		t.Fatalf("same TMDB id = (%+v, %v, calls=%d)", same, err, calls.Load())
	}

	// Clashing TMDB id resolves title and year.
	info111, err := resolveFileID(context.Background(), client, false, "111", "", known222, nil)
	if err != nil || info111 == nil || !info111.Resolved || info111.Title != "Wrong Lantern" || info111.Year == nil || *info111.Year != 1998 || info111.ProviderID != "111" {
		t.Fatalf("TMDB 111 = (%+v, %v)", info111, err)
	}

	// Response projection: pre-pick reports fileId with clashes=false; post-pick reports clashes=true.
	prePick := fileIDForResponse(false, &id222, "111", "", info111, Facts{})
	if prePick == nil || prePick.Clashes || prePick.Title != "Wrong Lantern" || prePick.ProviderID != "111" {
		t.Fatalf("pre-pick fileId = %+v, want clashes=false with Wrong Lantern", prePick)
	}
	postClash := fileIDForResponse(true, &id222, "111", "", info111, Facts{})
	if postClash == nil || !postClash.Clashes || postClash.Title != "Wrong Lantern" {
		t.Fatalf("post-pick clashing fileId = %+v, want clashes=true", postClash)
	}
	postAgree := fileIDForResponse(true, &id222, "222", "", same, Facts{})
	if postAgree == nil || postAgree.Clashes || postAgree.ProviderID != "222" || postAgree.Title != "Right Coast" {
		t.Fatalf("post-pick agreeing fileId = %+v, want clashes=false with Right Coast", postAgree)
	}

	// Clashing and matching IMDb ids resolve via /3/find.
	imdb111, err := resolveFileID(context.Background(), client, false, "", "tt0000111", nil, nil)
	if err != nil || imdb111 == nil || !imdb111.Resolved || imdb111.ProviderID != "111" {
		t.Fatalf("IMDb tt0000111 = (%+v, %v)", imdb111, err)
	}
	imdb222, err := resolveFileID(context.Background(), client, false, "", "tt0000222", nil, nil)
	if err != nil || imdb222 == nil || !imdb222.Resolved || imdb222.ProviderID != "222" {
		t.Fatalf("IMDb tt0000222 = (%+v, %v)", imdb222, err)
	}
	if got := fileIDForResponse(true, &id222, "", "tt0000222", imdb222, Facts{}); got == nil || got.Clashes {
		t.Fatalf("matching IMDb fileId = %+v, want clashes=false", got)
	}

	// Transient provider 500 returns error and is never cached as resolved.
	failed, err := resolveFileID(context.Background(), client, false, "500", "", nil, nil)
	if err == nil || failed != nil {
		t.Fatalf("provider 500 = (%+v, %v), want (nil, err)", failed, err)
	}

	// Unknown ID (404) caches as Resolved=true with empty providerId (no worker loop).
	missing, err := resolveFileID(context.Background(), client, false, "404", "", nil, nil)
	if err != nil || missing == nil || !missing.Resolved || missing.ProviderID != "" {
		t.Fatalf("unknown ID = (%+v, %v), want Resolved=true and empty providerId", missing, err)
	}
	if got := fileIDForResponse(true, &id222, "404", "", missing, Facts{}); got == nil || !got.Clashes {
		t.Fatalf("unknown ID chosenByHand projection = %+v, want clashes=true", got)
	}

	// Disagreeing TMDB + IMDb IDs: picking the TMDB record still reports clashes=true.
	conflictBoth, err := resolveFileID(context.Background(), client, false, "222", "tt0000333", known222, nil)
	if err != nil || conflictBoth == nil || !conflictBoth.Resolved || !conflictBoth.Conflict || conflictBoth.ProviderID != "222" || conflictBoth.Title != "Right Coast" {
		t.Fatalf("conflict {tmdb-222}{imdb-tt0000333} = (%+v, %v)", conflictBoth, err)
	}
	if got := fileIDForResponse(false, &id222, "222", "tt0000333", conflictBoth, Facts{}); got == nil || got.Clashes || got.ProviderID != "222" {
		t.Fatalf("pre-pick conflict both = %+v, want clashes=false with providerId=222", got)
	}
	if got := fileIDForResponse(true, &id222, "222", "tt0000333", conflictBoth, Facts{}); got == nil || !got.Clashes || got.ProviderID != "222" {
		t.Fatalf("post-pick conflict both (picked 222) = %+v, want clashes=true with providerId=222", got)
	}

	// One unknown ID + one resolving ID: populates resolved target while keeping clashes=true after pick.
	id333 := int64(333)
	conflictOneUnknown, err := resolveFileID(context.Background(), client, false, "999999", "tt0000333", nil, nil)
	if err != nil || conflictOneUnknown == nil || !conflictOneUnknown.Resolved || !conflictOneUnknown.Conflict || conflictOneUnknown.ProviderID != "333" || conflictOneUnknown.Title != "Third Harbour" || conflictOneUnknown.Year == nil || *conflictOneUnknown.Year != 2005 {
		t.Fatalf("conflict {tmdb-999999}{imdb-tt0000333} = (%+v, %v)", conflictOneUnknown, err)
	}
	if got := fileIDForResponse(false, &id333, "999999", "tt0000333", conflictOneUnknown, Facts{}); got == nil || got.Clashes || got.ProviderID != "333" || got.Title != "Third Harbour" {
		t.Fatalf("pre-pick conflict one unknown = %+v, want clashes=false with Third Harbour", got)
	}
	if got := fileIDForResponse(true, &id333, "999999", "tt0000333", conflictOneUnknown, Facts{}); got == nil || !got.Clashes || got.ProviderID != "333" || got.Title != "Third Harbour" {
		t.Fatalf("post-pick conflict one unknown (picked 333) = %+v, want clashes=true with Third Harbour", got)
	}

	// fileIDNeedsLookup checks match unified SQL predicate, including backoff windows.
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if fileIDNeedsLookup(info111, "111", "", now) {
		t.Errorf("resolved matching cache should not need lookup")
	}
	if !fileIDNeedsLookup(info111, "333", "", now) {
		t.Errorf("stale cache should need lookup")
	}
	if !fileIDNeedsLookup(&storedFileID{ForTMDBID: "111", Resolved: false}, "111", "", now) {
		t.Errorf("unresolved cache without backoff should need lookup")
	}
	if fileIDNeedsLookup(nil, "", "", now) {
		t.Errorf("empty file IDs should not need lookup")
	}

	// Backoff progression: 5m -> 15m -> 1h -> 6h -> 24h -> 24h.
	wantSteps := []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	var prev *storedFileID
	for i, step := range wantSteps {
		next := fileIDLookupBackoff(prev, "", "tt0000111", now)
		if next.Resolved || next.RetryCount != i+1 || next.RetryAfter == nil || !next.RetryAfter.Equal(now.Add(step)) {
			t.Fatalf("step %d backoff = %+v, want count=%d retryAfter=%v", i, next, i+1, now.Add(step))
		}
		if fileIDNeedsLookup(next, "", "tt0000111", now.Add(step-time.Second)) {
			t.Fatalf("step %d should skip during backoff window", i)
		}
		if !fileIDNeedsLookup(next, "", "tt0000111", now.Add(step)) {
			t.Fatalf("step %d should retry once backoff elapses", i)
		}
		if !fileIDNeedsLookup(next, "", "tt0000222", now.Add(time.Second)) {
			t.Fatalf("step %d should retry immediately when file ID changes", i)
		}
		prev = next
	}
}
