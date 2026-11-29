package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
)

// Each refusal the published list names has an example of its own in the served
// contract, with the action the list gives it (contract.md rule 1). A refusal that shows
// only another's example is not shown.
func TestEveryPublishedRefusalHasItsOwnExample(t *testing.T) {
	server := readyServer(t)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/contract: status %d: %s", recorder.Code, recorder.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	reasons, _ := document["x-reasons"].(map[string]any)
	if len(reasons) == 0 {
		t.Fatal("the served contract publishes no reasons")
	}

	examples := examplesIn(document)
	var missing []string
	for name, raw := range reasons {
		item, _ := raw.(map[string]any)
		if !hasExampleOf(examples, name, item["action"]) {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("the served contract has no example of its own for: %v", missing)
	}
}

// examplesIn collects the example bodies a document shows.
func examplesIn(node any) []map[string]any {
	var found []map[string]any
	var walk func(any)
	walk = func(node any) {
		switch typed := node.(type) {
		case map[string]any:
			for key, child := range typed {
				found = append(found, bodiesUnder(key, child)...)
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(node)
	return found
}

// bodiesUnder returns the bodies that a key holds when it is one of the two forms OpenAPI
// uses for an example: "example", or "examples" with each entry's "value".
func bodiesUnder(key string, value any) []map[string]any {
	switch key {
	case "example":
		body, _ := value.(map[string]any)
		if body == nil {
			return nil
		}
		return []map[string]any{body}
	case "examples":
		named, _ := value.(map[string]any)
		var bodies []map[string]any
		for _, entry := range named {
			item, _ := entry.(map[string]any)
			body, _ := item["value"].(map[string]any)
			if body != nil {
				bodies = append(bodies, body)
			}
		}
		return bodies
	}
	return nil
}

// hasExampleOf says whether one of the examples is a jellyscale refusal with that reason and action.
func hasExampleOf(examples []map[string]any, reason string, action any) bool {
	for _, body := range examples {
		if body["service"] == "jellyscale" && body["reason"] == reason && body["action"] == action {
			return true
		}
	}
	return false
}
