package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/playback"
)

// Renditions are an additive v1 surface: getTitlePlayability lists them inside
// playableHere, startPlayback takes renditionId as an optional field, the Play
// answer confirms rendition, and rendition-unavailable is a published refusal.
func TestRenditionsAreAdditiveInTheContract(t *testing.T) {
	joined, err := join(fragments)
	if err != nil {
		t.Fatalf("the published fragments do not join: %v", err)
	}
	if fields := joined.optionalFields["startPlayback"]; !slices.Contains(fields, "renditionId") {
		t.Errorf("identity's optional fields for startPlayback = %v, want renditionId", fields)
	}

	server := readyServer(t)
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	var document struct {
		Reasons map[string]struct {
			Status int    `json:"status"`
			Action string `json:"action"`
			Owner  string `json:"owner"`
		} `json:"x-reasons"`
		Paths map[string]map[string]struct {
			OperationID    string   `json:"operationId"`
			OptionalFields []string `json:"x-optional-fields"`
			Refusals       []string `json:"x-refusals"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
				OneOf    []struct {
					Required []string `json:"required"`
					Not      struct {
						Required []string `json:"required"`
					} `json:"not"`
				} `json:"oneOf"`
				Properties map[string]struct {
					Ref         string `json:"$ref"`
					Type        any    `json:"type"`
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	reason, ok := document.Reasons["rendition-unavailable"]
	if !ok || reason.Status != http.StatusUnprocessableEntity || reason.Action != "choose-another" || reason.Owner != "Playback" {
		t.Errorf("rendition-unavailable = %+v, want 422 choose-another owned by Playback", reason)
	}
	start := document.Paths["/api/{version}/playbacks"]["post"]
	if start.OperationID != "startPlayback" || !slices.Contains(start.OptionalFields, "renditionId") ||
		!slices.Contains(start.Refusals, "rendition-unavailable") {
		t.Errorf("startPlayback = %+v, want optional renditionId and rendition-unavailable refusal", start)
	}

	request := document.Components.Schemas["PlayRequest"]
	if field, present := request.Properties["renditionId"]; !present || field.Type != "string" {
		t.Errorf("PlayRequest renditionId = %+v (present %v), want an optional string", field, present)
	}
	playbackSchema := document.Components.Schemas["Playback"]
	if rendition, present := playbackSchema.Properties["rendition"]; !present || rendition.Ref != "#/components/schemas/Rendition" {
		t.Errorf("Playback rendition = %+v (present %v), want $ref Rendition", rendition, present)
	}
	if slices.Contains(playbackSchema.Required, "rendition") {
		t.Error("Playback requires rendition, which breaks rolling upgrades with an older replica")
	}
	renditionSchema, ok := document.Components.Schemas["Rendition"]
	if !ok || !slices.Equal(renditionSchema.Required, []string{"id", "delivery", "picture"}) {
		t.Fatalf("Rendition = %+v, want required id, delivery and picture", renditionSchema)
	}
	pictureSchema, ok := document.Components.Schemas["RenditionPicture"]
	if !ok || !slices.Equal(pictureSchema.Required, []string{"sent", "codec", "width", "height", "hdr", "shown"}) {
		t.Fatalf("RenditionPicture = %+v, want required sent, codec, width, height, hdr, shown", pictureSchema)
	}
	playableHere := document.Components.Schemas["PlayableHere"]
	if renditions, present := playableHere.Properties["renditions"]; !present || renditions.Type != "array" {
		t.Errorf("PlayableHere renditions = %+v (present %v), want an array", renditions, present)
	}
	if strings.Contains(playableHere.Properties["renditions"].Description, "Present when playable is true") {
		t.Error("PlayableHere.renditions claims unconditional presence, contradicting rolling upgrades")
	}
	if !strings.Contains(playableHere.Properties["renditions"].Description, "rolling upgrade") {
		t.Error("PlayableHere.renditions does not state the rolling-upgrade omission")
	}
	if len(playableHere.OneOf) != 2 || !slices.Contains(playableHere.OneOf[1].Not.Required, "renditions") {
		t.Errorf("PlayableHere cannot-play branch does not forbid renditions: %+v", playableHere.OneOf)
	}
	delivery := document.Components.Schemas["Rendition"].Properties["delivery"]
	if !strings.Contains(delivery.Description, "Open:") {
		t.Errorf("Rendition.delivery does not state open-value handling: %q", delivery.Description)
	}
	hdr := document.Components.Schemas["RenditionPicture"].Properties["hdr"]
	if !strings.Contains(hdr.Description, "Open:") {
		t.Errorf("RenditionPicture.hdr does not state open-value handling: %q", hdr.Description)
	}

	identity := httptest.NewRecorder()
	server.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/api", nil))
	var published struct {
		Versions []struct {
			OptionalFields map[string][]string `json:"optionalFields"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(identity.Body.Bytes(), &published); err != nil {
		t.Fatal(err)
	}
	if fields := published.Versions[0].OptionalFields["startPlayback"]; !slices.Contains(fields, "renditionId") {
		t.Errorf("identity startPlayback optionalFields = %v, want renditionId", fields)
	}
	renditionID, present := request.Properties["renditionId"]
	if !present || renditionID.Type != "string" {
		t.Errorf("PlayRequest renditionId = %+v, want a string", renditionID)
	}
	if _, present := document.Components.Schemas["Playback"].Properties["rendition"]; !present {
		t.Error("Playback does not publish rendition")
	}
}

// The Play answer carries the delivered rendition as a separate additive
// object with the same exact picture facts as how.picture.
func TestPlayAnswerCarriesDeliveredRendition(t *testing.T) {
	started := playback.Started{
		ID: "playback", TitleID: "title", VersionID: "version", Delivery: "hls",
		Picture: playback.PictureSent{Codec: "h264", Width: 1280, Height: 720, HDR: "hdr10", Shown: "sdr",
			FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160},
		Rendition: playback.Rendition{ID: "re-encoded-1280x720", Delivery: "hls",
			Picture: playback.RenditionPicture{Sent: "re-encoded", Codec: "h264", Width: 1280, Height: 720,
				HDR: "hdr10", Shown: "sdr", FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160}},
	}
	answer := playAnswerOf(started, "v1", &playback.Service{})
	encoded, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Rendition struct {
			ID       string `json:"id"`
			Delivery string `json:"delivery"`
			Picture  struct {
				Sent   string `json:"sent"`
				Codec  string `json:"codec"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
				HDR    string `json:"hdr"`
				Shown  string `json:"shown"`
			} `json:"picture"`
		} `json:"rendition"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got.Rendition.ID != "re-encoded-1280x720" || got.Rendition.Delivery != "hls" ||
		got.Rendition.Picture.Sent != "re-encoded" || got.Rendition.Picture.Width != 1280 ||
		got.Rendition.Picture.Height != 720 || got.Rendition.Picture.Shown != "sdr" {
		t.Errorf("Play answer rendition = %+v, want re-encoded-1280x720 h264 sdr", got.Rendition)
	}
}

// The Play answer says what the delivery kept of the film's range in how.picture
// and in the delivered rendition's picture alike. A delivery that says nothing
// leaves the key out, which a client reads as unknown and never as a kept range.
func TestPlayAnswerCarriesWhatTheDeliveryKeptOfTheRange(t *testing.T) {
	for _, test := range []struct{ name, kept string }{
		{"a base layer kept", "base-layer-preservation"},
		{"nothing said", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := playback.Started{
				ID: "playback", TitleID: "title", VersionID: "version", Delivery: "hls",
				Picture: playback.PictureSent{Codec: "hevc", Width: 3840, Height: 2160, HDR: "hdr10", Shown: "hdr10",
					RangePreservation: test.kept},
				Rendition: playback.Rendition{ID: "original", Delivery: "hls",
					Picture: playback.RenditionPicture{Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
						HDR: "hdr10", Shown: "hdr10", RangePreservation: test.kept}},
			}
			encoded, err := json.Marshal(playAnswerOf(started, "v1", &playback.Service{}))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				How struct {
					Picture map[string]any `json:"picture"`
				} `json:"how"`
				Rendition struct {
					Picture map[string]any `json:"picture"`
				} `json:"rendition"`
			}
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}
			for where, picture := range map[string]map[string]any{"how.picture": got.How.Picture, "rendition.picture": got.Rendition.Picture} {
				value, present := picture["rangePreservation"]
				switch {
				case test.kept == "" && present:
					t.Errorf("%s says rangePreservation %v for a delivery that said nothing, want the key left out", where, value)
				case test.kept != "" && value != test.kept:
					t.Errorf("%s rangePreservation = %v (present %v), want %q", where, value, present, test.kept)
				}
			}
		})
	}
}

// What the delivery kept of the film's range is additive and open in the
// published contract, on how.picture and on every rendition's picture: an
// optional string whose values the description names, so an older replica's
// answer without it, or a value a newer one adds, is read as unknown.
func TestTheContractPublishesWhatTheDeliveryKeptOfTheRangeAsAnOpenFact(t *testing.T) {
	answer := httptest.NewRecorder()
	readyServer(t).ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	type picture struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	var document struct {
		Components struct {
			Schemas struct {
				How struct {
					Properties struct {
						Picture picture `json:"picture"`
					} `json:"properties"`
				} `json:"How"`
				RenditionPicture picture `json:"RenditionPicture"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	for where, schema := range map[string]picture{
		"How.picture":      document.Components.Schemas.How.Properties.Picture,
		"RenditionPicture": document.Components.Schemas.RenditionPicture,
	} {
		kept, present := schema.Properties["rangePreservation"]
		if !present || kept.Type != "string" {
			t.Errorf("%s rangePreservation = %+v (present %v), want a string", where, kept, present)
		}
		if slices.Contains(schema.Required, "rangePreservation") {
			t.Errorf("%s requires rangePreservation, which breaks rolling upgrades with an older replica", where)
		}
		for _, value := range []string{"full-preservation", "base-layer-preservation", "range-conversion", "unknown"} {
			if !strings.Contains(kept.Description, value) {
				t.Errorf("%s rangePreservation does not name %q: %q", where, value, kept.Description)
			}
		}
		if !strings.Contains(kept.Description, "Open:") {
			t.Errorf("%s rangePreservation does not state open-value handling: %q", where, kept.Description)
		}
	}
}
