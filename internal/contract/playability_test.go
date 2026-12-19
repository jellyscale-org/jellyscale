package contract

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/playback"
)

const testTitleID = "7d2a4f10-5c3e-4b9a-8f61-0e2d3c4b5a69"

// The playability answer is an additive POST operation: getTitle and Version
// stay unchanged, and no new reason or action is published.
func TestPlayabilityIsAdditiveInTheContract(t *testing.T) {
	joined, err := join(fragments)
	if err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	if fields := joined.optionalFields["getTitle"]; len(fields) != 0 {
		t.Fatalf("identity's optional fields for getTitle = %v, want none", fields)
	}

	data, err := fs.ReadFile(fragments, "v1/finding.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths map[string]map[string]struct {
			OperationID    string   `json:"operationId"`
			WhoMayCall     string   `json:"x-who-may-call"`
			OptionalFields []string `json:"x-optional-fields"`
			Description    string   `json:"description"`
			Parameters     []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
				Schema   struct {
					Type string `json:"type"`
				} `json:"schema"`
			} `json:"parameters"`
			RequestBody struct {
				Required bool `json:"required"`
				Content  map[string]struct {
					Schema struct {
						Ref string `json:"$ref"`
					} `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
			Refusals  []string `json:"x-refusals"`
			Responses map[string]struct {
				Content map[string]struct {
					Schema struct {
						Ref string `json:"$ref"`
					} `json:"schema"`
				} `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Description string `json:"description"`
					Ref         string `json:"$ref"`
					Const       any    `json:"const"`
					Items       struct {
						Ref string `json:"$ref"`
					} `json:"items"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}

	getTitle := document.Paths["/api/{version}/titles/{titleId}"]["get"]
	if getTitle.OperationID != "getTitle" {
		t.Fatalf("GET /api/{version}/titles/{titleId} is %q, want getTitle", getTitle.OperationID)
	}
	for _, parameter := range getTitle.Parameters {
		if parameter.Name == "device" || parameter.In == "query" {
			t.Errorf("getTitle publishes parameter %+v; getTitle takes no query", parameter)
		}
	}
	if len(getTitle.OptionalFields) != 0 {
		t.Errorf("getTitle publishes optional fields %v, want none", getTitle.OptionalFields)
	}

	version, ok := document.Components.Schemas["Version"]
	if !ok {
		t.Fatal("finding fragment has no Version schema")
	}
	wantVersionRequired := []string{"id", "state", "lengthMs", "picture", "tracks", "chapters"}
	if !slices.Equal(version.Required, wantVersionRequired) {
		t.Errorf("Version required = %v, want unchanged %v", version.Required, wantVersionRequired)
	}
	if _, present := version.Properties["playableHere"]; present {
		t.Error("Version carries playableHere; playability is its own operation")
	}

	playability := document.Paths["/api/{version}/titles/{titleId}/playability"]["post"]
	if playability.OperationID != "getTitlePlayability" || playability.WhoMayCall != "signed-in-device" {
		t.Errorf("playability operation = %+v, want getTitlePlayability for signed-in-device", playability)
	}
	if len(playability.Parameters) != 2 || playability.Parameters[0].Name != "version" || playability.Parameters[1].Name != "titleId" ||
		!playability.Parameters[0].Required || !playability.Parameters[1].Required {
		t.Errorf("playability parameters = %+v, want required version and titleId path parameters", playability.Parameters)
	}
	if !playability.RequestBody.Required || playability.RequestBody.Content["application/json"].Schema.Ref != "#/components/schemas/PlayabilityRequest" {
		t.Errorf("playability requestBody = %+v, want required PlayabilityRequest", playability.RequestBody)
	}
	if playability.Responses["200"].Content["application/json"].Schema.Ref != "#/components/schemas/PlayabilityAnswer" {
		t.Errorf("playability 200 response = %+v, want PlayabilityAnswer", playability.Responses["200"])
	}
	for _, reason := range []string{"invalid-request", "title-not-found", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served", "unavailable", "failed"} {
		if !slices.Contains(playability.Refusals, reason) {
			t.Errorf("playability refusals = %v, want %s", playability.Refusals, reason)
		}
	}
	for _, phrase := range []string{"65,536 bytes", "getTitle does not take a device query", "device-cannot-play"} {
		if !strings.Contains(playability.Description, phrase) {
			t.Errorf("playability description does not state %q", phrase)
		}
	}

	request, ok := document.Components.Schemas["PlayabilityRequest"]
	if !ok || !slices.Equal(request.Required, []string{"device"}) ||
		request.Properties["device"].Ref != "#/components/schemas/DeviceStatement" {
		t.Errorf("PlayabilityRequest = %+v, want required device DeviceStatement", request)
	}
	answer, ok := document.Components.Schemas["PlayabilityAnswer"]
	if !ok || !slices.Equal(answer.Required, []string{"versions"}) ||
		answer.Properties["versions"].Items.Ref != "#/components/schemas/PlayableVersion" {
		t.Errorf("PlayabilityAnswer = %+v, want required versions of PlayableVersion", answer)
	}
	playableVersion, ok := document.Components.Schemas["PlayableVersion"]
	if !ok || !slices.Equal(playableVersion.Required, []string{"id", "playableHere"}) ||
		playableVersion.Properties["playableHere"].Ref != "#/components/schemas/PlayableHere" {
		t.Errorf("PlayableVersion = %+v, want required id and playableHere", playableVersion)
	}
	playableHere, ok := document.Components.Schemas["PlayableHere"]
	if !ok || !slices.Equal(playableHere.Required, []string{"playable"}) {
		t.Fatalf("PlayableHere = %+v, want required playable", playableHere)
	}
	reason := playableHere.Properties["reason"]
	action := playableHere.Properties["action"]
	if reason.Const != "device-cannot-play" || action.Const != "choose-another" {
		t.Errorf("PlayableHere reason/action = %v/%v, want existing device-cannot-play/choose-another", reason.Const, action.Const)
	}
	if !strings.Contains(reason.Description, "when playable is false") ||
		!strings.Contains(action.Description, "when playable is false") {
		t.Errorf("PlayableHere.reason/action do not say they are given only for cannot-play: %q / %q", reason.Description, action.Description)
	}

	playbackData, err := fs.ReadFile(fragments, "v1/playback.json")
	if err != nil {
		t.Fatal(err)
	}
	var playback struct {
		Reasons map[string]struct {
			Action string `json:"action"`
		} `json:"x-reasons"`
	}
	if err := json.Unmarshal(playbackData, &playback); err != nil {
		t.Fatal(err)
	}
	if got := playback.Reasons["device-cannot-play"].Action; got != "choose-another" {
		t.Errorf("published device-cannot-play action = %q, want choose-another", got)
	}
	var raw map[string]any
	if err := json.Unmarshal(playbackData, &raw); err != nil {
		t.Fatal(err)
	}
	components := raw["components"].(map[string]any)["schemas"].(map[string]any)
	if _, present := components["DeviceStatement"]; !present {
		t.Error("playback fragment has no DeviceStatement schema")
	}

	identityServer, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	identityServer.Ready()
	recorder := httptest.NewRecorder()
	identityServer.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("identity: status %d, body %q", recorder.Code, recorder.Body.String())
	}
	var identity struct {
		Versions []struct {
			Operations     []string            `json:"operations"`
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &identity); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(identity.Versions[0].Operations, "getTitlePlayability") {
		t.Errorf("identity operations = %v, want getTitlePlayability", identity.Versions[0].Operations)
	}
	if fields := identity.Versions[0].OptionalFields["getTitle"]; len(fields) != 0 {
		t.Errorf("identity optionalFields getTitle = %v, want none", fields)
	}
}

// A realistic browser statement is accepted in the JSON body, and anything
// past the 64 KiB limit is refused as invalid-request.
func TestPlayabilityBodyAcceptsRealisticStatementsAndRefusesTheRest(t *testing.T) {
	captureLog(t, io.Discard)
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}

	cannotPlay := make([]map[string]any, 0, 80)
	for index := range 80 {
		cannotPlay = append(cannotPlay, map[string]any{
			"versionId": fmt.Sprintf("00000000-0000-4000-8000-%012d", index),
			"trackId":   nil,
		})
	}
	realistic := map[string]any{
		"device": map[string]any{
			"delivery": []string{"file", "hls"},
			"file":     map[string]any{"containers": []string{"mp4", "mkv", "mov"}, "choosesAudio": true, "subtitles": []string{"subrip", "ass"}},
			"video": []map[string]any{
				{"codec": "h264", "profiles": []string{"high"}, "maxLevel": 52, "maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "ranges": []string{"sdr"}},
				{"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "ranges": []string{"hdr10"}},
			},
			"audio":      []map[string]any{{"codec": "aac", "maxChannels": 8}, {"codec": "opus", "maxChannels": 8}},
			"cannotPlay": cannotPlay,
		},
	}
	encoded, err := json.Marshal(realistic)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) < 4096 {
		t.Fatalf("the realistic body is %d bytes; the check needs a body larger than a query could carry", len(encoded))
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/titles/"+testTitleID+"/playability", strings.NewReader(string(encoded)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0")
	recorder := httptest.NewRecorder()
	device, ok := server.playabilityDevice(recorder, request)
	if !ok || len(device.CannotPlay) != 80 || len(device.File.Containers) != 3 || !device.MisplacesMP4EmptyEdits {
		t.Fatalf("realistic body = %+v, %v (status %d, body %s); want 80 cannotPlay entries and Firefox flag", device, ok, recorder.Code, recorder.Body)
	}

	badBodies := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"malformed", `{"device":`},
		{"missing device", `{}`},
		{"null device", `{"device":null}`},
		{"array device", `{"device":[]}`},
		{"string device", `{"device":"file"}`},
		{"wrong field type", `{"device":{"delivery":"file"}}`},
		{"oversized", `{"device":{"delivery":["file"]},"pad":"` + strings.Repeat("a", playRequestLimit) + `"}`},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/v1/titles/"+testTitleID+"/playability", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			if _, ok := server.playabilityDevice(recorder, request); ok {
				t.Fatalf("body %q was accepted; want 400 invalid-request", tc.body)
			}
			assertRefusal(t, recorder, http.StatusBadRequest, "invalid-request", "update-app")
		})
	}
}

// The operation refuses an unsigned request, is never offered to GET, and
// carries the shared no-store and Vary headers before and after startup.
func TestGetTitlePlayabilityRefusesUnsignedAndNeverAnswersGet(t *testing.T) {
	captureLog(t, io.Discard)
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/titles/" + testTitleID + "/playability"
	post := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"device":{"delivery":["file"]}}`))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		return recorder
	}

	before := post()
	assertRefusal(t, before, http.StatusServiceUnavailable, "unavailable", "retry")
	assertNoStoreAndVary(t, before)

	server.Ready()
	unsigned := post()
	assertRefusal(t, unsigned, http.StatusUnauthorized, "not-signed-in", "sign-in")
	assertNoStoreAndVary(t, unsigned)

	getPath := httptest.NewRecorder()
	server.ServeHTTP(getPath, httptest.NewRequest(http.MethodGet, path, nil))
	assertRefusal(t, getPath, http.StatusNotFound, "not-offered", "ask-operator")

	// getTitle still takes no device query and keeps its own route.
	getTitle := httptest.NewRecorder()
	server.ServeHTTP(getTitle, httptest.NewRequest(http.MethodGet, "/api/v1/titles/"+testTitleID+"?device=%7B%7D", nil))
	assertRefusal(t, getTitle, http.StatusUnauthorized, "not-signed-in", "sign-in")
}

// The answer names each known version in getTitle's order and omits unknown
// versions; an empty answer is an empty list, never null.
func TestPlayabilityAnswerShapeAndOmission(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	versions := []collection.Version{
		{ID: "can", State: "read"},
		{ID: "cannot", State: "read"},
		{ID: "unknown", State: "waiting"},
		{ID: "missing-copy", State: "read"},
	}
	result := server.playabilityAnswerOf(versions, map[string]playback.Playable{
		"can": {Playable: true, Renditions: []playback.Rendition{{
			ID: "original", Delivery: "file",
			Picture: playback.RenditionPicture{Sent: "as-it-is", Codec: "h264", Width: 320, Height: 180, HDR: "sdr", Shown: "sdr", RangePreservation: "full-preservation"},
		}}},
		"cannot": {Playable: false},
	})
	if got := asJSONOf(t, JSONOf(t, result)); got != `{"versions":[{"id":"can","playableHere":{"playable":true,"renditions":[{"delivery":"file","id":"original","picture":{"codec":"h264","hdr":"sdr","height":180,"rangePreservation":"full-preservation","sent":"as-it-is","shown":"sdr","width":320}}]}},{"id":"cannot","playableHere":{"action":"choose-another","playable":false,"reason":"device-cannot-play"}}]}` {
		t.Errorf("answer = %s, want can with its rendition then cannot, unknown versions omitted", got)
	}
	empty := server.playabilityAnswerOf(versions, map[string]playback.Playable{})
	if got := asJSONOf(t, JSONOf(t, empty)); got != `{"versions":[]}` {
		t.Errorf("empty answer = %s, want an empty versions list", got)
	}
}

func assertRefusal(t *testing.T, recorder *httptest.ResponseRecorder, status int, reason, action string) {
	t.Helper()
	var got struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil || recorder.Code != status ||
		got.Service != "jellyscale" || got.Reason != reason || got.Action != action {
		t.Errorf("refusal = %d %s, want %d %s/%s", recorder.Code, recorder.Body.String(), status, reason, action)
	}
}

func assertNoStoreAndVary(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if got := recorder.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	vary := strings.ToLower(strings.Join(recorder.Header().Values("Vary"), ", "))
	for _, want := range []string{"authorization", "cookie", "jellyscale-page-key"} {
		if !strings.Contains(vary, want) {
			t.Errorf("Vary = %q, want %q", recorder.Header().Values("Vary"), want)
		}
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
