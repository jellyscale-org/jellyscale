//go:build integration

package playback_test

import (
	"fmt"
	"maps"
	"net/http"
	"testing"
)

// hdrBrowser is a browser that also plays HEVC, SDR and HDR10, from an MP4 file
// or over HLS.
func hdrBrowser() map[string]any {
	return with(mp4Browser(), "video", append(phone()["video"].([]map[string]any), map[string]any{
		"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160,
		"maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr", "hdr10"}, "dolbyVisionProfiles": []int{}}))
}

// sixChannel is an H.264 film of four seconds, height pixels tall, a keyframe
// every 2 s, with 5.1 AC-3 sound: a browser plays its picture as it is and has
// only the sound converted.
func sixChannel(t *testing.T, extension, color string, height int) []byte {
	t.Helper()
	return made(t, extension, "-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=%dx%d:rate=24:duration=4", color, height*16/9&^1, height),
		"-f", "lavfi", "-i", "sine=duration=4", "-ac", "6", "-c:a", "ac3",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// picked is what a Play answer says of the version it chose and the picture it
// sends.
type picked struct {
	ID        string `json:"id"`
	VersionID string `json:"versionId"`
	Delivery  string `json:"delivery"`
	Chosen    any    `json:"chosen"`
	How       struct {
		Picture map[string]any `json:"picture"`
	} `json:"how"`
	RenditionID string `json:"renditionId"`
}

// pick plays the request and ends the playback, so the next request starts with
// the machines as free as this one did.
func (deploy *rig) pick(request map[string]any) picked {
	deploy.t.Helper()
	var got picked
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
		deploy.t.Fatalf("end playback: %d %s", ended.status, ended.body)
	}
	return got
}

// Play chooses the version that delivers the best original picture: one that
// keeps its picture, as it is or copied into an HLS stream, before one that
// re-encodes it; then HDR before SDR, as the player is shown it; then the larger
// picture; then one that plays as it is before one that is converted. Each title
// lists the version that is not chosen first, so the order they are listed in
// cannot be what chooses.
func TestPlayChoosesTheVersionWithTheBestOriginalPicture(t *testing.T) {
	type film struct {
		key     string
		content []byte
	}
	const sdr = `{"sent":"as-it-is","codec":"h264","width":%d,"height":%d,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"}`
	cases := []struct {
		title    string
		device   map[string]any
		first    film // Listed first, and not chosen.
		second   film // Listed after it, and chosen.
		delivery string
		picture  string
	}{
		{
			// A smaller version plays as it is; a larger one needs only its container converted.
			title: "Stored Tide", device: mp4Browser(),
			first:    film{"Stored Tide (2004)/Stored Tide (2004) - 480p.mp4", clip(t, ".mp4", "navy", 480)},
			second:   film{"Stored Tide (2004)/Stored Tide (2004) - 720p.mkv", clip(t, ".mkv", "green", 720)},
			delivery: "hls", picture: fmt.Sprintf(sdr, 1280, 720),
		},
		{
			// The larger one needs only its sound converted.
			title: "Sound Tide", device: mp4Browser(),
			first:    film{"Sound Tide (2004)/Sound Tide (2004) - 480p.mp4", clip(t, ".mp4", "navy", 480)},
			second:   film{"Sound Tide (2004)/Sound Tide (2004) - 720p.mp4", sixChannel(t, ".mp4", "green", 720)},
			delivery: "hls", picture: fmt.Sprintf(sdr, 1280, 720),
		},
		{
			// The larger one needs its picture re-encoded, the smaller one only its container converted.
			title: "Encode Tide", device: mp4Browser(),
			first: film{"Encode Tide (2004)/Encode Tide (2004) - 720p.mkv", made(t, ".mkv", "-f", "lavfi", "-i", "color=c=red:size=1280x720:rate=24:duration=2",
				"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx265", "-preset", "ultrafast", "-c:a", "aac")},
			second:   film{"Encode Tide (2004)/Encode Tide (2004) - 480p.mkv", clip(t, ".mkv", "blue", 480)},
			delivery: "hls", picture: fmt.Sprintf(sdr, 852, 480),
		},
		{
			// Both keep their picture, one HDR and one SDR: the HDR one is chosen though it is smaller.
			title: "Range Tide", device: hdrBrowser(),
			first:    film{"Range Tide (2004)/Range Tide (2004) - 720p.mp4", clip(t, ".mp4", "navy", 720)},
			second:   film{"Range Tide (2004)/Range Tide (2004) - hdr.mp4", hdr360(t, "olive", 2)},
			delivery: "file", picture: `{"sent":"as-it-is","codec":"hevc","width":640,"height":360,"hdr":"hdr10","shown":"hdr10","rangePreservation":"full-preservation"}`,
		},
		{
			// The same handling and range: the larger picture is chosen.
			title: "Pair Tide", device: mp4Browser(),
			first:    film{"Pair Tide (2004)/Pair Tide (2004) - 360p.mkv", clip(t, ".mkv", "navy", 360)},
			second:   film{"Pair Tide (2004)/Pair Tide (2004) - 480p.mkv", clip(t, ".mkv", "green", 480)},
			delivery: "hls", picture: fmt.Sprintf(sdr, 852, 480),
		},
		{
			// The same size too: the version that plays as it is is chosen.
			title: "Equal Tide", device: mp4Browser(),
			first:    film{"Equal Tide (2004)/Equal Tide (2004) - converted.mkv", clip(t, ".mkv", "navy", 360)},
			second:   film{"Equal Tide (2004)/Equal Tide (2004) - stored.mp4", clip(t, ".mp4", "green", 360)},
			delivery: "file", picture: fmt.Sprintf(sdr, 640, 360),
		},
	}
	firstFilms := map[string][]byte{}
	for _, each := range cases {
		firstFilms[each.first.key] = each.first.content
	}
	deploy := started(t, firstFilms)
	listedFirst := map[string]string{}
	for _, each := range cases {
		listedFirst[each.title] = deploy.onlyVersion(deploy.filmID(each.title)).ID
	}
	// A later scan lists its films later: one scan gives its films no order.
	for _, each := range cases {
		deploy.put(each.second.key, each.second.content)
	}
	deploy.rescan()

	for _, each := range cases {
		t.Run(each.title, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			titleID := inside.filmID(each.title)
			ids := versionIDs(inside.versions(titleID))
			if len(ids) != 2 || ids[0] != listedFirst[each.title] {
				t.Fatalf("the title lists %v, want %s first and one version after it", ids, listedFirst[each.title])
			}
			for _, asked := range []map[string]any{{}, {"renditionId": "original"}} {
				request := map[string]any{"titleId": titleID, "device": each.device}
				maps.Copy(request, asked)
				what := fmt.Sprintf("asked %v", asked)
				got := inside.pick(request)
				if got.VersionID != ids[1] {
					t.Errorf("%s: played %s, want the version listed second, %s", what, got.VersionID, ids[1])
				}
				if got.Delivery != each.delivery {
					t.Errorf("%s: delivery %q, want %q", what, got.Delivery, each.delivery)
				}
				same(t, what+": picture", got.How.Picture, each.picture)
				same(t, what+": chosen", got.Chosen, `null`)
				if got.RenditionID != "original" {
					t.Errorf("%s: renditionId %q, want original", what, got.RenditionID)
				}
			}
		})
	}
}

// A version asked for that can start plays. One that cannot start gives way to
// the version with the best original picture, in the order Play uses when none
// is asked for, and the answer says which was asked and why. A version that
// cannot start now is skipped for the next one, as it is when none is asked for.
func TestPlayFallsBackInPictureOrderWhenTheVersionAskedForCannotStart(t *testing.T) {
	// No machine has room for a conversion, so a version that needs one cannot start.
	deploy := started(t, map[string][]byte{
		"Fall Tide (2004)/Fall Tide (2004) - 480p.mkv": sixChannel(t, ".mkv", "maroon", 480),
		"Fall Tide (2004)/Fall Tide (2004) - 720p.mp4": clip(t, ".mp4", "green", 720),
		"Fall Tide (2004)/Fall Tide (2004) - hdr.mp4":  hdr360(t, "navy", 2),
		"Pass Tide (2004)/Pass Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
		"Pass Tide (2004)/Pass Tide (2004) - 720p.mkv": sixChannel(t, ".mkv", "teal", 720),
	}, withOptions(rigOptions{workerCores: 0.01}))

	fall := deploy.filmID("Fall Tide")
	needsConversion := deploy.versionOfHeight(fall, 480)
	larger := deploy.versionOfHeight(fall, 720)
	hdr := deploy.versionOfHeight(fall, 360)
	request := func(extra map[string]any) map[string]any {
		asked := map[string]any{"titleId": fall, "device": hdrBrowser()}
		maps.Copy(asked, extra)
		return asked
	}
	if got := deploy.pick(request(nil)); got.VersionID != hdr {
		t.Errorf("none asked: played %s, want the HDR version %s", got.VersionID, hdr)
	}
	got := deploy.pick(request(map[string]any{"versionId": larger}))
	if got.VersionID != larger {
		t.Errorf("a larger version that can start, asked: played %s, want %s", got.VersionID, larger)
	}
	same(t, "a version that can start, asked: chosen", got.Chosen, `null`)
	got = deploy.pick(request(map[string]any{"versionId": needsConversion}))
	if got.VersionID != hdr {
		t.Errorf("a version that cannot start, asked: played %s, want the HDR version %s", got.VersionID, hdr)
	}
	same(t, "a version that cannot start, asked: chosen", got.Chosen, `{"asked":"`+needsConversion+`","because":"machines-too-slow"}`)

	pass := deploy.filmID("Pass Tide")
	cannotStart := deploy.versionOfHeight(pass, 720)
	stored := deploy.versionOfHeight(pass, 480)
	device := mp4Browser()
	got = deploy.pick(map[string]any{"titleId": pass, "versionId": cannotStart, "device": device})
	same(t, "the larger version, asked: chosen", got.Chosen, `{"asked":"`+cannotStart+`","because":"machines-too-slow"}`)
	got = deploy.pick(map[string]any{"titleId": pass, "device": device})
	if got.VersionID != stored || got.Delivery != "file" {
		t.Errorf("none asked, the larger version cannot start: played %s as %s, want %s as file", got.VersionID, got.Delivery, stored)
	}
	same(t, "none asked, the larger version cannot start: chosen", got.Chosen, `null`)
	same(t, "none asked, the larger version cannot start: picture", got.How.Picture,
		`{"sent":"as-it-is","codec":"h264","width":852,"height":480,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"}`)
}
