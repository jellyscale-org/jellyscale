//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// hdr10Only plays HEVC Main 10 in HDR10 over HLS but has no Dolby Vision
// profile 7: it must never be handed a bitstream carrying profile 7 markers.
func hdr10Only() map[string]any {
	return map[string]any{
		"delivery": []string{"file", "hls"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"video": []map[string]any{{
			"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153,
			"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
			"ranges": []string{"hdr10"}, "dolbyVisionProfiles": []int{},
		}},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
}

// dv7Device plays Dolby Vision profile 7 itself, so the file goes as it is.
func dv7Device() map[string]any {
	device := hdr10Only()
	device["video"] = []map[string]any{{
		"codec": "hevc", "profiles": []string{"main-10"}, "maxLevel": 153,
		"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
		"ranges": []string{"hdr10", "dolby-vision"}, "dolbyVisionProfiles": []int{7},
	}}
	return device
}

// A Dolby Vision profile 7 film is sent as a copy of its HDR10 base layer with
// the Dolby Vision layers removed, and the plan names the picture HDR10 rather
// than Dolby Vision. Sending the untouched file would let a client without
// profile 7 pick a Dolby Vision decoder and show the wrong colours.
func TestADolbyVisionProfile7FilmIsSentAsItsHDR10BaseLayer(t *testing.T) {
	deploy := started(t, map[string][]byte{"Steep Tide (2004).mp4": hdrFilm(t, 7, 6)})
	titleID := deploy.filmID("Steep Tide")
	var got struct {
		Delivery string `json:"delivery"`
		Link     string `json:"link"`
		How      struct {
			Picture struct {
				Sent              string `json:"sent"`
				HDR               string `json:"hdr"`
				Shown             string `json:"shown"`
				RangePreservation string `json:"rangePreservation"`
			} `json:"picture"`
			Why []string `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	request := map[string]any{"titleId": titleID, "device": hdr10Only()}
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	if got.Delivery != "hls" || !hlsLink.MatchString(got.Link) {
		t.Fatalf("played %+v, want an HLS copy", got)
	}
	if got.How.Picture.HDR != "hdr10" || got.How.Picture.Shown != "hdr10" {
		t.Errorf("the plan names the picture %q shown %q, want hdr10 for both",
			got.How.Picture.HDR, got.How.Picture.Shown)
	}
	// The Dolby Vision layers are gone, though the picture is not re-encoded:
	// the plan names the base layer, and says that is all that was kept.
	if got.How.Picture.Sent != "as-it-is" || got.How.Picture.RangePreservation != "base-layer-preservation" {
		t.Errorf("the plan sends the picture %q and says it keeps %q, want as-it-is and base-layer-preservation",
			got.How.Picture.Sent, got.How.Picture.RangePreservation)
	}
	// The title lists the same copy for the device, and says the same of it.
	offered := playableRenditionMaps(t, deploy.playability(titleID, hdr10Only()).entry(t, deploy.onlyVersion(titleID).ID))
	if len(offered) == 0 {
		t.Fatal("the title lists no rendition for the device")
	}
	if got.RenditionID != fmt.Sprint(offered[0]["id"]) {
		t.Errorf("renditionId = %q, want %v", got.RenditionID, offered[0]["id"])
	}
	if listed, _ := offered[0]["picture"].(map[string]any); listed["sent"] != "as-it-is" || listed["rangePreservation"] != "base-layer-preservation" {
		t.Errorf("the title lists the copy as %v, want it sent as it is with only its base layer kept", listed)
	}
	// Dropped Dolby Vision layers are no reason of their own: rangePreservation
	// says what range was kept, and how.why explains conversions. Nothing else
	// converts here, an MP4 with the stereo AAC the device plays.
	if len(got.How.Why) != 0 {
		t.Errorf("the copy's reasons %v, want none for a picture sent as it is, whose dropped layers rangePreservation names", got.How.Why)
	}

	master := fetch(t, deploy.base, got.Link, nil)
	if master.status != http.StatusOK {
		t.Fatalf("the playlist: %d %s", master.status, master.body)
	}
	stream := strings.Split(strings.SplitN(string(master.body), "#EXT-X-STREAM-INF:", 2)[1], "\n")[0]
	if !strings.Contains(stream, "VIDEO-RANGE=PQ,") {
		t.Errorf("the stream's range: %s", stream)
	}
	if strings.Contains(stream, "SUPPLEMENTAL-CODECS=") {
		t.Errorf("the stream still names a Dolby Vision brand: %s", stream)
	}

	// The copy's job is asked to remove the Dolby Vision layers, not just to
	// repackage the file.
	playing := converted{Link: got.Link}
	names := deploy.segmentNames(playing)
	if len(names) == 0 || deploy.segment(playing, names[0]).status != http.StatusOK {
		t.Fatal("the copy's init segment was not served")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE spec->>'StripDolbyVision' = 'true'`); n == 0 {
		t.Error("the copy was not asked to strip the Dolby Vision layers")
	}

	// A player that advertises profile 7 still gets the file as it is.
	var direct struct {
		Delivery string `json:"delivery"`
		How      struct {
			Picture struct {
				Sent              string `json:"sent"`
				HDR               string `json:"hdr"`
				Shown             string `json:"shown"`
				RangePreservation string `json:"rangePreservation"`
			} `json:"picture"`
		} `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": dv7Device()}), http.StatusCreated, &direct)
	if direct.Delivery != "file" {
		t.Errorf("a device that lists profile 7 was sent %q, want the file as it is", direct.Delivery)
	}
	if direct.How.Picture.HDR != "dolby-vision" || direct.How.Picture.Shown != "dolby-vision" {
		t.Errorf("the direct play names the picture %q shown %q, want dolby-vision for both",
			direct.How.Picture.HDR, direct.How.Picture.Shown)
	}
	if direct.How.Picture.RangePreservation != "full-preservation" {
		t.Errorf("the direct play says it keeps %q, want full-preservation", direct.How.Picture.RangePreservation)
	}
}
