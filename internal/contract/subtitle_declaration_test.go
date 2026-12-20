package contract

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"
)

// A device may declare the subtitle sources it shows beside the film. The field is
// published without being required, so an app built against the older fragment
// and a server that ignores it both stay valid.
func TestDeviceStatementDescribesSubtitleSourcesWithoutRequiringThem(t *testing.T) {
	data, err := fs.ReadFile(fragments, "v1/playback.json")
	if err != nil {
		t.Fatal(err)
	}
	// Other schemas give type as a list, so only DeviceStatement is decoded.
	var document struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	var statement struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type       string `json:"type"`
			Properties map[string]struct {
				Type  string `json:"type"`
				Items struct {
					Type string `json:"type"`
				} `json:"items"`
			} `json:"properties"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(document.Components.Schemas["DeviceStatement"], &statement); err != nil {
		t.Fatal(err)
	}
	subtitles, published := statement.Properties["subtitles"]
	if !published || subtitles.Type != "object" {
		t.Fatalf("DeviceStatement subtitles = %+v (published %v), want an object", subtitles, published)
	}
	if slices.Contains(statement.Required, "subtitles") {
		t.Error("DeviceStatement requires subtitles; an app built before it could not send its statement")
	}
	for _, name := range []string{"externalText", "externalBitmap"} {
		list, listed := subtitles.Properties[name]
		if !listed || list.Type != "array" || list.Items.Type != "string" {
			t.Errorf("DeviceStatement subtitles.%s = %+v (published %v), want a list of strings", name, list, listed)
		}
	}
}

// Nothing serves the declaration yet, so identity must not offer it: an app sends
// an optional field only when identity lists it, which keeps every shipped app's
// requests and answers as they were.
func TestSubtitleDeclarationIsNotAdvertisedUntilServed(t *testing.T) {
	joined, err := join(fragments)
	if err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	if fields := joined.optionalFields["startPlayback"]; slices.Contains(fields, "device.subtitles") {
		t.Errorf("the joined contract lists device.subtitles for startPlayback: %v", fields)
	}

	identity := httptest.NewRecorder()
	readyServer(t).ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/api", nil))
	var published struct {
		Versions []struct {
			Operations     []string            `json:"operations"`
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	if len(published.Versions) != 1 {
		t.Fatalf("identity lists %d versions, want 1", len(published.Versions))
	}
	version := published.Versions[0]
	if fields := version.OptionalFields["startPlayback"]; slices.Contains(fields, "device.subtitles") {
		t.Errorf("identity lists device.subtitles for startPlayback: %v", fields)
	}
	for _, id := range []string{"getPlaybackBitmapManifest", "getPlaybackBitmapWindow"} {
		if slices.Contains(version.Operations, id) {
			t.Errorf("identity lists %s, which no server serves yet", id)
		}
	}
}

// Opening the gate is one line in startPlayback's optional fields: the declaration
// resolves through the request body to the published DeviceStatement field, and a
// misspelling of it does not.
func TestListingTheSubtitleDeclarationOpensTheGate(t *testing.T) {
	opened, err := join(withStartPlaybackField(t, fragmentsForTest(t), "device.subtitles"))
	if err != nil {
		t.Fatalf("listing device.subtitles does not join: %v", err)
	}
	if fields := opened.optionalFields["startPlayback"]; !slices.Contains(fields, "device.subtitles") {
		t.Errorf("startPlayback's optional fields = %v, want device.subtitles", fields)
	}
	if _, err := join(withStartPlaybackField(t, fragmentsForTest(t), "device.subtitle")); err == nil {
		t.Error("a misspelled optional field joined")
	}
}

// withStartPlaybackField is source with the published playback fragment listing
// one more optional field for startPlayback.
func withStartPlaybackField(t *testing.T, source fstest.MapFS, field string) fstest.MapFS {
	t.Helper()
	data, err := fs.ReadFile(fragments, "v1/playback.json")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	start := document["paths"].(map[string]any)["/api/{version}/playbacks"].(map[string]any)["post"].(map[string]any)
	start["x-optional-fields"] = append(start["x-optional-fields"].([]any), field)
	if data, err = json.Marshal(document); err != nil {
		t.Fatal(err)
	}
	source["v1/playback.json"] = &fstest.MapFile{Data: data}
	return source
}
