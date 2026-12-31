package contract

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/people"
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
	for _, operation := range []string{"listProfiles", "selectProfile", "createProfile", "renameProfile", "removeProfile", "me", "listDevices", "getLanguagePreferences", "setLanguagePreferences"} {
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
	for _, field := range []string{"id", "name", "current", "limited", "protected", "pinRequired"} {
		if !slices.Contains(required, any(field)) {
			t.Errorf("Profile does not require %s: %v", field, required)
		}
	}
	properties, _ := schema["properties"].(map[string]any)
	if len(properties) != 6 {
		t.Errorf("Profile has properties %v, want only id, name, current, limited, protected and pinRequired", properties)
	}
	for _, forbidden := range []string{"history", "preferences", "position", "playback", "email", "accountId", "avatar"} {
		if _, present := properties[forbidden]; present {
			t.Errorf("Profile publishes %s", forbidden)
		}
	}
	listSchema := document.Components.Schemas["ProfileList"]
	if _, present := listSchema["minItems"]; present {
		t.Errorf("ProfileList adds minItems: %v", listSchema)
	}
	if _, present := listSchema["oneOf"]; present {
		t.Errorf("ProfileList adds oneOf: %v", listSchema)
	}
	listProperties, _ := listSchema["properties"].(map[string]any)
	profilesProperty, ok := listProperties["profiles"].(map[string]any)
	if !ok {
		t.Errorf("ProfileList does not publish profiles: %v", listSchema)
	} else if _, present := profilesProperty["minItems"]; present {
		t.Errorf("ProfileList.profiles adds minItems: %v", profilesProperty)
	}
	selection := document.Components.Schemas["ProfileSelection"]
	selectionRequired, _ := selection["required"].([]any)
	if !slices.Contains(selectionRequired, any("profileId")) {
		t.Errorf("ProfileSelection does not require profileId: %v", selection)
	}
	selectionProperties, _ := selection["properties"].(map[string]any)
	if len(selectionProperties) != 2 || selectionProperties["profileId"] == nil || selectionProperties["pin"] == nil {
		t.Errorf("ProfileSelection takes %v, want profileId and optional pin", selectionProperties)
	}

	contract := answer.Body.String()
	for _, phrase := range []string{
		"No separate history, preferences, playback position, email, account id or other account field is exposed",
		"unauthenticated or malformed request returns a refusal with no profiles, identifiers or labels",
		"a TV signed in by approval starts on the approving device's currently selected profile of the same account",
		"The TV inherits the approving device's currently selected profile of the same account as its starting profile",
		"may be empty or provider-supplied, and is sanitized and bounded when read",
		"snapshot initialized from the provider account's name at a new sign-in",
		"profileId is a UUID accepted in any letter case, treated as opaque; clients must send the id verbatim without case-folding it",
		"profiles lists this account's profiles oldest first, at least one for a normal signed-in account, and exactly one marked current for this signed-in device",
		"clients should still decode defensively, tolerating an empty list or zero or multiple current entries without crashing",
		"schema adds no minItems or oneOf enforcement",
		"same invalid-request refusal",
		"another account's profile id and a malformed id",
		"unknown request fields, including any client-supplied account or ownership claim, are ignored",
		"requiring no re-authentication, password or provider proof",
		"shared storage so every replica resolves",
	} {
		if !strings.Contains(contract, phrase) {
			t.Errorf("the contract does not state %q", phrase)
		}
	}
	for _, stale := range []string{
		"never history, preferences, playback position, account id, email or account name",
		"never an email address or another account fact",
		"No listing exposes history, preferences, playback position, email or any account fact",
	} {
		if strings.Contains(contract, stale) {
			t.Errorf("the contract still says %q", stale)
		}
	}
}

// declaredProfileSelection reads only one string profileId, ignoring unknown
// fields and refusing duplicates regardless of key case or trailing data.
func TestDeclaredProfileSelectionReadsOnlyOneProfileId(t *testing.T) {
	const profileID = "1f8f7c2a-4a63-4b8e-9fd4-6b7f9b4e2a10"
	cases := []struct {
		name   string
		body   string
		wantID string
		wantOK bool
	}{
		{"one profileId", `{"profileId":"` + profileID + `"}`, profileID, true},
		{"case-folded key", `{"ProfileId":"` + profileID + `"}`, profileID, true},
		{"unknown fields ignored", `{"accountId":"other","profileId":"` + profileID + `","note":{"any":"thing"}}`, profileID, true},
		{"unknown field after profileId", `{"profileId":"` + profileID + `","unknown":null}`, profileID, true},
		{"empty string is read then refused by id shape", `{"profileId":""}`, "", true},
		{"duplicate keys", `{"profileId":"` + profileID + `","profileId":"other"}`, "", false},
		{"duplicate keys differing by case", `{"profileId":"` + profileID + `","PROFILEID":"other"}`, "", false},
		{"trailing object", `{"profileId":"` + profileID + `"} {}`, "", false},
		{"trailing token", `{"profileId":"` + profileID + `"} leftover`, "", false},
		{"comma after object", `{"profileId":"` + profileID + `"},`, "", false},
		{"null value", `{"profileId":null}`, "", false},
		{"number value", `{"profileId":123}`, "", false},
		{"boolean value", `{"profileId":true}`, "", false},
		{"array value", `{"profileId":["` + profileID + `"]}`, "", false},
		{"object value", `{"profileId":{"id":"` + profileID + `"}}`, "", false},
		{"missing profileId", `{}`, "", false},
		{"unknown fields only", `{"accountId":"other"}`, "", false},
		{"malformed JSON", `{"profileId":"` + profileID + `"`, "", false},
		{"not an object", `["` + profileID + `"]`, "", false},
		{"empty body", ``, "", false},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			got, _, ok := declaredProfileSelection([]byte(row.body))
			if ok != row.wantOK || got != row.wantID {
				t.Fatalf("declaredProfileSelection(%q) = %q, %v; want %q, %v", row.body, got, ok, row.wantID, row.wantOK)
			}
		})
	}
}

// An oversized selection body is refused as invalid-request before the people
// service is touched.
func TestSelectProfileRefusesAnOversizedBody(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	const profileID = "1f8f7c2a-4a63-4b8e-9fd4-6b7f9b4e2a10"
	body := `{"profileId":"` + profileID + `","padding":"` + strings.Repeat("x", bodyLimit) + `"}`
	request := httptest.NewRequest(http.MethodPut, "/api/v1/profiles/selected", strings.NewReader(body))
	request = request.WithContext(context.WithValue(request.Context(), viewerKey{}, people.Viewer{
		AccountID: profileID, DeviceID: profileID, ProfileID: profileID,
	}))
	answer := httptest.NewRecorder()
	server.selectProfile(answer, request, nil)
	if answer.Code != http.StatusBadRequest {
		t.Fatalf("an oversized selection body: status %d, want 400: %s", answer.Code, answer.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatalf("an oversized selection body's refusal: %v: %s", err, answer.Body.String())
	}
	if document["service"] != "jellyscale" || document["reason"] != "invalid-request" || document["action"] != "update-app" {
		t.Fatalf("an oversized selection body's refusal is %s, want invalid-request", answer.Body.String())
	}
}
