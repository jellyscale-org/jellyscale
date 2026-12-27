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

func TestResolveClashAndGracefulDegradation(t *testing.T) {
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
		case "/3/movie/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/3/movie/404":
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

	// Fast path: matching TMDB id makes no HTTP call.
	same := resolveClash(context.Background(), client, false, 222, "222", "", nil)
	if same == nil || same.Clash || calls.Load() != 0 {
		t.Fatalf("same TMDB id = %+v (calls=%d), want Clash=false and 0 calls", same, calls.Load())
	}

	// Clashing TMDB id resolves title and year.
	clash := resolveClash(context.Background(), client, false, 222, "111", "", nil)
	if clash == nil || !clash.Clash || clash.Title != "Wrong Lantern" || clash.Year == nil || *clash.Year != 1998 || clash.ProviderID != "111" {
		t.Fatalf("clashing TMDB id = %+v", clash)
	}

	// Clashing IMDb id resolves via /3/find.
	imdbClash := resolveClash(context.Background(), client, false, 222, "", "tt0000111", nil)
	if imdbClash == nil || !imdbClash.Clash || imdbClash.Title != "Wrong Lantern" || imdbClash.Year == nil || *imdbClash.Year != 1998 {
		t.Fatalf("clashing IMDb id = %+v", imdbClash)
	}

	// Matching IMDb id resolves to no clash.
	imdbSame := resolveClash(context.Background(), client, false, 222, "", "tt0000222", nil)
	if imdbSame == nil || imdbSame.Clash {
		t.Fatalf("matching IMDb id = %+v, want Clash=false", imdbSame)
	}

	// Provider 500 degrades gracefully without losing clash flag.
	degraded := resolveClash(context.Background(), client, false, 222, "500", "", nil)
	if degraded == nil || !degraded.Clash || degraded.Title != "" || degraded.Year != nil {
		t.Fatalf("provider error clash = %+v, want Clash=true with empty title/year", degraded)
	}

	// Unknown ID degrades gracefully without losing clash flag.
	missing := resolveClash(context.Background(), client, false, 222, "404", "", nil)
	if missing == nil || !missing.Clash || missing.Title != "" || missing.Year != nil {
		t.Fatalf("unknown ID clash = %+v, want Clash=true with empty title/year", missing)
	}

	// Response projection degrades to raw IDs when cache is stale.
	stale := fileIDClashForResponse(true, 222, "333", "", clash)
	if stale == nil || stale.TMDBID != "333" || stale.Title != "" || stale.Year != nil {
		t.Fatalf("stale cache projection = %+v", stale)
	}
	if got := fileIDClashForResponse(false, 222, "333", "", clash); got != nil {
		t.Fatalf("automatic match should report nil clash, got %+v", got)
	}
}
