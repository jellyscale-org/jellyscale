//go:build integration

package people_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// The published contract names the web sign-in's operations, the two new reasons
// with their actions, and both forms of signed-in device, so that an app can be
// built against it before it is served.
func TestTheContractPublishesTheWebSignInTheNewReasonsAndBothFormsOfSignIn(t *testing.T) {
	_, _, base := plainServer(t)
	response, err := appClient.Get(base + "/api/v1/contract")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var document struct {
		Paths      map[string]map[string]map[string]any `json:"paths"`
		Reasons    map[string]map[string]any            `json:"x-reasons"`
		Components struct {
			SecuritySchemes map[string]map[string]any `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		t.Fatalf("the published contract: %v", err)
	}
	web := document.Paths["/api/{version}/sign-in/web"]
	for method, id := range map[string]string{"get": "webSignIn", "post": "finishWebSignIn"} {
		operation := web[method]
		if operation["operationId"] != id || operation["x-who-may-call"] != "anyone-with-address" || operation["x-why-open"] == "" || operation["x-why-open"] == nil {
			t.Fatalf("the contract's %s of /sign-in/web is %v, want %s, open to anyone with the address, and why", method, operation, id)
		}
	}
	wrong := document.Reasons["wrong-origin"]
	actions, _ := wrong["actions"].([]any)
	if wrong["status"] != float64(403) || len(actions) != 2 || !slices.Contains(actions, any("ask-operator")) || !slices.Contains(actions, any("update-app")) {
		t.Fatalf("the contract publishes wrong-origin as %v, want status 403 and both actions", wrong)
	}
	if proof := document.Reasons["provider-did-not-ask"]; proof["action"] != "ask-operator" {
		t.Fatalf("the contract publishes provider-did-not-ask as %v, want the action ask-operator", proof)
	}
	refusals := func(path, method string) []any {
		list, _ := document.Paths[path][method]["x-refusals"].([]any)
		return list
	}
	for _, want := range []struct{ path, method, reason string }{
		{"/api/{version}/sign-in/web", "get", "wrong-origin"}, {"/api/{version}/sign-in/web", "get", "invalid-request"},
		{"/api/{version}/sign-in/web", "post", "wrong-origin"}, {"/api/{version}/sign-in/web", "post", "sign-in-ended"},
		{"/api/{version}/sign-in/return", "get", "provider-did-not-ask"},
		{"/api/{version}/me", "get", "wrong-origin"}, {"/api/{version}/devices", "get", "wrong-origin"},
		{"/api/{version}/sign-out", "post", "wrong-origin"},
	} {
		if !slices.Contains(refusals(want.path, want.method), any(want.reason)) {
			t.Fatalf("the contract's %s %s refusals %v don't name %s", want.method, want.path, refusals(want.path, want.method), want.reason)
		}
	}

	// Each signed-in operation names the bearer credential, or the cookie together with the page key.
	scheme := func(name string) map[string]any { return document.Components.SecuritySchemes[name] }
	for _, call := range []struct{ path, method string }{
		{"/api/{version}/me", "get"}, {"/api/{version}/devices", "get"}, {"/api/{version}/devices/{id}", "delete"}, {"/api/{version}/sign-out", "post"},
	} {
		security, _ := document.Paths[call.path][call.method]["security"].([]any)
		var bearer, browser bool
		for _, item := range security {
			requirement, _ := item.(map[string]any)
			switch len(requirement) {
			case 1:
				for name := range requirement {
					bearer = bearer || (scheme(name)["type"] == "http" && scheme(name)["scheme"] == "bearer")
				}
			case 2:
				var cookie, key bool
				for name := range requirement {
					cookie = cookie || (scheme(name)["type"] == "apiKey" && scheme(name)["in"] == "cookie")
					key = key || (scheme(name)["type"] == "apiKey" && scheme(name)["in"] == "header" && scheme(name)["name"] == pageKeyHeader)
				}
				browser = browser || (cookie && key)
			}
		}
		if !bearer || !browser {
			t.Fatalf("the contract's %s %s security is %v, want the bearer credential, or the cookie together with the page key", call.method, call.path, security)
		}
	}
}

// textOf is every string a part of the contract holds, as one text.
func textOf(part any) string {
	switch value := part.(type) {
	case string:
		return value + "\n"
	case []any:
		out := ""
		for _, item := range value {
			out += textOf(item)
		}
		return out
	case map[string]any:
		out := ""
		for key, item := range value {
			out += key + "\n" + textOf(item)
		}
		return out
	}
	return ""
}

// The contract an app is built from says when a web sign-in ends by time, and
// from which time an app tells that it did (the sign-in time the finish answer
// gives), and the rule that media, subtitle and picture links read no credential.
// The words are the contract's own and are judged by a reviewer reading them; this
// keeps them from being left out, looking only for the figures and the names.
func TestTheContractStatesTheTwoLimitsAndTheMediaLinkRule(t *testing.T) {
	_, _, base := plainServer(t)
	response, err := appClient.Get(base + "/api/v1/contract")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var document map[string]any
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		t.Fatalf("the published contract: %v", err)
	}
	paths, _ := document["paths"].(map[string]any)
	web, _ := paths["/api/{version}/sign-in/web"].(map[string]any)
	finish := strings.ToLower(textOf(web["post"]))
	for _, want := range []string{"14 days", "30 days", "signedinat"} {
		if !strings.Contains(finish, want) {
			t.Fatalf("the contract's finish of a web sign-in doesn't say %q: an app can't tell a sign-in that ended by time", want)
		}
	}
	rule := false
	for _, text := range strings.Split(strings.ToLower(textOf(document)), "\n") {
		rule = rule || (strings.Contains(text, "media") && strings.Contains(text, "subtitle") && strings.Contains(text, "picture") && strings.Contains(text, "credential"))
	}
	if !rule {
		t.Fatalf("no text of the contract says what media, subtitle and picture links read: a browser's player can't be built from it")
	}
}
