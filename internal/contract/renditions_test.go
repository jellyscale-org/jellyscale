package contract

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/playback"
)

// The Play answer carries renditionId matching the delivered rendition, and
// rangePreservation is always present on how.picture (even when empty on the
// internal struct, never omitted by the contract wire shape).
func TestPlayAnswerCarriesRenditionID(t *testing.T) {
	started := playback.Started{
		ID: "playback", TitleID: "title", VersionID: "version", Delivery: "hls",
		Picture: playback.PictureSent{Codec: "h264", Width: 1280, Height: 720, HDR: "hdr10", Shown: "sdr",
			RangePreservation: "range-conversion",
			FilmCodec:         "hevc", FilmWidth: 3840, FilmHeight: 2160},
		Rendition: playback.Rendition{ID: "re-encoded-1280x720", Delivery: "hls",
			Picture: playback.RenditionPicture{Sent: "re-encoded", Codec: "h264", Width: 1280, Height: 720,
				HDR: "hdr10", Shown: "sdr", RangePreservation: "range-conversion",
				FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160}},
	}
	encoded, err := json.Marshal(playAnswerOf(started, "v1", &playback.Service{}))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		RenditionID string `json:"renditionId"`
		Rendition   any    `json:"rendition"`
		How         struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got.RenditionID != "re-encoded-1280x720" {
		t.Errorf("Play answer renditionId = %q, want re-encoded-1280x720", got.RenditionID)
	}
	if got.Rendition != nil {
		t.Errorf("Play answer unexpectedly carries rendition object: %+v", got.Rendition)
	}
	if got.How.Picture["rangePreservation"] != "range-conversion" {
		t.Errorf("how.picture.rangePreservation = %v, want range-conversion", got.How.Picture["rangePreservation"])
	}
}

// rangePreservation is always emitted as a JSON key on how.picture.
func TestPlayAnswerAlwaysEmitsRangePreservation(t *testing.T) {
	for _, test := range []struct{ name, kept string }{
		{"a base layer kept", "base-layer-preservation"},
		{"empty string still present", ""},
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
			}
			if err := json.Unmarshal(encoded, &got); err != nil {
				t.Fatal(err)
			}
			value, present := got.How.Picture["rangePreservation"]
			if !present {
				t.Errorf("how.picture omitted rangePreservation")
			}
			if value != test.kept {
				t.Errorf("how.picture.rangePreservation = %v, want %q", value, test.kept)
			}
		})
	}
}
