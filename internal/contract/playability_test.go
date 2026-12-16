package contract

import (
	"encoding/json"
	"io/fs"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
)

// The playable-here answer is additive: getTitle takes an optional device
// query, Version carries an optional playableHere, and no existing required
// field or refusal changes.
func TestPlayableHereIsAdditiveInTheContract(t *testing.T) {
	joined, err := join(fragments)
	if err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	if fields := joined.optionalFields["getTitle"]; len(fields) != 1 || fields[0] != "device" {
		t.Fatalf("identity's optional fields for getTitle = %v, want [device]", fields)
	}

	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
				Schema   struct {
					Type      string `json:"type"`
					MaxLength int    `json:"maxLength"`
				} `json:"schema"`
			} `json:"parameters"`
			OptionalFields []string `json:"x-optional-fields"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Description string `json:"description"`
					Ref         string `json:"$ref"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	getTitle := document.Paths["/api/{version}/titles/{titleId}"]["get"]
	var foundDevice bool
	for _, parameter := range getTitle.Parameters {
		if parameter.Name != "device" {
			continue
		}
		foundDevice = true
		if parameter.In != "query" || parameter.Required || parameter.Schema.Type != "string" || parameter.Schema.MaxLength != deviceQueryLimit {
			t.Errorf("getTitle device parameter = %+v, want optional string query of %d bytes", parameter, deviceQueryLimit)
		}
	}
	if !foundDevice {
		t.Error("getTitle does not publish the optional device query parameter")
	}

	version, ok := document.Components.Schemas["Version"]
	if !ok {
		t.Fatal("finding fragment has no Version schema")
	}
	for _, required := range version.Required {
		if required == "playableHere" {
			t.Error("Version requires playableHere; an old client could not ignore it")
		}
	}
	if version.Properties["playableHere"].Ref != "#/components/schemas/PlayableHere" {
		t.Errorf("Version.playableHere = %+v, want the PlayableHere schema", version.Properties["playableHere"])
	}
	playable, ok := document.Components.Schemas["PlayableHere"]
	if !ok {
		t.Fatal("finding fragment has no PlayableHere schema")
	}
	if len(playable.Required) != 1 || playable.Required[0] != "playable" {
		t.Errorf("PlayableHere required = %v, want [playable]", playable.Required)
	}
	for _, field := range []string{"playable", "reason", "action"} {
		if _, present := playable.Properties[field]; !present {
			t.Errorf("PlayableHere does not publish %s", field)
		}
	}
	if description := playable.Properties["reason"].Description; !strings.Contains(description, "when playable is false") {
		t.Errorf("PlayableHere.reason does not say it is given only for cannot-play: %q", description)
	}
}

func TestDeviceQueryAcceptsOneValidObjectAndIgnoresTheRest(t *testing.T) {
	valid := `{"delivery":["file"],"file":{"containers":["mkv"],"choosesAudio":true},"unknown":1}`
	encoded := url.QueryEscape(valid)
	device, ok := deviceQuery("device=" + encoded)
	if !ok || len(device.Delivery) != 1 || device.Delivery[0] != "file" ||
		len(device.File.Containers) != 1 || device.File.Containers[0] != "mkv" || !device.File.ChoosesAudio {
		t.Fatalf("valid device query = %+v, %v", device, ok)
	}
	if _, ok := deviceQuery("DEVICE=" + encoded); !ok {
		t.Error("device query key was not matched in any letter case")
	}
	if _, ok := deviceQuery("stray=%zz&device=" + encoded); !ok {
		t.Error("a malformed undeclared query parameter refused the valid device query")
	}

	for _, each := range []struct {
		name, raw string
	}{
		{"absent", ""},
		{"malformed escape", "device=%zz"},
		{"empty", "device="},
		{"whitespace", "device=+++"},
		{"invalid json", "device=%7B"},
		{"duplicate", "device=%7B%7D&device=%7B%7D"},
		{"null", "device=null"},
		{"array", "device=%5B%5D"},
		{"string", "device=%22file%22"},
		{"number", "device=1"},
		{"boolean", "device=true"},
		{"wrong field type", "device=%7B%22delivery%22%3A%22file%22%7D"},
		{"semicolon value", "device=%7B%7D;x"},
		{"oversized", "device=" + url.QueryEscape(`{"x":"`+strings.Repeat("a", deviceQueryLimit)+`"}`)},
	} {
		t.Run(each.name, func(t *testing.T) {
			if device, ok := deviceQuery(each.raw); ok {
				t.Fatalf("deviceQuery(%q) = %+v, true; want omitted", each.raw, device)
			}
		})
	}
}

func TestPlayableHereAnswerShapeAndOmission(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	answers := server.playableAnswersOf(map[string]bool{"can": true, "cannot": false})
	if got := JSONOf(t, answers["can"]); asJSONOf(t, got) != `{"playable":true}` {
		t.Errorf("playable answer = %v, want only playable true", got)
	}
	if got := JSONOf(t, answers["cannot"]); asJSONOf(t, got) != `{"action":"choose-another","playable":false,"reason":"device-cannot-play"}` {
		t.Errorf("cannot-play answer = %v, want the published reason and action", got)
	}

	details := finding.Details{Film: &finding.Film{
		Entry: finding.Entry{ID: "film", Name: "Quiet Coast"},
		Versions: []collection.Version{
			{ID: "can", State: "read"},
			{ID: "cannot", State: "read"},
			{ID: "unknown", State: "waiting"},
		},
	}}
	answer := JSONOf(t, detailsAnswerWithPlayable(details, answers))
	versions, _ := answer["versions"].([]any)
	if len(versions) != 3 {
		t.Fatalf("getTitle answered %d versions, want 3", len(versions))
	}
	can := versions[0].(map[string]any)["playableHere"].(map[string]any)
	if len(can) != 1 || can["playable"] != true {
		t.Errorf("playable version = %v, want only playable true", can)
	}
	cannot := versions[1].(map[string]any)["playableHere"].(map[string]any)
	if cannot["playable"] != false || cannot["reason"] != "device-cannot-play" || cannot["action"] != "choose-another" {
		t.Errorf("cannot-play version = %v, want playable false with reason and action", cannot)
	}
	if _, present := versions[2].(map[string]any)["playableHere"]; present {
		t.Error("a version without an answer carried playableHere; omission must stay absent")
	}

	plain := JSONOf(t, detailsAnswer(details))
	for index, version := range plain["versions"].([]any) {
		if _, present := version.(map[string]any)["playableHere"]; present {
			t.Errorf("version %d carries playableHere without a device query", index)
		}
	}

	encoded, err := json.Marshal(detailsAnswerWithPlayable(details, answers))
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Kind     string `json:"kind"`
		Versions []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(encoded, &old); err != nil {
		t.Fatalf("an old client could not decode the added playableHere field: %v", err)
	}
	if len(old.Versions) != 3 || old.Versions[0].ID != "can" {
		t.Errorf("old client decoded %+v", old)
	}
}

func asJSONOf(t *testing.T, value map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
