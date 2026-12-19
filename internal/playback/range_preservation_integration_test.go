//go:build integration

package playback_test

import (
	"os"
	"testing"

	"jellyscale/internal/testenv"
)

// labelled is a 2 s HEVC film with the labels a server reads its range from.
func labelled(t *testing.T, film testenv.HDRFilm) []byte {
	t.Helper()
	film.Seconds = 2
	out := t.TempDir() + "/film.mp4"
	if err := testenv.MakeHDRFilm(out, film); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// hevcPlayer plays HEVC in the ranges and Dolby Vision profiles it lists, from an
// MP4 file or over HLS as delivery says, beside a phone's H.264, whose SDR is
// what a film it cannot show is re-encoded to.
func hevcPlayer(delivery, ranges []string, profiles []int) map[string]any {
	return with(with(mp4Browser(), "delivery", delivery), "video", append(phone()["video"].([]map[string]any), map[string]any{
		"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160,
		"maxFrameRate": 60, "interlaced": false, "ranges": ranges, "dolbyVisionProfiles": profiles}))
}

// A delivery says what it kept of the film's own range, apart from whether the
// picture was re-encoded and from what the screen shows: a file or HLS copy that
// a screen shows as the base layer of HDR10+ or Dolby Vision 8 keeps that layer
// and nothing above it, a re-encode that tone maps HDR to SDR converts the range,
// and an SDR picture is still the film's own range when it is re-encoded. The
// playability's rendition for the same choice says the same as Play.
func TestADeliveryTellsWhatItKeptOfTheFilmsRange(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Plain Tide (2004).mp4":      labelled(t, testenv.HDRFilm{Base: "pq"}),
		"Plus Tide (2004).mp4":       labelled(t, testenv.HDRFilm{Base: "pq", HDR10Plus: true}),
		"Eight One Tide (2004).mp4":  labelled(t, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1}),
		"Eight Two Tide (2004).mp4":  labelled(t, testenv.HDRFilm{Base: "sdr", DVProfile: 8, DVCompat: 2}),
		"Eight Four Tide (2004).mp4": labelled(t, testenv.HDRFilm{Base: "hlg", DVProfile: 8, DVCompat: 4}),
		"Clear Tide (2004).mp4":      labelled(t, testenv.HDRFilm{Base: "sdr"}),
	})
	const (
		asIs       = "as-it-is"
		reEncoded  = "re-encoded"
		full       = "full-preservation"
		baseLayer  = "base-layer-preservation"
		conversion = "range-conversion"
	)
	fileOrHLS, none := []string{"file", "hls"}, []int{}
	hdr10 := hevcPlayer(fileOrHLS, []string{"hdr10"}, none)
	hdr10Plus := hevcPlayer(fileOrHLS, []string{"hdr10", "hdr10-plus"}, none)
	dolbyVision8 := hevcPlayer(fileOrHLS, []string{"hdr10", "dolby-vision"}, []int{8})
	sdr := hevcPlayer(fileOrHLS, []string{"sdr"}, none)
	hlg := hevcPlayer(fileOrHLS, []string{"hlg"}, none)
	overHLS := func(device map[string]any) map[string]any { return with(device, "delivery", []string{"hls"}) }
	h264Only := mp4Browser() // Shows no HEVC: a film of it is re-encoded.

	for _, test := range []struct {
		name, film                         string
		device                             map[string]any
		delivery, sent, hdr, shown, wanted string
	}{
		{"HDR10 shown as HDR10", "Plain Tide", hdr10, "file", asIs, "hdr10", "hdr10", full},
		{"HDR10 shown as HDR10 over HLS", "Plain Tide", overHLS(hdr10), "hls", asIs, "hdr10", "hdr10", full},
		{"HDR10+ shown as HDR10+", "Plus Tide", hdr10Plus, "file", asIs, "hdr10-plus", "hdr10-plus", full},
		{"HDR10+ shown as HDR10", "Plus Tide", hdr10, "file", asIs, "hdr10-plus", "hdr10", baseLayer},
		{"HDR10+ shown as HDR10 over HLS", "Plus Tide", overHLS(hdr10), "hls", asIs, "hdr10-plus", "hdr10", baseLayer},
		{"Dolby Vision 8.1 shown as Dolby Vision", "Eight One Tide", dolbyVision8, "file", asIs, "dolby-vision", "dolby-vision", full},
		{"Dolby Vision 8.1 shown as HDR10", "Eight One Tide", hdr10, "file", asIs, "dolby-vision", "hdr10", baseLayer},
		{"Dolby Vision 8.1 shown as HDR10 over HLS", "Eight One Tide", overHLS(hdr10), "hls", asIs, "dolby-vision", "hdr10", baseLayer},
		{"Dolby Vision 8.2 shown as SDR", "Eight Two Tide", sdr, "file", asIs, "dolby-vision", "sdr", baseLayer},
		{"Dolby Vision 8.2 shown as SDR over HLS", "Eight Two Tide", overHLS(sdr), "hls", asIs, "dolby-vision", "sdr", baseLayer},
		{"Dolby Vision 8.4 shown as HLG", "Eight Four Tide", hlg, "file", asIs, "dolby-vision", "hlg", baseLayer},
		{"Dolby Vision 8.4 shown as HLG over HLS", "Eight Four Tide", overHLS(hlg), "hls", asIs, "dolby-vision", "hlg", baseLayer},

		{"HDR10 tone mapped to SDR", "Plain Tide", h264Only, "hls", reEncoded, "hdr10", "sdr", conversion},
		{"HDR10+ tone mapped to SDR", "Plus Tide", h264Only, "hls", reEncoded, "hdr10-plus", "sdr", conversion},
		{"Dolby Vision 8.1 tone mapped to SDR", "Eight One Tide", h264Only, "hls", reEncoded, "dolby-vision", "sdr", conversion},
		{"Dolby Vision 8.4 tone mapped to SDR", "Eight Four Tide", h264Only, "hls", reEncoded, "dolby-vision", "sdr", conversion},
		// Its base layer is already SDR: nothing is mapped, and only that layer is left.
		{"Dolby Vision 8.2 re-encoded from its SDR base layer", "Eight Two Tide", h264Only, "hls", reEncoded, "dolby-vision", "sdr", baseLayer},
		{"SDR re-encoded", "Clear Tide", h264Only, "hls", reEncoded, "sdr", "sdr", full},
	} {
		t.Run(test.name, func(t *testing.T) {
			titleID := deploy.filmID(test.film)
			got := deploy.pick(map[string]any{"titleId": titleID, "device": test.device})
			if got.Delivery != test.delivery {
				t.Errorf("sent as %q, want %q", got.Delivery, test.delivery)
			}
			for field, want := range map[string]string{"sent": test.sent, "hdr": test.hdr, "shown": test.shown, "rangePreservation": test.wanted} {
				if got.How.Picture[field] != want {
					t.Errorf("how.picture.%s is %v, want %q", field, got.How.Picture[field], want)
				}
			}
			rendition, _ := got.Rendition["picture"].(map[string]any)
			if rendition["rangePreservation"] != test.wanted {
				t.Errorf("rendition.picture.rangePreservation is %v, want %q", rendition["rangePreservation"], test.wanted)
			}

			// What the title lists for the device: the rendition Play chose is the first, and
			// a re-encode's fact holds for each size it lists.
			offered := playableRenditionMaps(t, deploy.playability(titleID, test.device).entry(t, got.VersionID))
			if len(offered) == 0 {
				t.Fatal("the title lists no rendition for the device")
			}
			same(t, "the rendition Play confirms", got.Rendition, asJSON(t, offered[0]))
			if test.sent != reEncoded {
				return
			}
			for _, each := range offered {
				if kept := each["picture"].(map[string]any)["rangePreservation"]; kept != test.wanted {
					t.Errorf("the title lists %v, want every re-encode to say %q", each, test.wanted)
				}
			}
		})
	}
}
