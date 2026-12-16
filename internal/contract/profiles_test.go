package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// identity advertises the profile operations so a client calls them only when
// a server offers them, and existing operations are still listed.
func TestIdentityAdvertisesProfileOperations(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("identity: status %d, body %q", answer.Code, answer.Body.String())
	}
	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &identity); err != nil || len(identity.Versions) != 1 {
		t.Fatalf("identity is %q: %v", answer.Body.String(), err)
	}
	for _, operation := range []string{"listProfiles", "selectProfile", "me", "listDevices", "getLanguagePreferences", "setLanguagePreferences"} {
		if !slices.Contains(identity.Versions[0].Operations, operation) {
			t.Errorf("identity does not advertise %s: %v", operation, identity.Versions[0].Operations)
		}
	}
}

// The published contract declares the profile operations additively: both
// sign-in forms, existing refusal shapes, only opaque id/display name/current in
// a listing, no ownership claim in a selection, and no history, preferences,
// position, account or email exposure.
func TestContractPublishesProfilesForSignedInDevices(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	var document struct {
		Paths      map[string]map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	list := document.Paths["/api/{version}/profiles"]["get"]
	selectPath := document.Paths["/api/{version}/profiles/selected"]["put"]
	if list["operationId"] != "listProfiles" || selectPath["operationId"] != "selectProfile" {
		t.Fatalf("profile operations are %v and %v", list["operationId"], selectPath["operationId"])
	}
	for name, entry := range map[string]map[string]any{"listProfiles": list, "selectProfile": selectPath} {
		if entry["x-who-may-call"] != "signed-in-device" {
			t.Errorf("%s is open to %v, want signed-in-device", name, entry["x-who-may-call"])
		}
		security, _ := entry["security"].([]any)
		if len(security) != 2 {
			t.Errorf("%s security is %v, want a bearer credential and a browser's cookie with page key", name, security)
		}
		refusals, _ := entry["x-refusals"].([]any)
		for _, want := range []string{"not-signed-in", "wrong-origin", "version-not-served"} {
			if !slices.Contains(refusals, any(want)) {
				t.Errorf("%s refusals are %v, want %s", name, refusals, want)
			}
		}
	}
	selectRefusals, _ := selectPath["x-refusals"].([]any)
	for _, want := range []string{"invalid-request", "request-timed-out"} {
		if !slices.Contains(selectRefusals, any(want)) {
			t.Errorf("selectProfile refusals are %v, want %s", selectRefusals, want)
		}
	}
	if slices.Contains(selectRefusals, any("profile-not-found")) || slices.Contains(selectRefusals, any("not-found")) {
		t.Errorf("selectProfile publishes a profile-specific refusal: %v", selectRefusals)
	}

	schema := document.Components.Schemas["Profile"]
	if schema == nil {
		t.Fatal("the contract publishes no Profile schema")
	}
	required, _ := schema["required"].([]any)
	for _, field := range []string{"id", "name", "current"} {
		if !slices.Contains(required, any(field)) {
			t.Errorf("Profile does not require %s: %v", field, required)
		}
	}
	properties, _ := schema["properties"].(map[string]any)
	if len(properties) != 3 {
		t.Errorf("Profile has properties %v, want only id, name and current", properties)
	}
	for _, forbidden := range []string{"history", "preferences", "position", "playback", "email", "accountId", "avatar"} {
		if _, present := properties[forbidden]; present {
			t.Errorf("Profile publishes %s", forbidden)
		}
	}
	listSchema := document.Components.Schemas["ProfileList"]
	listProperties, _ := listSchema["properties"].(map[string]any)
	if _, ok := listProperties["profiles"]; !ok {
		t.Errorf("ProfileList does not publish profiles: %v", listSchema)
	}
	selection := document.Components.Schemas["ProfileSelection"]
	selectionRequired, _ := selection["required"].([]any)
	if !slices.Contains(selectionRequired, any("profileId")) {
		t.Errorf("ProfileSelection does not require profileId: %v", selection)
	}
	selectionProperties, _ := selection["properties"].(map[string]any)
	if len(selectionProperties) != 1 {
		t.Errorf("ProfileSelection takes %v, want only profileId", selectionProperties)
	}

	contract := answer.Body.String()
	for _, phrase := range []string{
		"No listing exposes history, preferences, playback position",
		"unauthenticated or malformed request returns a refusal with no profiles, identifiers or labels",
		"same invalid-request refusal",
		"another account's profile id and a malformed id",
		"unknown request fields, including any client-supplied account or ownership claim, are ignored",
		"requiring no re-authentication, password or provider proof",
		"shared storage so every replica resolves",
		"Additive in v1",
		"old clients never call it, and old servers answer it not-offered",
	} {
		if !strings.Contains(contract, phrase) {
			t.Errorf("the contract does not state %q", phrase)
		}
	}
}
