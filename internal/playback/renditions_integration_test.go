//go:build integration

package playback_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func playableRenditionMaps(t *testing.T, entry map[string]any) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(entry["renditions"])
	if err != nil {
		t.Fatal(err)
	}
	var renditions []map[string]any
	if err := json.Unmarshal(raw, &renditions); err != nil {
		t.Fatal(err)
	}
	return renditions
}

// Playability lists the exact renditions the device can receive, best first,
// and an explicit choice reaches that rendition's delivery and exact picture,
// which the Play answer confirms. Without a choice Play keeps its automatic
// best-quality delivery and still confirms the rendition it delivered.
func TestPlayDeliversTheChosenRenditionAndConfirmsIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Choice Tide (2004).mp4": clip(t, ".mp4", "navy", 720)})
	titleID := deploy.filmID("Choice Tide")
	version := deploy.onlyVersion(titleID)
	device := mp4Browser()

	same(t, "720p H.264 renditions", deploy.playability(titleID, device).entry(t, version.ID), playableRenditionsJSON(
		originalRenditionJSON("file", "h264", 1280, 720),
		reencodedRenditionJSON(960, 540, 1280, 720),
		reencodedRenditionJSON(640, 360, 1280, 720),
		reencodedRenditionJSON(426, 238, 1280, 720)))

	var chosen struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": version.ID, "renditionId": "re-encoded-640x360", "device": device,
	}), http.StatusCreated, &chosen)
	if chosen.Delivery != "hls" || !hlsLink.MatchString(chosen.Link) {
		t.Fatalf("chosen rendition played %s %q, want an HLS stream", chosen.Delivery, chosen.Link)
	}
	if chosen.RenditionID != "re-encoded-640x360" {
		t.Errorf("chosen renditionId = %q, want re-encoded-640x360", chosen.RenditionID)
	}
	if !slices.Contains(chosen.How.Why, "rendition-chosen") {
		t.Errorf("chosen rendition why = %v, want rendition-chosen", chosen.How.Why)
	}
	same(t, "chosen picture", chosen.How.Picture,
		`{"sent":"re-encoded","codec":"h264","width":640,"height":360,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation","filmCodec":"h264","filmWidth":1280,"filmHeight":720}`)
	master := fetch(t, deploy.base, chosen.Link, nil)
	if master.status != http.StatusOK || !strings.Contains(string(master.body), "RESOLUTION=640x360") {
		t.Errorf("the master playlist %d %s, want a 640x360 variant", master.status, master.body)
	}
	names := deploy.segmentNames(chosen.converted)
	init := deploy.segment(chosen.converted, names[0])
	first := deploy.segment(chosen.converted, names[1])
	if init.status != http.StatusOK || first.status != http.StatusOK {
		t.Fatalf("the chosen stream: %d %s / %d %s", init.status, init.body, first.status, first.body)
	}
	if probed := probed(t, append(append([]byte{}, init.body...), first.body...), "v:0", "stream=codec_name,width,height"); probed != "h264,640,360" {
		t.Errorf("the picture delivered is %q, want h264,640,360", probed)
	}
	if ended := deploy.end(deploy.credential, chosen.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end chosen playback: %d %s", ended.status, ended.body)
	}

	for _, each := range []struct {
		name      string
		rendition string
	}{
		{"automatic best quality", ""},
		{"explicit original", "original"},
	} {
		t.Run(each.name, func(t *testing.T) {
			request := map[string]any{"titleId": titleID, "versionId": version.ID, "device": device}
			if each.rendition != "" {
				request["renditionId"] = each.rendition
			}
			var got struct {
				ID          string `json:"id"`
				Delivery    string `json:"delivery"`
				RenditionID string `json:"renditionId"`
			}
			deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
			if got.Delivery != "file" {
				t.Errorf("delivery = %q, want file", got.Delivery)
			}
			if got.RenditionID != "original" || got.Delivery != "file" {
				t.Errorf("delivered renditionId=%q delivery=%q, want original file", got.RenditionID, got.Delivery)
			}
			if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %s", ended.status, ended.body)
			}
		})
	}
}

// An explicit rendition that the version does not offer is refused without
// substituting another rendition or another version, an explicit original is
// never replaced by a re-encode, and a cap that cannot hold the explicit
// choice is refused rather than met by another rendition.
func TestExplicitRenditionsAreStrictAcrossVersionsAndCaps(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Strict Tide (2004)/Strict Tide (2004) - 1080p.mp4": hdr1080(t, "navy", 3),
		"Strict Tide (2004)/Strict Tide (2004) - 720p.mp4":  clip(t, ".mp4", "green", 720),
	})
	titleID := deploy.filmID("Strict Tide")
	hdrVersion := deploy.versionOfHeight(titleID, 1080)
	h264Version := deploy.versionOfHeight(titleID, 720)
	device := mp4Browser()
	answers := deploy.playability(titleID, device)

	hdrEntry := answers.entry(t, hdrVersion)
	if hdrEntry["playable"] != true {
		t.Fatalf("HDR version playability = %v, want playable", hdrEntry)
	}
	hdrRenditions := playableRenditionMaps(t, hdrEntry)
	if len(hdrRenditions) == 0 || hdrRenditions[0]["id"] != "re-encoded-1920x1080" {
		t.Fatalf("HDR renditions = %v, want re-encoded-1920x1080 first", hdrRenditions)
	}
	picture, _ := hdrRenditions[0]["picture"].(map[string]any)
	if picture["sent"] != "re-encoded" || picture["codec"] != "h264" ||
		picture["width"] != float64(1920) || picture["height"] != float64(1080) ||
		picture["hdr"] != "hdr10" || picture["shown"] != "sdr" || picture["rangePreservation"] != "range-conversion" ||
		picture["filmCodec"] != "hevc" || picture["filmWidth"] != float64(1920) || picture["filmHeight"] != float64(1080) {
		t.Errorf("HDR 1080p rendition picture = %v, want h264 1920x1080 sdr, its range converted, from hevc hdr10 1920x1080", picture)
	}
	for _, rendition := range hdrRenditions {
		if rendition["id"] == "original" {
			t.Error("the HDR version offers original on a device that cannot show it")
		}
	}
	if !slices.ContainsFunc(playableRenditionMaps(t, answers.entry(t, h264Version)), func(rendition map[string]any) bool {
		return rendition["id"] == "original"
	}) {
		t.Fatal("the 720p H.264 version does not offer original on the same device")
	}
	smallDevice := with(mp4Browser(), "video", []map[string]any{
		{"codec": "h264", "profiles": []string{"high"}, "maxLevel": 52, "maxWidth": 320, "maxHeight": 240,
			"maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
		{"codec": "h264", "profiles": []string{"high"}, "maxLevel": 52, "maxWidth": 400, "maxHeight": 240,
			"maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{}},
	})
	ordered := playableRenditionMaps(t, deploy.playability(titleID, smallDevice).entry(t, hdrVersion))
	if len(ordered) != 2 || ordered[0]["id"] != "re-encoded-400x224" || ordered[1]["id"] != "re-encoded-320x180" {
		t.Fatalf("multi-entry H.264 renditions = %v, want re-encoded-400x224 then re-encoded-320x180", ordered)
	}

	before := sideEffectCounts(deploy)
	// A refused Play leaves its traceable failure record; it must create no
	// playback, conversion, reservation, place or device change.
	assertNoRefusalWork := func(what string) {
		t.Helper()
		after := sideEffectCounts(deploy)
		delete(before, "playback_failures")
		delete(after, "playback_failures")
		assertNoSideEffects(t, what, before, after)
	}
	wantRefused(t, "original on the HDR version while another version plays it as it is",
		deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "versionId": hdrVersion, "renditionId": "original", "device": device,
		}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	assertNoRefusalWork("refused original rendition")
	line := deploy.wantLogged("a Play was refused", map[string]any{
		"title": titleID, "version": hdrVersion, "reason": "rendition-unavailable",
		"cause": "the chosen rendition is not available for this film on this device",
	})
	deploy.wantFix(line)

	const dynamic = "device-typed-rendition-7f3a9c"
	wantRefused(t, "an unknown rendition id", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": h264Version, "renditionId": dynamic, "device": device,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	assertNoRefusalWork("refused unknown rendition")
	if strings.Contains(deploy.logs(), dynamic) {
		t.Error("the operator log carries the requested rendition id")
	}

	// The original is held under the cap while the film's peak is; over it, the Play is refused.
	deploy.weighHeavy()
	wantRefused(t, "original under a data cap", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": h264Version, "renditionId": "original", "maxBitrate": 1_968_000, "device": device,
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	assertNoRefusalWork("refused original under cap")
	line = deploy.wantLogged("a Play was refused", map[string]any{
		"title": titleID, "version": h264Version, "reason": "data-cap-not-met",
		"cause": "the viewer chose a rendition that can't be held under their data cap",
	})
	deploy.wantFix(line)

	wantRefused(t, "a chosen re-encode the cap cannot hold", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": h264Version, "renditionId": "re-encoded-960x540", "maxBitrate": 1_968_000, "device": device,
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	assertNoRefusalWork("refused capped re-encode")

	var capped struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": h264Version, "renditionId": "re-encoded-640x360",
		"maxBitrate": 1_968_000, "device": device,
	}), http.StatusCreated, &capped)
	if capped.Delivery != "hls" {
		t.Errorf("capped chosen rendition delivery = %q, want hls", capped.Delivery)
	}
	if capped.RenditionID != "re-encoded-640x360" {
		t.Errorf("capped chosen renditionId = %q, want re-encoded-640x360", capped.RenditionID)
	}
	same(t, "capped chosen picture", capped.How.Picture,
		`{"sent":"re-encoded","codec":"h264","width":640,"height":360,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation","filmCodec":"h264","filmWidth":1280,"filmHeight":720}`)
	if !slices.Contains(capped.How.Why, "data-cap") {
		t.Errorf("capped chosen rendition why = %v, want data-cap", capped.How.Why)
	}
	if ended := deploy.end(deploy.credential, capped.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end capped playback: %d %s", ended.status, ended.body)
	}
}

// A copy whose keyframe index cannot be cut makes uncapped Play fall back to a
// same-size re-encode, both for an HLS-only device and for a track pick that
// needs HLS. That rendition is listed by getTitlePlayability and round-trips
// through renditionId with no substitution.
func TestUncappedPlayRenditionIsAlwaysOfferedAndAccepted(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Fallback Tide (2004).mp4": clip(t, ".mp4", "navy", 720),
		"Track Tide (2004).mp4": made(t, ".mp4",
			"-f", "lavfi", "-i", "color=c=teal:size=1280x720:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "sine=frequency=880:duration=2",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:a:0", "aac", "-c:a:1", "ac3",
			"-disposition:a:0", "default", "-disposition:a:1", "0"),
	})

	t.Run("missing keyframe index on an HLS-only device", func(t *testing.T) {
		inside := *deploy
		inside.t = t
		titleID := inside.filmID("Fallback Tide")
		version := inside.onlyVersion(titleID)
		inside.sql(`UPDATE readings SET keyframe_state = 'none', keyframes = '{}', dropped_keyframes = keyframes WHERE id = $1::uuid`, version.ID)
		device := with(mp4Browser(), "delivery", []string{"hls"})
		same(t, "HLS-only renditions without a keyframe index", inside.playability(titleID, device).entry(t, version.ID),
			playableRenditionsJSON(
				reencodedRenditionJSON(1280, 720, 1280, 720),
				reencodedRenditionJSON(960, 540, 1280, 720),
				reencodedRenditionJSON(640, 360, 1280, 720),
				reencodedRenditionJSON(426, 238, 1280, 720)))
		var automatic struct {
			converted
			RenditionID string `json:"renditionId"`
		}
		inside.decode(inside.play(inside.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "device": device,
		}), http.StatusCreated, &automatic)
		if automatic.RenditionID != "re-encoded-1280x720" {
			t.Errorf("automatic fallback renditionId = %q, want re-encoded-1280x720", automatic.RenditionID)
		}
		if ended := inside.end(inside.credential, automatic.ID); ended.status != http.StatusNoContent {
			t.Fatalf("end automatic playback: %d %s", ended.status, ended.body)
		}
		var explicit struct {
			converted
			RenditionID string `json:"renditionId"`
		}
		inside.decode(inside.play(inside.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "renditionId": "re-encoded-1280x720", "device": device,
		}), http.StatusCreated, &explicit)
		if explicit.RenditionID != "re-encoded-1280x720" {
			t.Errorf("round-tripped fallback renditionId = %q, want re-encoded-1280x720", explicit.RenditionID)
		}
		if ended := inside.end(inside.credential, explicit.ID); ended.status != http.StatusNoContent {
			t.Fatalf("end explicit playback: %d %s", ended.status, ended.body)
		}
	})

	t.Run("audio pick needing HLS without a keyframe index", func(t *testing.T) {
		inside := *deploy
		inside.t = t
		titleID := inside.filmID("Track Tide")
		version := inside.onlyVersion(titleID)
		var alternate string
		for _, track := range version.Tracks {
			if track.Kind == "audio" && !track.Default {
				alternate = track.ID
			}
		}
		if alternate == "" {
			t.Fatalf("the fixture has no alternate audio track: %+v", version.Tracks)
		}
		inside.sql(`UPDATE readings SET keyframe_state = 'none', keyframes = '{}', dropped_keyframes = keyframes WHERE id = $1::uuid`, version.ID)
		device := mp4Browser()
		renditions := playableRenditionMaps(t, inside.playability(titleID, device).entry(t, version.ID))
		if len(renditions) < 2 || renditions[0]["id"] != "original" || renditions[1]["id"] != "re-encoded-1280x720" {
			t.Fatalf("file-playable renditions without a keyframe index = %v, want original then the same-size HLS fallback", renditions)
		}
		var automatic struct {
			converted
			RenditionID string `json:"renditionId"`
		}
		inside.decode(inside.play(inside.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "audioTrackId": alternate, "device": device,
		}), http.StatusCreated, &automatic)
		if automatic.RenditionID != "re-encoded-1280x720" {
			t.Errorf("automatic audio-pick fallback renditionId = %q, want re-encoded-1280x720", automatic.RenditionID)
		}
		if ended := inside.end(inside.credential, automatic.ID); ended.status != http.StatusNoContent {
			t.Fatalf("end automatic playback: %d %s", ended.status, ended.body)
		}
		var explicit struct {
			converted
			RenditionID string `json:"renditionId"`
		}
		inside.decode(inside.play(inside.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "audioTrackId": alternate,
			"renditionId": "re-encoded-1280x720", "device": device,
		}), http.StatusCreated, &explicit)
		if explicit.RenditionID != "re-encoded-1280x720" {
			t.Errorf("round-tripped audio-pick fallback renditionId = %q, want re-encoded-1280x720", explicit.RenditionID)
		}
		if ended := inside.end(inside.credential, explicit.ID); ended.status != http.StatusNoContent {
			t.Fatalf("end explicit playback: %d %s", ended.status, ended.body)
		}
	})
}

// A rendition choice combines with audio and subtitle picks, original over HLS
// and its refusal without HLS, works without versionId, and malformed ids are
// refused without substitution.
func TestRenditionChoiceCombinesWithTrackPicksAndRejectsMalformedIDs(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Pick Tide (2004).mp4": made(t, ".mp4",
			"-f", "lavfi", "-i", "color=c=teal:size=1280x720:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "sine=frequency=880:duration=2",
			"-map", "0:v", "-map", "1:a", "-map", "2:a",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:a:0", "aac", "-c:a:1", "ac3",
			"-disposition:a:0", "default", "-disposition:a:1", "0"),
		"Sub Tide (2004).mkv": subtitled(t),
	})
	titleID := deploy.filmID("Pick Tide")
	version := deploy.onlyVersion(titleID)
	var alternate string
	for _, track := range version.Tracks {
		if track.Kind == "audio" && !track.Default {
			alternate = track.ID
		}
	}
	if alternate == "" {
		t.Fatalf("the fixture has no alternate audio track: %+v", version.Tracks)
	}
	device := mp4Browser()

	var originalHLS struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		RenditionID          string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": version.ID, "renditionId": "original",
		"audioTrackId": alternate, "device": device,
	}), http.StatusCreated, &originalHLS)
	if originalHLS.Delivery != "hls" || originalHLS.SelectedAudioTrackID != alternate {
		t.Errorf("original with audio pick = delivery %q selected %q, want hls with %q", originalHLS.Delivery, originalHLS.SelectedAudioTrackID, alternate)
	}
	if originalHLS.RenditionID != "original" || originalHLS.Delivery != "hls" {
		t.Errorf("original HLS renditionId=%q delivery=%q, want original hls", originalHLS.RenditionID, originalHLS.Delivery)
	}
	if ended := deploy.end(deploy.credential, originalHLS.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end original playback: %d %s", ended.status, ended.body)
	}

	fileOnly := with(mp4OnlyBrowser(), "audio", []map[string]any{{"codec": "aac", "maxChannels": 2}})
	wantRefused(t, "original with an audio pick that needs HLS on a file-only device",
		deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "renditionId": "original",
			"audioTrackId": alternate, "device": fileOnly,
		}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")

	var chosenWithAudio struct {
		converted
		SelectedAudioTrackID string `json:"selectedAudioTrackId"`
		RenditionID          string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "renditionId": "re-encoded-640x360", "audioTrackId": alternate, "device": device,
	}), http.StatusCreated, &chosenWithAudio)
	if chosenWithAudio.VersionID != version.ID || chosenWithAudio.SelectedAudioTrackID != alternate {
		t.Errorf("chosen rendition without versionId = version %q selected %q, want %q and %q",
			chosenWithAudio.VersionID, chosenWithAudio.SelectedAudioTrackID, version.ID, alternate)
	}
	if chosenWithAudio.RenditionID != "re-encoded-640x360" {
		t.Errorf("chosen rendition with audio pick renditionId = %q, want re-encoded-640x360", chosenWithAudio.RenditionID)
	}
	if ended := deploy.end(deploy.credential, chosenWithAudio.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end chosen playback: %d %s", ended.status, ended.body)
	}

	subTitle := deploy.filmID("Sub Tide")
	subVersion := deploy.onlyVersion(subTitle)
	var subtitle string
	for _, track := range subVersion.Tracks {
		if track.Kind == "subtitle" {
			subtitle = track.ID
			break
		}
	}
	if subtitle == "" {
		t.Fatalf("the fixture has no subtitle track: %+v", subVersion.Tracks)
	}
	var chosenWithSubtitle struct {
		converted
		SelectedSubtitleTrackID string           `json:"selectedSubtitleTrackId"`
		Subtitles               []map[string]any `json:"subtitles"`
		RenditionID             string           `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": subTitle, "versionId": subVersion.ID, "renditionId": "original",
		"subtitleTrackId": subtitle, "device": device,
	}), http.StatusCreated, &chosenWithSubtitle)
	if chosenWithSubtitle.Delivery != "hls" || chosenWithSubtitle.SelectedSubtitleTrackID != subtitle {
		t.Errorf("original with subtitle pick = delivery %q selected %q, want hls with %q",
			chosenWithSubtitle.Delivery, chosenWithSubtitle.SelectedSubtitleTrackID, subtitle)
	}
	if chosenWithSubtitle.RenditionID != "original" || chosenWithSubtitle.Delivery != "hls" {
		t.Errorf("original with subtitle renditionId=%q delivery=%q, want original hls", chosenWithSubtitle.RenditionID, chosenWithSubtitle.Delivery)
	}
	if ended := deploy.end(deploy.credential, chosenWithSubtitle.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end subtitle playback: %d %s", ended.status, ended.body)
	}

	for _, bad := range []string{"", "ORIGINAL", " original "} {
		wantRefused(t, "malformed rendition id "+bad, deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "versionId": version.ID, "renditionId": bad, "device": device,
		}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	}
	wantRefused(t, "a numeric rendition id", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": version.ID, "renditionId": 5, "device": device,
	}), http.StatusBadRequest, "invalid-request", "update-app")
}

// Without versionId an explicit rendition is chosen among versions offering
// it by the order Play uses with no rendition, by the picture each would
// deliver, and with versionId that version is pinned. A rendition no version
// offers is refused, not swapped for another.
func TestRenditionWithoutVersionChoosesAmongOfferingVersions(t *testing.T) {
	deploy := started(t, map[string][]byte{"Select Tide (2004)/Select Tide (2004) - 720p.mp4": clip(t, ".mp4", "green", 720)})
	titleID := deploy.filmID("Select Tide")
	small := deploy.onlyVersion(titleID).ID
	// A later scan lists its film later: one scan gives its films no order.
	deploy.put("Select Tide (2004)/Select Tide (2004) - 1080p.mp4", clip(t, ".mp4", "navy", 1080))
	deploy.rescan()
	big := deploy.versionOfHeight(titleID, 1080)
	if listed := versionIDs(deploy.versions(titleID)); !slices.Equal(listed, []string{small, big}) {
		t.Fatalf("the title lists %v, want the 720p version %s, then the 1080p version %s", listed, small, big)
	}
	device := mp4Browser()

	var chosen struct {
		converted
		RenditionID string `json:"renditionId"`
	}
	// Both would deliver the same 640x360 picture, whatever size their film is.
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "renditionId": "re-encoded-640x360", "device": device,
	}), http.StatusCreated, &chosen)
	if chosen.VersionID != small {
		t.Errorf("an equal re-encode without versionId played %s, want the version listed first, %s", chosen.VersionID, small)
	}
	if chosen.RenditionID != "re-encoded-640x360" {
		t.Errorf("chosen first listed version renditionId = %q, want re-encoded-640x360", chosen.RenditionID)
	}
	if ended := deploy.end(deploy.credential, chosen.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end chosen playback: %d %s", ended.status, ended.body)
	}

	// The film's own picture is larger from the 1080p version, which plays it as it is.
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "renditionId": "original", "device": device,
	}), http.StatusCreated, &chosen)
	if chosen.VersionID != big {
		t.Errorf("original without versionId played %s, want the larger picture, %s", chosen.VersionID, big)
	}
	if chosen.RenditionID != "original" || chosen.Delivery != "file" {
		t.Errorf("chosen larger original renditionId=%q delivery=%q, want original file", chosen.RenditionID, chosen.Delivery)
	}
	if ended := deploy.end(deploy.credential, chosen.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end original playback: %d %s", ended.status, ended.body)
	}

	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": big, "renditionId": "re-encoded-640x360", "device": device,
	}), http.StatusCreated, &chosen)
	if chosen.VersionID != big {
		t.Errorf("rendition with versionId played %s, want %s", chosen.VersionID, big)
	}
	if chosen.RenditionID != "re-encoded-640x360" {
		t.Errorf("chosen pinned version renditionId = %q, want re-encoded-640x360", chosen.RenditionID)
	}
	if ended := deploy.end(deploy.credential, chosen.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end pinned playback: %d %s", ended.status, ended.body)
	}

	// Neither film is larger than a 1920x1080 re-encode, so no version offers it.
	wantRefused(t, "a rendition no version offers", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "renditionId": "re-encoded-1920x1080", "device": device,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
}

// A refused explicit rendition on one version leaves another version's
// prepared rendition untouched.
func TestRefusedExplicitRenditionLeavesOtherVersionsPreparedRenditionAlone(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Touch Tide (2004)/Touch Tide (2004) - 1080p.mp4": clip(t, ".mp4", "navy", 1080),
		"Touch Tide (2004)/Touch Tide (2004) - 2160p.mp4": uhd(t, "teal", 9, true),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)
	deploy.worker.Terminate()
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	before := deploy.text("SELECT string_agg(kept_at::text, ',' ORDER BY spec_hash) FROM prepared_renditions")

	titleID := deploy.filmID("Touch Tide")
	version := deploy.versionOfHeight(titleID, 1080)
	wantRefused(t, "an unoffered rendition on the 1080p version",
		deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "versionId": version, "renditionId": "re-encoded-1920x1080", "device": mp4Browser(),
		}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	after := deploy.text("SELECT string_agg(kept_at::text, ',' ORDER BY spec_hash) FROM prepared_renditions")
	if after != before {
		t.Errorf("the refused Play changed another version's prepared rendition kept_at from %s to %s", before, after)
	}
}
