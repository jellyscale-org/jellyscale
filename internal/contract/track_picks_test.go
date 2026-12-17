package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// identity advertises the kept track pick operations so an app calls them only
// on a server that takes them.
func TestIdentityAdvertisesTrackPicks(t *testing.T) {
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
	for _, operation := range []string{"getTrackPicks", "setTrackPicks"} {
		if !slices.Contains(identity.Versions[0].Operations, operation) {
			t.Errorf("identity does not advertise %s: %v", operation, identity.Versions[0].Operations)
		}
	}
}

// The published contract declares both kept track pick operations for
// signed-in devices, with no profile-specific refusal and the pair's schema.
func TestContractPublishesTrackPicksForSignedInDevices(t *testing.T) {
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
	published := document.Paths["/api/{version}/titles/{titleId}/track-picks"]
	for method, operation := range map[string]string{"get": "getTrackPicks", "put": "setTrackPicks"} {
		entry := published[method]
		if entry["operationId"] != operation || entry["x-who-may-call"] != "signed-in-device" {
			t.Errorf("the contract's %s of track picks is %v, want %s for signed-in-device", method, entry, operation)
		}
		security, _ := entry["security"].([]any)
		if len(security) != 2 {
			t.Errorf("the contract's %s security is %v, want a bearer credential and a browser's cookie with page key", method, security)
		}
		refusals, _ := entry["x-refusals"].([]any)
		for _, want := range []string{"invalid-request", "not-signed-in", "wrong-origin", "version-not-served"} {
			if !slices.Contains(refusals, any(want)) {
				t.Errorf("the contract's %s refusals are %v, want %s", method, refusals, want)
			}
		}
		if slices.Contains(refusals, any("profile-not-found")) || slices.Contains(refusals, any("not-found")) {
			t.Errorf("the contract's %s publishes a profile-specific refusal: %v", method, refusals)
		}
		if method == "put" {
			for _, want := range []string{"request-timed-out"} {
				if !slices.Contains(refusals, any(want)) {
					t.Errorf("setTrackPicks refusals are %v, want %s", refusals, want)
				}
			}
		}
	}
	schema := document.Components.Schemas["TrackPicks"]
	if schema == nil {
		t.Fatal("the contract publishes no TrackPicks schema")
	}
	required, _ := schema["required"].([]any)
	for _, field := range []string{"audioTrackId", "subtitleTrackId"} {
		if !slices.Contains(required, any(field)) {
			t.Errorf("TrackPicks response does not require %s: %v", field, required)
		}
	}
	properties, _ := schema["properties"].(map[string]any)
	if len(properties) != 2 {
		t.Errorf("TrackPicks has properties %v, want only audioTrackId and subtitleTrackId", properties)
	}
	requestSchema := document.Components.Schemas["TrackPicksRequest"]
	if requestSchema == nil {
		t.Fatal("the contract publishes no TrackPicksRequest schema")
	}
	if required, _ := requestSchema["required"].([]any); len(required) != 0 {
		t.Errorf("TrackPicksRequest requires %v, want both fields optional", required)
	}
	requestProperties, _ := requestSchema["properties"].(map[string]any)
	if len(requestProperties) != 2 {
		t.Errorf("TrackPicksRequest has properties %v, want only audioTrackId and subtitleTrackId", requestProperties)
	}
	put := published["put"]
	body, _ := put["requestBody"].(map[string]any)
	content, _ := body["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	bodySchema, _ := media["schema"].(map[string]any)
	if bodySchema["$ref"] != "#/components/schemas/TrackPicksRequest" {
		t.Errorf("setTrackPicks request body schema is %v, want TrackPicksRequest", bodySchema)
	}
	contract := answer.Body.String()
	for _, phrase := range []string{
		"never applies a kept choice automatically",
		"explicit per-Play pick still wins",
		"or erases it for being unplayable",
		"Malformed or null JSON",
		"whitespace, control-character",
		"only its own profile's picks",
		"no operator surface reaches them",
		"Unknown request fields are ignored",
		"not a UUID is invalid-request",
		"Additive in v1",
		"old servers answer it not-offered",
	} {
		if !strings.Contains(contract, phrase) {
			t.Errorf("the contract does not state %q", phrase)
		}
	}
}

func TestDeclaredTrackPicksAcceptsNullAndOmittedAndRefusesBadValues(t *testing.T) {
	audio, subtitle := "track.1", "sidecar.0"
	picks, ok := declaredTrackPicks(trackPicks{AudioTrackID: &audio, SubtitleTrackID: &subtitle})
	if !ok || picks.AudioTrackID == nil || *picks.AudioTrackID != audio || picks.SubtitleTrackID == nil || *picks.SubtitleTrackID != subtitle {
		t.Fatalf("declaredTrackPicks kept %+v (ok %v)", picks, ok)
	}
	if picks, ok := declaredTrackPicks(trackPicks{}); !ok || picks.AudioTrackID != nil || picks.SubtitleTrackID != nil {
		t.Fatalf("omitted picks are %+v (ok %v), want empty", picks, ok)
	}
	empty, long, control, c1, space := "", strings.Repeat("x", 257), "bad\nid", "bad\u0085id", "bad id"
	for _, body := range []trackPicks{
		{AudioTrackID: &empty},
		{SubtitleTrackID: &empty},
		{AudioTrackID: &long},
		{AudioTrackID: &control},
		{SubtitleTrackID: &control},
		{AudioTrackID: &c1},
		{SubtitleTrackID: &space},
	} {
		if _, ok := declaredTrackPicks(body); ok {
			t.Errorf("declaredTrackPicks accepted %+v", body)
		}
	}
}

func TestGetTrackPicksRefusesMalformedTitleIDBeforeReadingPeople(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/titles/not-a-uuid/track-picks", nil)
	answer := httptest.NewRecorder()
	server.getTrackPicks(answer, request, map[string]string{"titleId": "not-a-uuid"})
	if answer.Code != http.StatusBadRequest {
		t.Fatalf("malformed title id: status %d, want 400: %s", answer.Code, answer.Body.String())
	}
	var refusal map[string]any
	if err := json.Unmarshal(answer.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("malformed title id refusal: %v: %s", err, answer.Body.String())
	}
	if refusal["reason"] != "invalid-request" || refusal["action"] != "update-app" {
		t.Fatalf("malformed title id refusal is %s, want invalid-request", answer.Body.String())
	}
}
