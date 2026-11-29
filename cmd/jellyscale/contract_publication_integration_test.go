//go:build integration

package main_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Octave reads the published document, not this task's notes. The rules it must
// follow are in the document an app can fetch from a running server.
func TestJS301ContractPublishesTheRulesAnAppMustFollow(t *testing.T) {
	_, base := servertest.StartServing(t, servertest.NewDatabase(t))
	answer := servertest.Get(t, base, "/api/v1/contract")
	if answer.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/contract: status %d: %s", answer.Status, answer.Body)
	}
	var published map[string]any
	if err := json.Unmarshal(answer.Body, &published); err != nil {
		t.Fatal(err)
	}
	info, _ := published["info"].(map[string]any)
	description, _ := info["description"].(string)
	for _, rule := range []string{
		"any capitals",
		"identity says the server takes it",
		"unknown action",
		"retry",
		"15 seconds",
		"foreign",
		"check-address",
	} {
		if !strings.Contains(description, rule) {
			t.Errorf("info.description does not publish %q: %s", rule, description)
		}
	}

	paths, _ := published["paths"].(map[string]any)
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, raw := range methods {
			operation, _ := raw.(map[string]any)
			refusals, ok := operation["x-refusals"].([]any)
			if !ok || len(refusals) == 0 {
				t.Errorf("%s %s lists no refusals", method, path)
			}
			responses, _ := operation["responses"].(map[string]any)
			for status, response := range responses {
				declared, _ := response.(map[string]any)
				content, _ := declared["content"].(map[string]any)
				media, _ := content["application/json"].(map[string]any)
				if _, ok := media["example"]; !ok {
					t.Errorf("%s %s answer %s has no example", method, path, status)
				}
			}
		}
	}

	components, _ := published["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	identity, _ := schemas["Identity"].(map[string]any)
	if properties, ok := identity["properties"].(map[string]any); !ok || properties["service"] == nil || properties["release"] == nil || properties["versions"] == nil {
		t.Errorf("Identity is not a real schema: %v", identity)
	}
	refusal, _ := schemas["Refusal"].(map[string]any)
	properties, _ := refusal["properties"].(map[string]any)
	for _, name := range []string{"service", "reason", "action"} {
		if properties[name] == nil {
			t.Errorf("Refusal has no %s property: %v", name, refusal)
		}
	}
	for _, name := range []string{"reason", "action"} {
		property, _ := properties[name].(map[string]any)
		if _, closed := property["enum"]; closed {
			t.Errorf("Refusal.%s is an enum, but its set is open", name)
		}
	}
}
