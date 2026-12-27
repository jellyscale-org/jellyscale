//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A viewer's preview of a title and the Play that follows say the same of how it
// is delivered: the first rendition the playability lists for a version is the
// rendition Play delivers for it. Where they differ, a fact that only Play has
// explains it, and the check names that fact: the data cap and the measured peak
// it is held to, the worker's room, a prepared rendition's life.

// deliveryPlay is what a Play answer says of how the title is delivered.
type deliveryPlay struct {
	converted
	SelectedAudioTrackID    string              `json:"selectedAudioTrackId"`
	SelectedSubtitleTrackID string              `json:"selectedSubtitleTrackId"`
	Subtitles               []hintTrackDelivery `json:"subtitles"`
	How                     struct {
		Picture map[string]any `json:"picture"`
		Sound   map[string]any `json:"sound"`
		Why     []string       `json:"why"`
	} `json:"how"`
	RenditionID string `json:"renditionId"`
}

// delivered plays the request, which must be accepted. The caller ends the
// playback when the next Play needs the machines as free as this one found them.
func (deploy *rig) delivered(request map[string]any) deliveryPlay {
	deploy.t.Helper()
	var got deliveryPlay
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	return got
}

// previewOf is the renditions the title's playability lists for one version on a
// device, best first.
func (deploy *rig) previewOf(titleID, versionID string, device map[string]any) []map[string]any {
	deploy.t.Helper()
	return playableRenditionMaps(deploy.t, deploy.playability(titleID, device).entry(deploy.t, versionID))
}

func renditionIDs(renditions []map[string]any) []string {
	ids := make([]string, 0, len(renditions))
	for _, each := range renditions {
		ids = append(ids, fmt.Sprint(each["id"]))
	}
	return ids
}

// wantFirstRendition fails the check unless the rendition a Play delivered is the
// one the preview listed first.
func wantFirstRendition(t *testing.T, what string, preview []map[string]any, renditionID, delivery string, picture map[string]any) {
	t.Helper()
	if len(preview) == 0 {
		t.Fatalf("%s: the preview lists no rendition", what)
	}
	want := preview[0]
	if renditionID != fmt.Sprint(want["id"]) || delivery != fmt.Sprint(want["delivery"]) {
		t.Errorf("%s: delivered renditionId=%q delivery=%q, want id=%v delivery=%v", what, renditionID, delivery, want["id"], want["delivery"])
	}
	same(t, what+": how.picture matches offered rendition", picture, asJSON(t, want["picture"]))
}

// trackDelivery is how a Play says a track is sent.
func trackDelivery(tracks []hintTrackDelivery, id string) string {
	for _, track := range tracks {
		if track.TrackID == id {
			return track.Delivery
		}
	}
	return ""
}

// hdr4kSurround is a 3 s 4K HEVC Main 10 film in HDR10, a keyframe every 2 s,
// with one 5.1 AC-3 sound.
func hdr4kSurround(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "color=c=navy:size=3840x2160:rate=24:duration=3",
		"-f", "lavfi", "-i", "sine=duration=3",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
		"-ac", "6", "-c:a", "ac3")
}

// A 4K HDR10 picture a device shows as it is, with a sound it does not play, is
// delivered with its picture copied over HLS and its sound converted: the
// preview's first rendition is that copy, and Play delivers it. A device that
// takes no HLS cannot play the film and is told so by both. A device that shows
// no HDR is sent a tone-mapped re-encode, the first of the preview's list unless
// the worker has not the room for it.
func TestPreviewAndPlayAgreeOnACopyable4KHDRPictureWhoseSoundTheDeviceDoesNotPlay(t *testing.T) {
	deploy := started(t, map[string][]byte{"Wide Sound (2004).mp4": hdr4kSurround(t)})
	titleID := deploy.filmID("Wide Sound")
	versionID := deploy.onlyVersion(titleID).ID

	hdrPlayer := hevcPlayer([]string{"file", "hls"}, []string{"hdr10"}, []int{})
	preview := deploy.previewOf(titleID, versionID, hdrPlayer)
	wantIDs := []string{"original", "re-encoded-hevc-hdr10-2560x1440",
		"re-encoded-hevc-hdr10-1920x1080", "re-encoded-hevc-hdr10-1280x720", "re-encoded-hevc-hdr10-960x540", "re-encoded-hevc-hdr10-640x360", "re-encoded-hevc-hdr10-426x238",
		"re-encoded-1920x1080", "re-encoded-1280x720", "re-encoded-960x540", "re-encoded-640x360", "re-encoded-426x238"}
	if got := renditionIDs(preview); !slices.Equal(got, wantIDs) {
		t.Errorf("the HDR player's preview lists %v, want %v", got, wantIDs)
	}
	same(t, "the HDR player's first rendition", preview[0],
		`{"id":"original","delivery":"hls","picture":{"sent":"as-it-is","codec":"hevc","width":3840,"height":2160,"hdr":"hdr10","shown":"hdr10","rangePreservation":"full-preservation"}}`)
	got := deploy.delivered(map[string]any{"titleId": titleID, "device": hdrPlayer})
	wantFirstRendition(t, "the HDR player", preview, got.RenditionID, got.Delivery, got.How.Picture)
	if got.Delivery != "hls" || got.How.Picture["sent"] != "as-it-is" {
		t.Errorf("the HDR player is delivered %s with the picture %v, want HLS with it as it is", got.Delivery, got.How.Picture)
	}
	same(t, "the HDR player's sound", got.How.Sound, `{"sent":"converted","codec":"aac","channels":2,"filmCodec":"ac3","filmChannels":6}`)
	if want := []string{"sound-not-played", "fewer-channels"}; !slices.Equal(got.How.Why, want) {
		t.Errorf("the HDR player's why is %v, want %v", got.How.Why, want)
	}
	deploy.end(deploy.credential, got.ID)

	fileOnly := with(hdrPlayer, "delivery", []string{"file"})
	same(t, "a file-only player's preview", deploy.playability(titleID, fileOnly).entry(t, versionID),
		`{"playable":false,"reason":"device-cannot-play","action":"choose-another"}`)
	wantRefused(t, "a file-only player's Play", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": fileOnly}),
		http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	// Tone mapping 4K HDR costs more than the worker's two cores whatever size it is made at, which only
	// Play knows: the preview lists the same renditions, and with a worker that holds it Play delivers
	// the first.
	sdrPlayer := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 3840, 2160, "sdr"))
	sdrPreview := deploy.previewOf(titleID, versionID, sdrPlayer)
	if got, want := renditionIDs(sdrPreview), []string{"re-encoded-1920x1080", "re-encoded-1280x720", "re-encoded-960x540", "re-encoded-640x360", "re-encoded-426x238"}; !slices.Equal(got, want) {
		t.Errorf("the SDR player's preview lists %v, want %v", got, want)
	}
	same(t, "the SDR player's first rendition", sdrPreview[0],
		`{"id":"re-encoded-1920x1080","delivery":"hls","picture":{"sent":"re-encoded","codec":"h264","width":1920,"height":1080,"hdr":"hdr10","shown":"sdr","rangePreservation":"range-conversion","filmCodec":"hevc","filmWidth":3840,"filmHeight":2160}}`)
	wantRefused(t, "the SDR player's Play on two cores", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": sdrPlayer}),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	same(t, "the SDR player's preview with the worker too slow", deploy.previewOf(titleID, versionID, sdrPlayer), asJSON(t, sdrPreview))

	deploy.anotherWorker(workerOptions{cores: 8, maxProcs: 16})
	faster := deploy.delivered(map[string]any{"titleId": titleID, "device": sdrPlayer})
	wantFirstRendition(t, "the SDR player on a faster worker", sdrPreview, faster.RenditionID, faster.Delivery, faster.How.Picture)
	if !slices.Contains(faster.How.Why, "standard-range") || slices.Contains(faster.How.Why, "machines-too-slow") {
		t.Errorf("the SDR player on a faster worker has the why %v, want the standard range and no word of the worker", faster.How.Why)
	}
	deploy.end(deploy.credential, faster.ID)
}

// foreignParts is a 2 s H.264 MKV with one default AAC sound and three English
// subtitle tracks: a full SubRip, a forced SubRip and a forced PGS image.
func foreignParts(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	full, partsOnly, sup := filepath.Join(dir, "full.srt"), filepath.Join(dir, "forced.srt"), filepath.Join(dir, "forced.sup")
	writeText(t, full, "1\n00:00:00,100 --> 00:00:01,500\nfull\n")
	writeText(t, partsOnly, "1\n00:00:00,100 --> 00:00:01,500\nforced\n")
	if err := os.WriteFile(sup, testenv.PGS(1280, 720, testenv.Cue{Start: 0.2, End: 1.5, X: 100, Y: 500, W: 600, H: 120}), 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
		"-i", full, "-i", partsOnly, "-f", "sup", "-i", sup,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng", "-metadata:s:s:2", "language=eng",
		"-disposition:a:0", "default", "-disposition:s:0", "0", "-disposition:s:1", "forced", "-disposition:s:2", "forced")
}

// A subtitle pick never changes how the picture is delivered, and a forced track
// is not burned into it: a pick a device can show in the file is shown there, a
// text pick it cannot show in the file is sent as WebVTT, and a picture subtitle
// it cannot show is refused. A forced flag moves a track after a full one in the
// order a language hint chooses by, and nowhere else. The preview has no picks
// and lists the same renditions whatever they are.
func TestPreviewAndPlayAgreeWhateverSubtitleIsPickedAndForcedTracksAreNotBurned(t *testing.T) {
	deploy := started(t, map[string][]byte{"Foreign Parts (2004).mkv": foreignParts(t)})
	titleID := deploy.filmID("Foreign Parts")
	versionID := deploy.onlyVersion(titleID).ID

	var details struct {
		Versions []struct {
			Tracks []struct {
				ID, Kind, Codec, Language string
				Forced                    bool
			} `json:"tracks"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	var full, partsOnly, image string
	for _, track := range details.Versions[0].Tracks {
		switch {
		case track.Kind == "subtitle" && track.Codec == "subrip" && !track.Forced:
			full = track.ID
		case track.Kind == "subtitle" && track.Codec == "subrip" && track.Forced:
			partsOnly = track.ID
		case track.Kind == "subtitle" && track.Codec == "hdmv_pgs_subtitle" && track.Forced:
			image = track.ID
		}
	}
	if full == "" || partsOnly == "" || image == "" {
		t.Fatalf("the fixture is missing a subtitle: %+v", details.Versions[0].Tracks)
	}

	showsText := phone()
	showsNoText := with(showsText, "file", map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}})
	for _, c := range []struct {
		name         string
		device       map[string]any
		fields       map[string]any
		wantSelected string // The track the answer names as shown, "" where none is.
		wantDelivery string // How that track is sent.
	}{
		{"no pick", showsText, nil, "", ""},
		{"a forced text track the device shows", showsText, map[string]any{"subtitleTrackId": partsOnly}, partsOnly, "in-file"},
		{"a text track the device does not show in the file", showsNoText, map[string]any{"subtitleTrackId": full}, full, "webvtt"},
		{"a hint for a language", showsText, map[string]any{"preferredSubtitleLanguage": "eng"}, full, "in-file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			preview := inside.previewOf(titleID, versionID, c.device)
			same(t, "the first rendition", preview[0],
				`{"id":"original","delivery":"file","picture":{"sent":"as-it-is","codec":"h264","width":320,"height":180,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"}}`)
			request := map[string]any{"titleId": titleID, "device": c.device}
			for field, value := range c.fields {
				request[field] = value
			}
			got := inside.delivered(request)
			wantFirstRendition(t, c.name, preview, got.RenditionID, got.Delivery, got.How.Picture)
			if got.SelectedSubtitleTrackID != c.wantSelected {
				t.Errorf("the subtitle named as shown is %q, want %q", got.SelectedSubtitleTrackID, c.wantSelected)
			}
			if c.wantSelected != "" && trackDelivery(got.Subtitles, c.wantSelected) != c.wantDelivery {
				t.Errorf("the subtitle is sent %q, want %q: %+v", trackDelivery(got.Subtitles, c.wantSelected), c.wantDelivery, got.Subtitles)
			}
			inside.end(inside.credential, got.ID)
		})
	}
	wantRefused(t, "a picture subtitle the device cannot show", deploy.play(deploy.credential,
		map[string]any{"titleId": titleID, "device": showsText, "subtitleTrackId": image}),
		http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
}

// An explicit rendition is delivered as the preview lists it or refused: each id
// the preview lists is delivered exactly, and any other is refused, the original
// no less than a size the film is not made into. A film whose copy cannot be cut
// is not offered as it is over HLS, which the preview and Play both say.
func TestPreviewAndPlayAgreeOnWhichExplicitRenditionsAreAvailable(t *testing.T) {
	deploy := started(t, map[string][]byte{"Plain Tide (2004).mp4": clip(t, ".mp4", "navy", 720)})
	titleID := deploy.filmID("Plain Tide")
	versionID := deploy.onlyVersion(titleID).ID

	for _, c := range []struct {
		name         string
		device       map[string]any
		cutKeyframes bool
		listed       []string
		unavailable  []string
	}{
		{"a film the device plays as it is", mp4Browser(), false,
			[]string{"original", "re-encoded-960x540", "re-encoded-640x360", "re-encoded-426x238"},
			[]string{"re-encoded-1280x720", "re-encoded-hevc-hdr10-640x360"}},
		{"a film whose copy cannot be cut", with(mp4Browser(), "delivery", []string{"hls"}), true,
			[]string{"re-encoded-1280x720", "re-encoded-960x540", "re-encoded-640x360", "re-encoded-426x238"},
			[]string{"original", "re-encoded-hevc-hdr10-640x360"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			if c.cutKeyframes {
				inside.sql(`UPDATE readings SET keyframe_state = 'none', keyframes = '{}', dropped_keyframes = keyframes WHERE id = $1::uuid`, versionID)
			}
			preview := inside.previewOf(titleID, versionID, c.device)
			if got := renditionIDs(preview); !slices.Equal(got, c.listed) {
				t.Fatalf("the preview lists %v, want %v", got, c.listed)
			}
			asking := func(id string) map[string]any {
				return map[string]any{"titleId": titleID, "versionId": versionID, "renditionId": id, "device": c.device}
			}
			for _, listed := range preview {
				got := inside.delivered(asking(fmt.Sprint(listed["id"])))
				if got.RenditionID != fmt.Sprint(listed["id"]) {
					t.Errorf("%v as asked for: renditionId=%q, want %v", listed["id"], got.RenditionID, listed["id"])
				}
				same(t, fmt.Sprintf("%v picture as asked for", listed["id"]), got.How.Picture, asJSON(t, listed["picture"]))
				inside.end(inside.credential, got.ID)
			}
			for _, id := range c.unavailable {
				wantRefused(t, id+" as asked for", inside.play(inside.credential, asking(id)),
					http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
			}
		})
	}
}

// A capped Play is held to a peak only Play knows: the preview, which is asked
// with no cap, lists the same renditions whatever the peak is. Under a cap a film
// whose peak holds it is delivered as the preview lists it first, and a film whose
// peak was never measured, or is over the cap, is re-encoded, which Play says is
// because of the cap and the operator's log says why. A Matroska film's Cues bound
// over the cap asks for its packets to be counted, which a preview never does.
func TestPreviewAndPlayAgreeUntilACapAndAnUnmeasuredPeakMovePlay(t *testing.T) {
	deploy := started(t, map[string][]byte{"Cued Sea (2004).mkv": stereo(t, ".mkv", "gray", 12)}, withMetrics())
	titleID := deploy.filmID("Cued Sea")
	versionID := deploy.onlyVersion(titleID).ID
	const maxBitrate = 1_500_000
	// The device takes an MP4 only, so the film's picture is copied over HLS.
	device := mp4Browser()

	// The preview lists the film's picture alone: a re-encode of a size the film already is waits for a Play that cannot copy it.
	preview := deploy.previewOf(titleID, versionID, device)
	same(t, "the preview's renditions", preview, "["+originalRenditionJSON("hls", "h264", 320, 180)+"]")
	wantPreviewUnchanged := func(what string) {
		t.Helper()
		same(t, "the preview "+what, deploy.previewOf(titleID, versionID, device), asJSON(t, preview))
	}

	// Wait for the eager disk scan so it cannot race the simulated loose bound below.
	servertest.WaitUntil(t, "the eager count of the disk film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact`) == 1
	})
	// The exact peak holds the cap.
	held := deploy.playCapped(titleID, device, maxBitrate)
	held.wantDelivered(t, "hls", "as-it-is", false)
	wantFirstRendition(t, "a peak the cap holds", preview, held.RenditionID, held.Delivery, held.How.Picture)
	deploy.end(deploy.credential, held.ID)

	// A loose bound is no proof that the film is over the cap: its packets are counted, and then it is held.
	deploy.sql(`UPDATE readings SET peak_bps = 9000000, video_peak_bps = 9000000, init_bytes = 100, peak_exact = false`)
	wantPreviewUnchanged("with a bound over the cap")
	if scans := deploy.count(`SELECT count(*) FROM peak_scans`); scans != 0 {
		t.Errorf("the preview queued %d counts of packets, want none", scans)
	}
	loose := deploy.playCapped(titleID, device, maxBitrate)
	loose.wantDelivered(t, "hls", "re-encoded", true)
	if loose.RenditionID != "re-encoded-320x180" {
		t.Errorf("a bound over the cap: renditionId=%q, want re-encoded-320x180", loose.RenditionID)
	}
	deploy.wantNotSentBecause("counting")
	deploy.end(deploy.credential, loose.ID)
	servertest.WaitUntil(t, "the count of the film's packets", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE peak_exact AND peak_bps * 125 <= $1`, maxBitrate*100) == 1
	})
	counted := deploy.playCapped(titleID, device, maxBitrate)
	counted.wantDelivered(t, "hls", "as-it-is", false)
	wantFirstRendition(t, "a peak counted under the cap", preview, counted.RenditionID, counted.Delivery, counted.How.Picture)
	deploy.end(deploy.credential, counted.ID)

	// A peak never measured.
	deploy.sql(`UPDATE readings SET peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL`)
	wantPreviewUnchanged("with no peak measured")
	unmeasured := deploy.playCapped(titleID, device, maxBitrate)
	unmeasured.wantDelivered(t, "hls", "re-encoded", true)
	if unmeasured.RenditionID != "re-encoded-320x180" {
		t.Errorf("no peak measured: renditionId=%q, want re-encoded-320x180", unmeasured.RenditionID)
	}
	deploy.wantNotSentBecause("unmeasured")
	deploy.end(deploy.credential, unmeasured.ID)
}

// Of the versions of one title Play delivers the one with the best picture, and
// that is the version whose own first rendition the preview lists: a version a
// device cannot play is not delivered, a tie goes to the first the title lists,
// and a version asked for is delivered as its own preview says.
func TestPreviewAndPlayAgreeOnTheVersionsOfOneTitle(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Tide (2004)/Twin Tide (2004) - 720p.mkv": clip(t, ".mkv", "teal", 720),
		"Twin Tide (2004)/Twin Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
		"Tie Tide (2004)/Tie Tide (2004) - a.mp4":      clip(t, ".mp4", "red", 360),
		"Tie Tide (2004)/Tie Tide (2004) - b.mp4":      clip(t, ".mp4", "green", 360),
	})
	for _, c := range []struct {
		name, title string
		device      map[string]any
		wantHeight  int // The picture of the version Play delivers; 0 is the first the title lists.
	}{
		{"both play as they are", "Twin Tide", phone(), 720},
		{"one cannot be played at all", "Twin Tide", mp4OnlyBrowser(), 480},
		{"both are copied over HLS", "Twin Tide", with(mp4OnlyBrowser(), "delivery", []string{"hls"}), 720},
		{"the pictures tie", "Tie Tide", phone(), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			inside := *deploy
			inside.t = t
			titleID := inside.filmID(c.title)
			versions := inside.versions(titleID)
			previews := map[string][]map[string]any{}
			for _, each := range versions {
				previews[each.ID] = inside.previewOf(titleID, each.ID, c.device)
			}
			got := inside.delivered(map[string]any{"titleId": titleID, "device": c.device})
			inside.end(inside.credential, got.ID)
			want := versions[0].ID
			if c.wantHeight != 0 {
				want = inside.versionOfHeight(titleID, c.wantHeight)
			}
			if got.VersionID != want {
				t.Fatalf("Play delivered version %s, want %s", got.VersionID, want)
			}
			wantFirstRendition(t, "the version Play chose", previews[got.VersionID], got.RenditionID, got.Delivery, got.How.Picture)
			for _, each := range versions {
				if len(previews[each.ID]) == 0 {
					continue
				}
				explicit := inside.delivered(map[string]any{"titleId": titleID, "versionId": each.ID, "device": c.device})
				inside.end(inside.credential, explicit.ID)
				wantFirstRendition(t, "the version asked for", previews[each.ID], explicit.RenditionID, explicit.Delivery, explicit.How.Picture)
			}
		})
	}
}

// A prepared rendition is a fact only Play has: the preview never reads one, so
// it lists the same renditions before one is served and after it has expired. The
// worker has not the room to make the HDR picture the preview lists first, which
// only Play finds out, so Play steps down to the SDR rendition the film was
// prepared as. Once that is expired it makes the same rendition itself.
func TestPreviewAndPlayAgreeWhereAPreparedRenditionExpiresAfterThePreview(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Kept Film (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, sweepEvery: 300 * time.Millisecond}), preparing)
	deploy.waitForPrepared(1)
	// No copy of the film can be cut, so what is delivered is made: ahead of time or live.
	deploy.sql("UPDATE readings SET keyframes = NULL")
	titleID := deploy.filmID("Kept Film")
	versionID := deploy.onlyVersion(titleID).ID
	device := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	prepared := func(playbackID string) bool {
		return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->'streams'->'p'->'spec'->>'Prepared')::boolean, false)`, playbackID) == 1
	}

	preview := deploy.previewOf(titleID, versionID, device)
	wantIDs := []string{"re-encoded-hevc-hdr10-640x360", "re-encoded-hevc-hdr10-426x238", "re-encoded-640x360", "re-encoded-426x238"}
	if got := renditionIDs(preview); !slices.Equal(got, wantIDs) {
		t.Fatalf("the preview lists %v, want %v", got, wantIDs)
	}

	kept := deploy.delivered(map[string]any{"titleId": titleID, "device": device})
	if kept.RenditionID != fmt.Sprint(preview[2]["id"]) {
		t.Errorf("the prepared rendition: renditionId=%q, want %v", kept.RenditionID, preview[2]["id"])
	}
	same(t, "the prepared rendition picture", kept.How.Picture, asJSON(t, preview[2]["picture"]))
	if !prepared(kept.ID) || !slices.Contains(kept.How.Why, "machines-too-slow") {
		t.Errorf("the rendition is prepared: %t, with the why %v, want prepared and the machines too slow", prepared(kept.ID), kept.How.Why)
	}
	deploy.end(deploy.credential, kept.ID)

	// The film is not watched for as long as a rendition is kept, and the sweep takes it away.
	deploy.sql(`UPDATE prepared_renditions SET kept_at = now() - interval '31 days'`)
	servertest.WaitUntil(t, "the sweep to evict the prepared rendition", func() bool {
		return deploy.count(`SELECT count(*) FROM prepared_renditions WHERE evicted_at IS NOT NULL`) == 1
	})
	same(t, "the preview after the eviction", deploy.previewOf(titleID, versionID, device), asJSON(t, preview))
	expired := deploy.delivered(map[string]any{"titleId": titleID, "device": device})
	if expired.RenditionID != kept.RenditionID {
		t.Errorf("the rendition after the eviction: renditionId=%q, want %q", expired.RenditionID, kept.RenditionID)
	}
	if prepared(expired.ID) || !slices.Contains(expired.How.Why, "machines-too-slow") {
		t.Errorf("the rendition is prepared: %t, with the why %v, want one made now and the machines too slow", prepared(expired.ID), expired.How.Why)
	}
	deploy.end(deploy.credential, expired.ID)
}

// No reading leaves a keyframe index without the end of its picture, but the
// preview and Play both read what is stored, so they must read such a row alike:
// with no end to cut a copy to, neither offers the film's own picture over HLS.
func TestPreviewAndPlayAgreeOnAFilmWhoseIndexHasNoEnd(t *testing.T) {
	deploy := started(t, map[string][]byte{"Plain Tide (2004).mkv": stereo(t, ".mkv", "olive", 4)})
	titleID := deploy.filmID("Plain Tide")
	versionID := deploy.onlyVersion(titleID).ID
	device := mp4Browser()
	// The first keyframe is before the clock's start, so an end taken as 0 would leave a length to cut a copy over.
	deploy.sql(`UPDATE readings SET keyframes = ARRAY[-10000000, 0, 20000000, 40000000]::bigint[], video_end = NULL WHERE id = $1::uuid`, versionID)

	preview := deploy.previewOf(titleID, versionID, device)
	if got, want := renditionIDs(preview), []string{"re-encoded-320x180"}; !slices.Equal(got, want) {
		t.Fatalf("the preview lists %v, want %v", got, want)
	}
	got := deploy.delivered(map[string]any{"titleId": titleID, "device": device})
	wantFirstRendition(t, "a film whose index has no end", preview, got.RenditionID, got.Delivery, got.How.Picture)
}
