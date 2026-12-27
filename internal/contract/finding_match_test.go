package contract

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMatchContractDeclaresOperatorOnlyOperationsAndReasons(t *testing.T) {
	server := readyServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/contract = %d", recorder.Code)
	}
	var doc struct {
		Reasons map[string]struct {
			Status int    `json:"status"`
			Action string `json:"action"`
			Owner  string `json:"owner"`
		} `json:"x-reasons"`
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			WhoMayCall  string `json:"x-who-may-call"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct {
		status int
		action string
		owner  string
	}{
		"operator-required":                {403, "ask-operator", "People"},
		"metadata-provider-not-configured": {503, "ask-operator", "Collection"},
		"metadata-provider-unavailable":    {503, "retry", "Collection"},
		"match-changed":                    {409, "reload", "Collection"},
		"match-not-found":                  {404, "reload", "Collection"},
	} {
		got, ok := doc.Reasons[name]
		if !ok {
			t.Fatalf("missing published reason %q", name)
		}
		if got.Status != want.status || got.Action != want.action || got.Owner != want.owner {
			t.Errorf("reason %q = %+v, want %+v", name, got, want)
		}
	}
	for path, wantID := range map[string]string{
		"/api/{version}/titles/{titleId}/match":             "getTitleMatch",
		"/api/{version}/titles/{titleId}/match/suggestions": "getTitleMatchSuggestions",
		"/api/{version}/titles/match/posters/{posterToken}": "getTitleMatchSuggestionPoster",
	} {
		op, ok := doc.Paths[path]["get"]
		if !ok {
			t.Fatalf("missing GET %s", path)
		}
		if op.OperationID != wantID || op.WhoMayCall != "signed-in-operator" {
			t.Errorf("GET %s = %+v, want operationId=%s x-who-may-call=signed-in-operator", path, op, wantID)
		}
	}
	for method, wantID := range map[string]string{
		"put":    "applyTitleMatch",
		"delete": "resetTitleMatch",
	} {
		op, ok := doc.Paths["/api/{version}/titles/{titleId}/match"][method]
		if !ok {
			t.Fatalf("missing %s /api/{version}/titles/{titleId}/match", strings.ToUpper(method))
		}
		if op.OperationID != wantID || op.WhoMayCall != "signed-in-operator" {
			t.Errorf("%s match = %+v, want operationId=%s x-who-may-call=signed-in-operator", strings.ToUpper(method), op, wantID)
		}
	}
}

func TestMatchVersionQueryValidation(t *testing.T) {
	valid := strings.Repeat("ab", 32)
	got, ok := matchVersionQuery("matchVersion=" + valid)
	if !ok || got != valid {
		t.Fatalf("valid matchVersionQuery = (%q, %v)", got, ok)
	}
	// Per v1/contract.json, unknown query parameters are ignored.
	got, ok = matchVersionQuery("matchVersion=" + valid + "&extra=1")
	if !ok || got != valid {
		t.Fatalf("matchVersionQuery with extra param = (%q, %v), want (%q, true)", got, ok, valid)
	}
	for _, raw := range []string{
		"",
		"matchVersion=",
		"matchVersion=" + valid + "&matchVersion=" + valid,
		"matchVersion=" + strings.Repeat("AB", 32),
		"matchVersion=short",
		"matchVersion=" + strings.Repeat("zz", 32),
	} {
		if _, ok := matchVersionQuery(raw); ok {
			t.Errorf("matchVersionQuery(%q) accepted invalid input", raw)
		}
	}
}

func TestStartupRefusalCarriesNoStoreAndVaryOnOperatorOperations(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/match"},
		{http.MethodPut, "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/match"},
		{http.MethodDelete, "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/match?matchVersion=" + strings.Repeat("0", 64)},
		{http.MethodGet, "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/match/suggestions"},
		{http.MethodGet, "/api/v1/titles/match/posters/exampleToken"},
	} {
		result := httptest.NewRecorder()
		server.ServeHTTP(result, httptest.NewRequest(target.method, target.path, nil))
		if result.Code != http.StatusServiceUnavailable || !strings.Contains(result.Body.String(), `"reason":"unavailable"`) {
			t.Errorf("%s %s before ready: status %d, body %q; want 503 unavailable", target.method, target.path, result.Code, result.Body.String())
		}
		if got := result.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
			t.Errorf("%s %s before ready: Cache-Control %q, want no-store", target.method, target.path, got)
		}
		vary := strings.ToLower(strings.Join(result.Header().Values("Vary"), ", "))
		for _, want := range []string{"authorization", "cookie", "jellyscale-page-key"} {
			if !strings.Contains(vary, want) {
				t.Errorf("%s %s before ready: Vary %q lacks %q", target.method, target.path, result.Header().Values("Vary"), want)
			}
		}
	}
}

func TestMatchSuggestionsQueryValidation(t *testing.T) {
	q, qSet, year, ySet, ok := matchSuggestionsQuery("")
	if !ok || qSet || ySet || q != "" || year != 0 {
		t.Errorf("empty query = (%q,%v,%d,%v,%v)", q, qSet, year, ySet, ok)
	}
	q, qSet, year, ySet, ok = matchSuggestionsQuery("q=Quiet+Coast&year=1961")
	if !ok || !qSet || q != "Quiet Coast" || !ySet || year != 1961 {
		t.Errorf("valid query = (%q,%v,%d,%v,%v)", q, qSet, year, ySet, ok)
	}
	q, qSet, year, ySet, ok = matchSuggestionsQuery("q=")
	if !ok || !qSet || q != "" || ySet {
		t.Errorf("explicit empty q should be flagged as provided for service validation: (%q,%v,%d,%v,%v)", q, qSet, year, ySet, ok)
	}
	for _, raw := range []string{
		"q=a&q=b",
		"year=1961&year=1962",
		"year=abc",
		"year=+1961",
		"year=01961",
		"year=-1961",
		"q=a;b",
	} {
		if _, _, _, _, ok := matchSuggestionsQuery(raw); ok {
			t.Errorf("matchSuggestionsQuery(%q) accepted invalid input", raw)
		}
	}
}

func TestJoinStillRefusesUnknownWhoMayCall(t *testing.T) {
	source := fstest.MapFS{}
	for _, name := range []string{"v1/contract.json", "v1/operations.json"} {
		data, err := fs.ReadFile(fragments, name)
		if err != nil {
			t.Fatal(err)
		}
		source[name] = &fstest.MapFile{Data: data}
	}
	data := strings.Replace(string(source["v1/operations.json"].Data), `"anyone-with-address"`, `"signed-in-nobody"`, 1)
	source["v1/operations.json"] = &fstest.MapFile{Data: []byte(data)}
	if _, err := join(source); err == nil {
		t.Fatal("join accepted unknown x-who-may-call")
	}
}
