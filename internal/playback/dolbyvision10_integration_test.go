//go:build integration

package playback_test

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

// dv10Film is a 2 s AV1 film in 10-bit PQ that claims Dolby Vision profile 10
// with the compatibility id: only the label a server reads, with no RPUs.
func dv10Film(t *testing.T, compat int) []byte {
	t.Helper()
	out := t.TempDir() + "/dv10.mp4"
	if err := testenv.MakeHDRFilm(out, testenv.HDRFilm{Base: "av1", DVProfile: 10, DVCompat: compat, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// av1Player plays AV1 Main and the MP4 file, and lists the ranges and Dolby
// Vision profiles of its AV1; takes an H.264 High SDR re-encode over HLS when
// reencode is true.
func av1Player(delivery, ranges []string, profiles []int, reencode bool) map[string]any {
	video := []map[string]any{{
		"codec": "av1", "profiles": []string{"main"}, "maxLevel": 31,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
		"ranges": ranges, "dolbyVisionProfiles": profiles,
	}}
	if reencode {
		video = append(video, map[string]any{
			"codec": "h264", "profiles": []string{"high"}, "maxLevel": 52,
			"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
			"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
		})
	}
	return map[string]any{
		"delivery": delivery,
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"video":    video,
		"audio":    []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
}

// A Dolby Vision profile 10 film is sent as it is, as the file when the device
// plays it and else as an HLS copy named as Dolby Vision in its playlist, to a
// device that lists profile 10, shown as Dolby Vision, and to one that lists the
// range of its base layer (HDR10 for 10.1, with or without profile 8), shown as
// that range. A device that lists another range gets the SDR re-encode where it
// takes one, and is refused where it takes none. A profile 10 film with no base
// layer is never re-encoded, and has no HLS copy to name: only a device that
// lists profile 10 and plays the file is sent it.
func TestADolbyVisionProfile10FilmIsSentAsItIsToADeviceThatListsProfile10OrTheRangeOfItsBaseLayer(t *testing.T) {
	// Eight CPUs with a ceiling of four: the worker starts at its ceiling, above the 3.2 a re-encode of the film costs.
	deploy := started(t, map[string][]byte{
		"Deep Tide (2004).mp4": dv10Film(t, 1),
		"Dim Tide (2004).mp4":  dv10Film(t, 0),
	}, withOptions(rigOptions{maxProcs: 8, workerCores: 4}))
	hls, fileAndHLS := []string{"hls"}, []string{"file", "hls"}
	hdr10, hlg, sdr := []string{"sdr", "hdr10"}, []string{"sdr", "hlg"}, []string{"sdr"}
	withDolbyVision := []string{"sdr", "hdr10", "dolby-vision"}
	const (
		reencoded = "re-encoded hls dolby-vision sdr range-conversion"
		hlsCopy   = "as-it-is hls dolby-vision dolby-vision full-preservation"
		file      = "as-it-is file dolby-vision dolby-vision full-preservation"
		baseCopy  = "as-it-is hls dolby-vision hdr10 base-layer-preservation"
		baseFile  = "as-it-is file dolby-vision hdr10 base-layer-preservation"
		refused   = "refused"
	)
	// A copy's master playlist names the Dolby Vision stream the base layer also is.
	namedAsDolbyVision := regexp.MustCompile(`VIDEO-RANGE=PQ,.*SUPPLEMENTAL-CODECS="dav1\.10\.\d\d/db1p"`)

	for _, test := range []struct {
		name   string
		film   string
		device map[string]any
		want   string
		master *regexp.Regexp
	}{
		{"10.1 on a device that lists hdr10", "Deep Tide", av1Player(hls, hdr10, nil, true), baseCopy, namedAsDolbyVision},
		{"10.1 on a device that lists hlg", "Deep Tide", av1Player(hls, hlg, nil, true), reencoded, nil},
		{"10.1 on a device that lists sdr", "Deep Tide", av1Player(hls, sdr, nil, true), reencoded, nil},
		{"10.1 on a device that lists profile 8", "Deep Tide", av1Player(hls, withDolbyVision, []int{8}, true), baseCopy, namedAsDolbyVision},
		{"10.1 on a device that lists hdr10 and takes no re-encode", "Deep Tide", av1Player(hls, hdr10, nil, false), baseCopy, namedAsDolbyVision},
		{"10.1 on a device that lists hdr10 and plays the file", "Deep Tide", av1Player(fileAndHLS, hdr10, nil, true), baseFile, nil},
		{"10.1 on a device that lists hlg and takes no re-encode", "Deep Tide", av1Player(hls, hlg, nil, false), refused, nil},
		{"10.1 over HLS on a device that lists profile 10", "Deep Tide", av1Player(hls, withDolbyVision, []int{10}, true), hlsCopy, namedAsDolbyVision},
		{"10.1 on a device that lists profile 10 and plays the file", "Deep Tide", av1Player(fileAndHLS, withDolbyVision, []int{10}, true), file, nil},
		{"10.0 on a device that lists hdr10", "Dim Tide", av1Player(hls, hdr10, nil, true), refused, nil},
		{"10.0 over HLS on a device that lists profile 10", "Dim Tide", av1Player(hls, withDolbyVision, []int{10}, true), refused, nil},
		{"10.0 on a device that lists profile 10 and plays the file", "Dim Tide", av1Player(fileAndHLS, withDolbyVision, []int{10}, true), file, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			titleID := deploy.filmID(test.film)

			// What the title's playability offers first, which Play follows.
			entry := deploy.playability(titleID, test.device).entry(t, deploy.onlyVersion(titleID).ID)
			offered := refused
			if entry["playable"] == true {
				first := entry["renditions"].([]any)[0].(map[string]any)
				picture := first["picture"].(map[string]any)
				offered = strings.Join([]string{picture["sent"].(string), first["delivery"].(string), picture["hdr"].(string), picture["shown"].(string),
					picture["rangePreservation"].(string)}, " ")
			} else {
				same(t, "the playability entry", entry, `{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`)
			}
			if offered != test.want {
				t.Errorf("playability offers %q, want %q", offered, test.want)
			}

			got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": test.device})
			if test.want == refused {
				wantRefused(t, "Play", got, http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
				return
			}
			var played struct {
				ID       string `json:"id"`
				Delivery string `json:"delivery"`
				Link     string `json:"link"`
				How      struct {
					Picture struct {
						Sent              string `json:"sent"`
						HDR               string `json:"hdr"`
						Shown             string `json:"shown"`
						RangePreservation string `json:"rangePreservation"`
					} `json:"picture"`
				} `json:"how"`
			}
			if got.status != http.StatusCreated {
				t.Fatalf("Play: %d %s", got.status, got.body)
			}
			if err := json.Unmarshal(got.body, &played); err != nil {
				t.Fatalf("%v: %s", err, got.body)
			}
			picture := played.How.Picture
			if sent := strings.Join([]string{picture.Sent, played.Delivery, picture.HDR, picture.Shown, picture.RangePreservation}, " "); sent != test.want {
				t.Errorf("Play sends %q, want %q", sent, test.want)
			}
			if test.master != nil {
				master := fetch(t, deploy.base, played.Link, nil)
				if master.status != http.StatusOK || !test.master.Match(master.body) {
					t.Errorf("the master playlist %d %s does not match %s", master.status, master.body, test.master)
				}
			}
			// Free the re-encode's reserved worker capacity before the next row
			// asks for its own, whatever the size of the runner.
			if ended := deploy.end(deploy.credential, played.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %s", ended.status, ended.body)
			}
		})
	}
}
