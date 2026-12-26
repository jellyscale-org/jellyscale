package contract

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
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

// An app sends the declaration only when identity lists it, so identity lists it with the two
// operations that serve what it declares for: the manifest and the packs of a picture subtitle.
func TestIdentityListsTheSubtitleDeclarationWithTheOperationsThatServeIt(t *testing.T) {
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
	if fields := version.OptionalFields["startPlayback"]; !slices.Contains(fields, "device.subtitles") {
		t.Errorf("identity lists %v for startPlayback, want device.subtitles among them", fields)
	}
	for _, id := range []string{"getPlaybackBitmapManifest", "getPlaybackBitmapWindow"} {
		if !slices.Contains(version.Operations, id) {
			t.Errorf("identity does not list %s", id)
		}
	}
	if fields := version.OptionalFields["startPlayback"]; !slices.Contains(fields, "device.file.subtitlesByContainer") {
		t.Errorf("identity lists %v for startPlayback, want device.file.subtitlesByContainer among them", fields)
	}
}

func TestSubtitlesByContainerAndSubtitleRetryAfterPublished(t *testing.T) {
	_, document := publishedContract(t)

	// DeviceStatement.file.subtitlesByContainer is an optional map of string arrays.
	fileProps := at(t, document, "components", "schemas", "DeviceStatement", "properties", "file", "properties")
	byContainer, ok := fileProps.(map[string]any)["subtitlesByContainer"].(map[string]any)
	if !ok {
		t.Fatalf("DeviceStatement.file.subtitlesByContainer missing: %+v", fileProps)
	}
	addl, _ := byContainer["additionalProperties"].(map[string]any)
	items, _ := addl["items"].(map[string]any)
	if byContainer["type"] != "object" || addl["type"] != "array" || items["type"] != "string" {
		t.Errorf("subtitlesByContainer schema = %+v, want object mapping to array of strings", byContainer)
	}

	// getPlaybackSubtitle 503 response documents Retry-After integer header.
	retryAfter := at(t, document, "paths", "/api/stream/{version}/playbacks/{link}/subtitles/selected.vtt", "get", "responses", "503", "headers", "Retry-After", "schema", "type")
	if retryAfter != "integer" {
		t.Errorf("getPlaybackSubtitle 503 Retry-After schema.type = %v, want integer", retryAfter)
	}

	// Published file-mixed-bitmap-subtitles example shows one in-file picture track and one bitmap-cues track.
	exampleRaw := at(t, document, "paths", "/api/{version}/playbacks", "post", "responses", "201", "content", "application/json", "examples", "file-mixed-bitmap-subtitles", "value")
	example, _ := exampleRaw.(map[string]any)
	if example["delivery"] != "file" {
		t.Fatalf("file-mixed-bitmap-subtitles delivery = %v, want file", example["delivery"])
	}
	subs, _ := example["subtitles"].([]any)
	if len(subs) != 2 {
		t.Fatalf("file-mixed-bitmap-subtitles subtitles len = %d, want 2", len(subs))
	}
	first, _ := subs[0].(map[string]any)
	second, _ := subs[1].(map[string]any)
	if first["delivery"] != "in-file" || first["fileOrder"] != float64(0) {
		t.Errorf("first subtitle = %+v, want in-file with fileOrder 0", first)
	}
	if second["delivery"] != "bitmap-cues" || second["fileOrder"] != nil || second["link"] == "" {
		t.Errorf("second subtitle = %+v, want bitmap-cues with null fileOrder and manifest link", second)
	}
	if err := checkPicks(example); err != nil {
		t.Errorf("file-mixed-bitmap-subtitles failed checkPicks: %v", err)
	}
}
