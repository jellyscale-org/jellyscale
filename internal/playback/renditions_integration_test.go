//go:build integration

package playback_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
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
		} `json:"how"`
		Rendition map[string]any `json:"rendition"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": version.ID, "renditionId": "re-encoded-640x360", "device": device,
	}), http.StatusCreated, &chosen)
	if chosen.Delivery != "hls" || !hlsLink.MatchString(chosen.Link) {
		t.Fatalf("chosen rendition played %s %q, want an HLS stream", chosen.Delivery, chosen.Link)
	}
	same(t, "chosen rendition", chosen.Rendition, reencodedRenditionJSON(640, 360, 1280, 720))
	same(t, "chosen picture", chosen.How.Picture,
		`{"sent":"re-encoded","codec":"h264","width":640,"height":360,"hdr":"sdr","shown":"sdr","filmCodec":"h264","filmWidth":1280,"filmHeight":720}`)
	same(t, "rendition picture matches how.picture", chosen.Rendition["picture"], asJSON(t, chosen.How.Picture))
	if chosen.Rendition["delivery"] != chosen.Delivery {
		t.Errorf("rendition delivery %v does not match delivery %s", chosen.Rendition["delivery"], chosen.Delivery)
	}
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
				ID        string         `json:"id"`
				Delivery  string         `json:"delivery"`
				Rendition map[string]any `json:"rendition"`
			}
			deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
			if got.Delivery != "file" {
				t.Errorf("delivery = %q, want file", got.Delivery)
			}
			same(t, "delivered rendition", got.Rendition, originalRenditionJSON("file", "h264", 1280, 720))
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
		"Strict Tide (2004) - 1080p.mp4": hdr1080(t, "navy", 3),
		"Strict Tide (2004) - 720p.mp4":  clip(t, ".mp4", "green", 720),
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
		picture["hdr"] != "hdr10" || picture["shown"] != "sdr" ||
		picture["filmCodec"] != "hevc" || picture["filmWidth"] != float64(1920) || picture["filmHeight"] != float64(1080) {
		t.Errorf("HDR 1080p rendition picture = %v, want h264 1920x1080 sdr from hevc hdr10 1920x1080", picture)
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
		Rendition map[string]any `json:"rendition"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": h264Version, "renditionId": "re-encoded-640x360",
		"maxBitrate": 1_968_000, "device": device,
	}), http.StatusCreated, &capped)
	if capped.Delivery != "hls" {
		t.Errorf("capped chosen rendition delivery = %q, want hls", capped.Delivery)
	}
	same(t, "capped chosen rendition", capped.Rendition, reencodedRenditionJSON(640, 360, 1280, 720))
	same(t, "capped chosen picture", capped.How.Picture,
		`{"sent":"re-encoded","codec":"h264","width":640,"height":360,"hdr":"sdr","shown":"sdr","filmCodec":"h264","filmWidth":1280,"filmHeight":720}`)
	if !slices.Contains(capped.How.Why, "data-cap") {
		t.Errorf("capped chosen rendition why = %v, want data-cap", capped.How.Why)
	}
	if ended := deploy.end(deploy.credential, capped.ID); ended.status != http.StatusNoContent {
		t.Fatalf("end capped playback: %d %s", ended.status, ended.body)
	}
}
