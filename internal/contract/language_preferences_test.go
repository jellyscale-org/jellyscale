package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// identity advertises the two preference operations and Play's soft hints, so an
// app sends one only to a server that takes it.
func TestIdentityAdvertisesLanguagePreferencesAndSoftHints(t *testing.T) {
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
			Operations     []string            `json:"operations"`
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &identity); err != nil || len(identity.Versions) != 1 {
		t.Fatalf("identity is %q: %v", answer.Body.String(), err)
	}
	for _, operation := range []string{"getLanguagePreferences", "setLanguagePreferences"} {
		if !slices.Contains(identity.Versions[0].Operations, operation) {
			t.Errorf("identity does not advertise %s: %v", operation, identity.Versions[0].Operations)
		}
	}
	for _, hint := range []string{"preferredAudioLanguage", "preferredSubtitleLanguage"} {
		if !slices.Contains(identity.Versions[0].OptionalFields["startPlayback"], hint) {
			t.Errorf("identity does not take startPlayback's %s: %v", hint, identity.Versions[0].OptionalFields["startPlayback"])
		}
	}
}

// The published contract declares the operations before they are served: who
// may call them, both forms of sign-in, their refusals and the preference shape.
func TestContractPublishesLanguagePreferencesForSignedInDevices(t *testing.T) {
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
	published := document.Paths["/api/{version}/preferences/languages"]
	for method, operation := range map[string]string{"get": "getLanguagePreferences", "put": "setLanguagePreferences"} {
		entry := published[method]
		if entry["operationId"] != operation || entry["x-who-may-call"] != "signed-in-device" {
			t.Errorf("the contract's %s of preferences is %v, want %s for signed-in-device", method, entry, operation)
		}
		security, _ := entry["security"].([]any)
		if len(security) != 2 {
			t.Errorf("the contract's %s security is %v, want a bearer credential and a browser's cookie with page key", method, security)
		}
		refusals, _ := entry["x-refusals"].([]any)
		if !slices.Contains(refusals, any("not-signed-in")) || !slices.Contains(refusals, any("version-not-served")) {
			t.Errorf("the contract's %s refusals are %v", method, refusals)
		}
	}
	putRefusals, _ := published["put"]["x-refusals"].([]any)
	for _, reason := range []any{"invalid-request", "request-timed-out"} {
		if !slices.Contains(putRefusals, reason) {
			t.Errorf("the write's refusals are %v, want %v", putRefusals, reason)
		}
	}
	schema := document.Components.Schemas["LanguagePreferences"]
	properties, _ := schema["properties"].(map[string]any)
	for _, field := range []string{"audioMode", "preferredAudioLanguage", "subtitleMode", "preferredSubtitleLanguage"} {
		if _, ok := properties[field]; !ok {
			t.Errorf("LanguagePreferences has no %s: %v", field, schema)
		}
	}
	enums := func(field string) []any {
		definition, _ := properties[field].(map[string]any)
		values, _ := definition["enum"].([]any)
		return values
	}
	if got := enums("audioMode"); len(got) != 2 || got[0] != "original" || got[1] != "preferred" {
		t.Errorf("audioMode is %v, want original and preferred", got)
	}
	if got := enums("subtitleMode"); len(got) != 3 || got[0] != "off" || got[1] != "when-needed" || got[2] != "always" {
		t.Errorf("subtitleMode is %v, want off, when-needed and always", got)
	}
	description, _ := schema["description"].(string)
	if !strings.Contains(description, "audioMode original") {
		t.Errorf("the schema does not state its defaults: %v", description)
	}
}

// A language is kept in the one form getTitle's track facts use, and a value
// that is not a language is refused at the write boundary.
func TestDeclaredPreferencesNormalizeLanguagesAndRefuseUnknownValues(t *testing.T) {
	english, french, nonsense := "en", "por-BR", "not-a-language"
	preferences, ok := declaredPreferences(languagePreferences{
		AudioMode: "preferred", PreferredAudioLanguage: &english,
		SubtitleMode: "when-needed", PreferredSubtitleLanguage: &french,
	})
	if !ok || preferences.PreferredAudioLanguage == nil || *preferences.PreferredAudioLanguage != "eng" ||
		preferences.PreferredSubtitleLanguage == nil || *preferences.PreferredSubtitleLanguage != "por-BR" {
		t.Fatalf("normalized preferences are %+v (ok %v)", preferences, ok)
	}
	for _, body := range []languagePreferences{
		{AudioMode: "anything", SubtitleMode: "off"},
		{AudioMode: "original", SubtitleMode: "anything"},
		{AudioMode: "preferred", SubtitleMode: "off"},
		{AudioMode: "original", SubtitleMode: "off", PreferredAudioLanguage: &english},
		{AudioMode: "original", SubtitleMode: "off", PreferredAudioLanguage: &nonsense},
		{AudioMode: "original", SubtitleMode: "off", PreferredSubtitleLanguage: &nonsense},
	} {
		if _, ok := declaredPreferences(body); ok {
			t.Errorf("declaredPreferences accepted %+v", body)
		}
	}
}

// The published contract states the preference-to-Play mapping, "original",
// the hint's match and track order, what the answer's ids mean, when hints are
// ignored, and that identity's operation list covers both roles.
func TestContractStatesPreferenceMappingHintRulesAndIdentityScope(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d", answer.Code)
	}
	contract := answer.Body.String()
	for _, phrase := range []string{
		"original sends no preferredAudioLanguage", "plays the file's marked original audio track when known",
		"off sends no subtitle hint or pick", "when-needed", "always sends", "unknown audio language counts as different",
		"An exact track language wins", "commentary and audio description tracks by published flag or title",
		"an exact-language WebVTT or bitmap-cues candidate beats a base-language in-file one",
		"plain full dialogue before hearing-impaired (SDH), before title-word forced or signs-and-songs",
		"before disposition-flagged forced",
		"text subtitles before picture subtitles",
		"an exact forced picture track beats a base-language full text one",
		"Commentary subtitle tracks",
		"the first declared track wins a tie",
		"answer's selected ids are authoritative", "under maxBitrate", "converted or re-encoded HLS playbacks",
		"identity is not role-scoped", "external WebVTT link", "audioMode preferred with no preferredAudioLanguage",
	} {
		if !strings.Contains(contract, phrase) {
			t.Errorf("the contract does not state %q", phrase)
		}
	}
}

// A soft hint that is not a language names no track, so it cannot refuse Play.
func TestSoftHintIgnoresAnUnknownLanguage(t *testing.T) {
	english, nonsense := "EN", "nothing"
	if got := softHint(&english); got != "eng" {
		t.Errorf("softHint(%q) = %q, want eng", english, got)
	}
	if got := softHint(&nonsense); got != "" {
		t.Errorf("softHint(%q) = %q, want no hint", nonsense, got)
	}
	if got := softHint(nil); got != "" {
		t.Errorf("softHint(nil) = %q, want no hint", got)
	}
}
