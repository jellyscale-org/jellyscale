package contract

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/playback"
)

func TestContractPublishesDolbyVisionTransformationSchemas(t *testing.T) {
	server := readyServer(t)
	document := httptest.NewRecorder()
	server.ServeHTTP(document, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))

	var contract struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type  any    `json:"type"`
					Items any    `json:"items"`
					Desc  string `json:"description"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(document.Body.Bytes(), &contract); err != nil {
		t.Fatal(err)
	}

	video := contract.Components.Schemas["VideoCapability"]
	if _, ok := video.Properties["dolbyVisionTransformations"]; !ok || slices.Contains(video.Required, "dolbyVisionTransformations") {
		t.Errorf("VideoCapability missing optional dolbyVisionTransformations: %+v", video)
	}
	if _, ok := video.Properties["dolbyVisionProfiles"]; !ok {
		t.Errorf("VideoCapability missing dolbyVisionProfiles")
	}

	device := contract.Components.Schemas["DeviceStatement"]
	if _, ok := device.Properties["failedTransformations"]; !ok || slices.Contains(device.Required, "failedTransformations") {
		t.Errorf("DeviceStatement missing optional failedTransformations: %+v", device)
	}

	transform := contract.Components.Schemas["DolbyVisionTransformation"]
	for _, req := range []string{"from", "to", "containers"} {
		if !slices.Contains(transform.Required, req) {
			t.Errorf("DolbyVisionTransformation missing required %q: %+v", req, transform.Required)
		}
	}
	if _, ok := transform.Properties["enhancementLayers"]; !ok {
		t.Errorf("DolbyVisionTransformation missing enhancementLayers")
	}

	failed := contract.Components.Schemas["FailedTransformation"]
	for _, req := range []string{"versionId", "from", "to"} {
		if !slices.Contains(failed.Required, req) {
			t.Errorf("FailedTransformation missing required %q: %+v", req, failed.Required)
		}
	}
	if failed.Properties["reason"].Type != "string" || slices.Contains(failed.Required, "reason") {
		t.Errorf("FailedTransformation.reason = %+v, want optional string", failed.Properties["reason"])
	}

	delivered := contract.Components.Schemas["DeliveredPicture"]
	for _, field := range []string{"sourceProfile", "enhancementLayer", "deliveredProfile", "transform"} {
		if _, ok := delivered.Properties[field]; !ok || slices.Contains(delivered.Required, field) {
			t.Errorf("DeliveredPicture field %q should be present and optional", field)
		}
	}
	if !strings.Contains(delivered.Properties["rangePreservation"].Desc, "dynamic-metadata-preservation") {
		t.Errorf("DeliveredPicture.rangePreservation description missing dynamic-metadata-preservation")
	}
}

func TestParseDeviceStatementAcceptsAndValidatesDVTransformFields(t *testing.T) {
	captureLog(t, io.Discard)
	valid := `{
		"delivery": ["file", "hls"],
		"file": {"containers": ["mkv"], "choosesAudio": true},
		"video": [{
			"codec": "hevc", "profiles": ["main-10"], "maxLevel": 153,
			"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
			"ranges": ["hdr10", "dolby-vision"], "dolbyVisionProfiles": [5, 8],
			"dolbyVisionTransformations": [
				{"from": "7.6", "to": "8.1", "enhancementLayers": ["mel"], "containers": ["mkv"]},
				{"from": "7.6", "to": "hdr10", "containers": ["mkv"]}
			]
		}],
		"audio": [{"codec": "truehd", "maxChannels": 8}],
		"failedTransformations": [
			{"versionId": "ver-1", "from": "7.6", "to": "8.1", "reason": "fel-detected"},
			{"versionId": "ver-2", "from": "7.6", "to": "hdr10", "reason": null}
		]
	}`
	device, ok := parseDeviceStatement(json.RawMessage(valid))
	if !ok {
		t.Fatal("valid device statement with DV transformations was rejected")
	}
	if len(device.Video[0].DolbyVisionTransformations) != 2 {
		t.Fatalf("got %d transforms, want 2", len(device.Video[0].DolbyVisionTransformations))
	}
	if len(device.FailedTransformations) != 2 || device.FailedTransformations[0].Reason != "fel-detected" || device.FailedTransformations[1].Reason != "" {
		t.Fatalf("unexpected failedTransformations: %+v", device.FailedTransformations)
	}

	for _, bad := range []struct {
		name string
		raw  string
	}{
		{"non-string transform from", `{"delivery":["file"],"video":[{"codec":"hevc","profiles":["main-10"],"maxLevel":153,"maxWidth":3840,"maxHeight":2160,"maxFrameRate":60,"interlaced":false,"ranges":["hdr10"],"dolbyVisionTransformations":[{"from":7.6,"to":"hdr10","containers":["mkv"]}]}],"audio":[]}`},
		{"non-string failed reason", `{"delivery":["file"],"video":[],"audio":[],"failedTransformations":[{"versionId":"v","from":"7.6","to":"8.1","reason":5}]}`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if _, ok := parseDeviceStatement(json.RawMessage(bad.raw)); ok {
				t.Errorf("expected invalid-request rejection for %s", bad.name)
			}
		})
	}
}

func TestPlayAnswerAndRenditionEmitDVMetadata(t *testing.T) {
	started := playback.Started{
		ID: "playback", TitleID: "title", VersionID: "version", Delivery: "file", Extension: ".mkv", MimeType: "video/x-matroska",
		Picture: playback.PictureSent{
			Codec: "hevc", Width: 3840, Height: 2160, HDR: "dolby-vision", Shown: "dolby-vision",
			RangePreservation: "dynamic-metadata-preservation",
			SourceProfile:     "7.6", EnhancementLayer: "unknown", DeliveredProfile: "8.1", Transform: "7.6->8.1",
		},
		Sound: playback.SoundSent{Sent: "as-it-is"},
		Rendition: playback.Rendition{
			ID: "original", Delivery: "file",
			Picture: playback.RenditionPicture{
				Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160, HDR: "dolby-vision", Shown: "dolby-vision",
				RangePreservation: "dynamic-metadata-preservation",
				SourceProfile:     "7.6", EnhancementLayer: "unknown", DeliveredProfile: "8.1", Transform: "7.6->8.1",
			},
		},
	}
	encoded, err := json.Marshal(playAnswerOf(started, "v1", &playback.Service{}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		How struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"rangePreservation": "dynamic-metadata-preservation",
		"sourceProfile":     "7.6",
		"enhancementLayer":  "unknown",
		"deliveredProfile":  "8.1",
		"transform":         "7.6->8.1",
	} {
		if got.How.Picture[k] != want {
			t.Errorf("how.picture.%s = %v, want %q", k, got.How.Picture[k], want)
		}
	}

	rendBytes, err := json.Marshal(renditionOf(started.Rendition))
	if err != nil {
		t.Fatal(err)
	}
	var rendGot struct {
		Picture map[string]any `json:"picture"`
	}
	if err := json.Unmarshal(rendBytes, &rendGot); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"rangePreservation": "dynamic-metadata-preservation",
		"sourceProfile":     "7.6",
		"enhancementLayer":  "unknown",
		"deliveredProfile":  "8.1",
		"transform":         "7.6->8.1",
	} {
		if rendGot.Picture[k] != want {
			t.Errorf("rendition.picture.%s = %v, want %q", k, rendGot.Picture[k], want)
		}
	}
}
