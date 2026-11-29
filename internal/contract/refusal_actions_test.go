package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// The next action a refusal answers with is one the published contract names for
// its reason, so an app built from the contract expects every action it gets.
func TestARefusalsActionIsPublishedForItsReason(t *testing.T) {
	server := readyServer(t)
	get := func(path string, into any) {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if err := json.Unmarshal(recorder.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, recorder.Body)
		}
	}
	var published struct {
		Reasons map[string]struct {
			Action  string   `json:"action"`
			Actions []string `json:"actions"` // Every action, when there is more than one.
		} `json:"x-reasons"`
	}
	get("/api/v1/contract", &published)
	// A version newer than any served, and one older.
	for _, path := range []string{"/api/v9/contract", "/api/v0/contract"} {
		var refusal struct {
			Reason string `json:"reason"`
			Action string `json:"action"`
		}
		get(path, &refusal)
		reason := published.Reasons[refusal.Reason]
		if !slices.Contains(append(reason.Actions, reason.Action), refusal.Action) {
			t.Errorf("GET %s answers %s with %s, which the contract doesn't publish for it", path, refusal.Reason, refusal.Action)
		}
	}
}
