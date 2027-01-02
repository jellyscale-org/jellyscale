//go:build integration

package playback_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

func hdrFixture(t *testing.T, film testenv.HDRFilm) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hdr.mp4")
	if err := testenv.MakeHDRFilm(path, film); err != nil {
		t.Fatalf("MakeHDRFilm(%+v): %v", film, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func hdr10BitSDR(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p10le",
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1",
		"-x265-params", "keyint=48:log-level=error:colorprim=bt709:colormatrix=bt709:transfer=bt709",
		"-c:a", "aac")
}

// hlsHDRDevice declares HLS-only playback with HEVC Main 10, AV1 Main (for the
// given HDR ranges), and H.264 High SDR. Omitting "file" and using a different
// codec or missing keyframes forces re-encoding when needed; passing copyable
// ranges lets us test both explicit picks and automatic SDR fallback cleanly.
func hlsHDRDevice(codecs ...map[string]any) map[string]any {
	return map[string]any{
		"delivery":   []string{"hls"},
		"file":       map[string]any{"containers": []string{}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"video":      codecs,
		"audio":      []map[string]any{{"codec": "aac", "maxChannels": 2}},
		"cannotPlay": []any{},
	}
}

func capVideo(codec string, profiles []string, maxLevel, maxW, maxH int, ranges ...string) map[string]any {
	return map[string]any{
		"codec": codec, "profiles": profiles, "maxLevel": maxLevel,
		"maxWidth": maxW, "maxHeight": maxH, "maxFrameRate": 60,
		"interlaced": false, "ranges": ranges, "dolbyVisionProfiles": []int{},
	}
}

// Explicit 10-bit HDR rendition picks deliver real 10-bit HEVC/AV1 PQ/HLG
// streams matching the published rendition id and rangePreservation, honour
// the 4 bpp/s data-cap ceiling, write plan revision 11 (and reject a later one
// with WaitAgain), exclude 10-bit SDR and DV profile 5, and automatic Play
// picks 10-bit HDR on capable devices while staying H.264 SDR on SDR-only
// devices.
func TestExplicitHDRRenditionDeliveryCapsRangeAndPlanRevision(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"PQ Tide (2020).mp4":    hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"HLG Tide (2020).mp4":   hdrFixture(t, testenv.HDRFilm{Base: "hlg", Seconds: 4}),
		"Plus Tide (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 4}),
		"DV81 Tide (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 4}),
		"DV84 Tide (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "hlg", DVProfile: 8, DVCompat: 4, Seconds: 4}),
		"SDR10 Tide (2020).mp4": hdr10BitSDR(t),
		"DV5 Tide (2020).mp4":   hdrFixture(t, testenv.HDRFilm{Base: "pq", DVProfile: 5, DVCompat: 0, Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16}))

	// Clear keyframes on every film so the HLS-only device cannot copy and must
	// re-encode, exposing the same-size 640x360 HDR and SDR renditions directly.
	deploy.sql("UPDATE readings SET keyframes = NULL")

	fullDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10", "hlg"),
		capVideo("av1", []string{"main"}, 13, 1920, 1080, "hdr10", "hlg"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	hevcOnly := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)

	// 10-bit BT.709 SDR and Dolby Vision profile 5 never offer HDR renditions.
	for _, title := range []string{"SDR10 Tide", "DV5 Tide"} {
		titleID := deploy.filmID(title)
		versionID := deploy.onlyVersion(titleID).ID
		entry := deploy.playability(titleID, fullDevice).entry(t, versionID)
		if entry["playable"] == true {
			for _, r := range playableRenditionMaps(t, entry) {
				pic, _ := r["picture"].(map[string]any)
				if pic["sent"] == "re-encoded" && pic["shown"] != "sdr" {
					t.Errorf("%s offered HDR re-encode rendition %v", title, r)
				}
			}
		}
	}

	// Play explicit HEVC PQ, AV1 PQ, HEVC HLG, HDR10+, DV 8.1, and DV 8.4 picks
	// and check rangePreservation and real encoded media properties.
	for _, tc := range []struct {
		title            string
		renditionID      string
		wantCodec        string
		wantShown        string
		wantTransfer     string
		wantPreservation string
		wantPlaylist     string
		probeMedia       bool
	}{
		{"PQ Tide", "re-encoded-hevc-hdr10-640x360", "hevc", "hdr10", "smpte2084", "full-preservation", "VIDEO-RANGE=PQ", true},
		{"PQ Tide", "re-encoded-av1-hdr10-640x360", "av1", "hdr10", "smpte2084", "full-preservation", "VIDEO-RANGE=PQ", true},
		{"HLG Tide", "re-encoded-hevc-hlg-640x360", "hevc", "hlg", "arib-std-b67", "full-preservation", "VIDEO-RANGE=HLG", true},
		{"Plus Tide", "re-encoded-hevc-hdr10-640x360", "hevc", "hdr10", "smpte2084", "base-layer-preservation", "VIDEO-RANGE=PQ", false},
		{"DV81 Tide", "re-encoded-hevc-hdr10-640x360", "hevc", "hdr10", "smpte2084", "base-layer-preservation", "VIDEO-RANGE=PQ", false},
		{"DV84 Tide", "re-encoded-hevc-hlg-640x360", "hevc", "hlg", "arib-std-b67", "base-layer-preservation", "VIDEO-RANGE=HLG", false},
	} {
		t.Run(tc.title+"/"+tc.renditionID, func(t *testing.T) {
			titleID := deploy.filmID(tc.title)
			versionID := deploy.onlyVersion(titleID).ID
			var got struct {
				converted
				How struct {
					Picture map[string]any `json:"picture"`
					Why     []string       `json:"why"`
				} `json:"how"`
				RenditionID string `json:"renditionId"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{
				"titleId": titleID, "versionId": versionID, "renditionId": tc.renditionID, "device": fullDevice,
			}), http.StatusCreated, &got)
			if got.RenditionID != tc.renditionID {
				t.Errorf("rendition id = %v, want %s", got.RenditionID, tc.renditionID)
			}
			if got.How.Picture["sent"] != "re-encoded" || got.How.Picture["codec"] != tc.wantCodec ||
				got.How.Picture["shown"] != tc.wantShown || got.How.Picture["rangePreservation"] != tc.wantPreservation {
				t.Errorf("how.picture = %v, want codec=%s shown=%s rangePreservation=%s",
					got.How.Picture, tc.wantCodec, tc.wantShown, tc.wantPreservation)
			}
			// how.picture is the single authoritative delivered picture object.
			if slices.Contains(got.How.Why, "standard-range") {
				t.Errorf("HDR re-encode unexpectedly reported standard-range in why: %v", got.How.Why)
			}
			if !slices.Contains(got.How.Why, "rendition-chosen") {
				t.Errorf("HDR re-encode missing rendition-chosen in why: %v", got.How.Why)
			}
			// Separate picture and sound make this a revision 11 plan.
			if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, got.ID); rev != 11 {
				t.Errorf("HDR plan revision = %d, want 11", rev)
			}
			master := fetch(t, deploy.base, got.Link, nil)
			if master.status != http.StatusOK || !strings.Contains(string(master.body), tc.wantPlaylist) ||
				strings.Contains(string(master.body), "SUPPLEMENTAL-CODECS") {
				t.Errorf("master playlist = %d %s, want %s without SUPPLEMENTAL-CODECS", master.status, master.body, tc.wantPlaylist)
			}
			if tc.probeMedia {
				whole := deploy.whole(got.converted)
				gotMedia := probed(t, whole, "v:0", "stream=codec_name,pix_fmt,color_transfer")
				wantMedia := tc.wantCodec + ",yuv420p10le," + tc.wantTransfer
				if gotMedia != wantMedia {
					t.Errorf("probed stream = %q, want %q", gotMedia, wantMedia)
				}
			}
			deploy.end(deploy.credential, got.ID)
		})
	}

	// Automatic Play (no renditionId) chooses 10-bit AV1 HDR10 on a device
	// declaring both AV1 and HEVC HDR10, while an SDR-only
	// device gets H.264 SDR.
	pqTitle := deploy.filmID("PQ Tide")
	pqVersion := deploy.onlyVersion(pqTitle).ID
	var auto struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "device": fullDevice,
	}), http.StatusCreated, &auto)
	if auto.RenditionID != "re-encoded-av1-hdr10-640x360" || auto.How.Picture["codec"] != "av1" ||
		auto.How.Picture["shown"] != "hdr10" || auto.How.Picture["rangePreservation"] != "full-preservation" {
		t.Errorf("automatic Play on HDR device = rendition=%v picture=%v, want av1 hdr10 full-preservation", auto.RenditionID, auto.How.Picture)
	}
	if slices.Contains(auto.How.Why, "standard-range") || slices.Contains(auto.How.Why, "rendition-chosen") {
		t.Errorf("automatic HDR Play unexpected why: %v", auto.How.Why)
	}
	if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, auto.ID); rev != 11 {
		t.Errorf("automatic HDR plan revision = %d, want 11", rev)
	}
	deploy.end(deploy.credential, auto.ID)

	sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	var autoSDR struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "device": sdrOnly,
	}), http.StatusCreated, &autoSDR)
	if autoSDR.RenditionID != "re-encoded-640x360" || autoSDR.How.Picture["codec"] != "h264" ||
		autoSDR.How.Picture["shown"] != "sdr" || autoSDR.How.Picture["rangePreservation"] != "range-conversion" {
		t.Errorf("automatic Play on SDR-only device = rendition=%v picture=%v", autoSDR.RenditionID, autoSDR.How.Picture)
	}
	if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, autoSDR.ID); rev != 11 {
		t.Errorf("SDR plan revision = %d, want 11", rev)
	}
	deploy.end(deploy.credential, autoSDR.ID)

	// Explicit AV1 HDR pick on an HEVC-only device refuses rendition-unavailable without substituting HEVC or SDR.
	wantRefused(t, "AV1 HDR on HEVC-only device", deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "renditionId": "re-encoded-av1-hdr10-640x360", "device": hevcOnly,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")

	// 640x360 HDR ceiling = (640*360*4 + 192000)*1.25 = 1,392,000 bps (vs SDR 1,968,000).
	wantRefused(t, "640x360 HDR under 1,391,999 cap", deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "renditionId": "re-encoded-hevc-hdr10-640x360",
		"maxBitrate": 1_391_999, "device": fullDevice,
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")

	var cappedHDR struct {
		converted
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "renditionId": "re-encoded-hevc-hdr10-640x360",
		"maxBitrate": 1_392_000, "device": fullDevice,
	}), http.StatusCreated, &cappedHDR)
	if cappedHDR.RenditionID != "re-encoded-hevc-hdr10-640x360" {
		t.Errorf("capped HDR rendition = %v", cappedHDR.RenditionID)
	}
	// A stored plan of a revision later than planRevision answers 503 WaitAgain on OpenLink.
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{revision}', to_jsonb($2::int)) WHERE id = $1::uuid`, cappedHDR.ID, playbacks.PlanRevision+1)
	if got := fetch(t, deploy.base, cappedHDR.Link, nil); got.status != http.StatusServiceUnavailable {
		t.Errorf("fetching a plan of a later revision = %d %s, want 503 WaitAgain", got.status, got.body)
	}
	deploy.end(deploy.credential, cappedHDR.ID)
}

// With prepare = 1080p enabled (both ready and on-demand), an explicit HDR
// pick delivers HDR or an admission refusal, never swaps to the prepared SDR
// rendition, and never calls SelectPreparedIn for it.
func TestExplicitHDRPickNeverSwapsToPreparedSDRRendition(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Prep HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16, sweepEvery: 300 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)

	// Backdate kept_at so we can prove SelectPreparedIn is not called by an explicit HDR pick.
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")

	titleID := deploy.filmID("Prep HDR")
	versionID := deploy.onlyVersion(titleID).ID
	// Use HLS-only device without copying (clear keyframes after prepare finished) so 640x360 HDR is offered.
	deploy.sql("UPDATE readings SET keyframes = NULL")
	device := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)

	var got struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": device,
	}), http.StatusCreated, &got)
	if got.How.Picture["codec"] != "hevc" || got.How.Picture["shown"] != "hdr10" ||
		got.RenditionID != "re-encoded-hevc-hdr10-640x360" {
		t.Errorf("explicit HDR pick with ready prepared SDR got picture=%v rendition=%v", got.How.Picture, got.RenditionID)
	}
	if deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 day'`) != 0 {
		t.Error("explicit HDR pick refreshed prepared SDR rendition kept_at")
	}
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Prepared')::boolean, false)`, got.ID) != 0 {
		t.Error("explicit HDR pick stored a Prepared spec")
	}
	deploy.end(deploy.credential, got.ID)

	// On-demand prepared path (unready prepared_renditions): delete the prepared row and repeat.
	deploy.sql("DELETE FROM prepared_renditions")
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": device,
	}), http.StatusCreated, &got)
	if got.How.Picture["codec"] != "hevc" || got.How.Picture["shown"] != "hdr10" {
		t.Errorf("explicit HDR pick with unready prepared SDR got picture=%v", got.How.Picture)
	}
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Prepared')::boolean, false)`, got.ID) != 0 {
		t.Error("explicit HDR pick triggered on-demand prepared SDR spec")
	}
	deploy.end(deploy.credential, got.ID)

	// Even when a ready prepared SDR rendition exists and the worker is too small
	// to hold the explicit HEVC HDR pick (4.2 cores), Play refuses machines-too-slow
	// rather than silently substituting the prepared SDR rendition.
	slowDeploy := started(t, map[string][]byte{
		"Slow Prep HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, sweepEvery: 300 * time.Millisecond}), preparing)
	slowDeploy.waitForPrepared(2)
	slowDeploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	slowDeploy.sql("UPDATE readings SET keyframes = NULL")
	slowTitle := slowDeploy.filmID("Slow Prep HDR")
	slowVersion := slowDeploy.onlyVersion(slowTitle).ID
	wantRefused(t, "explicit HDR pick refused on slow worker despite ready prepared SDR",
		slowDeploy.play(slowDeploy.credential, map[string]any{
			"titleId": slowTitle, "versionId": slowVersion, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": device,
		}), http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	if slowDeploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 day'`) != 0 {
		t.Error("refused explicit HDR pick refreshed prepared SDR rendition kept_at")
	}
}

// Failure memory is attributed per re-encode picture kind across both
// Play and getTitlePlayability, including bare "re-encoded" reports, expired
// (>7 days) bare reports, and per-kind 10-second progress history rules.
func TestHDRAndSDRFailureMemoryAreIsolatedPerPictureKind(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Memory Tide (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 20}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16}))
	deploy.sql("UPDATE readings SET keyframes = NULL")

	titleID := deploy.filmID("Memory Tide")
	versionID := deploy.onlyVersion(titleID).ID
	baseDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	bareFailed := with(baseDevice, "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil, "picture": "re-encoded"}})
	historyFailed := with(baseDevice, "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil}})

	hasID := func(cred string, dev map[string]any, wantID string) bool {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, deploy.base+"/api/v1/titles/"+titleID+"/playability",
			strings.NewReader(asJSON(t, map[string]any{"device": dev})))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cred)
		res := do(t, req)
		var body playabilityAnswer
		deploy.decode(res, http.StatusOK, &body)
		for _, v := range body.Versions {
			if v.ID == versionID && v.PlayableHere["playable"] == true {
				for _, r := range playableRenditionMaps(t, v.PlayableHere) {
					if r["id"] == wantID {
						return true
					}
				}
			}
		}
		return false
	}

	// (a) Device 1 fails on HEVC HDR10 -> bare "re-encoded" withholds HEVC HDR10, keeps SDR offered and playable.
	dev1 := deploy.credential
	hdrPlay := deploy.playedConverted(map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": baseDevice,
	})
	deploy.report(dev1, hdrPlay.ID, hdrPlay.StartMs)
	deploy.end(dev1, hdrPlay.ID)

	if hasID(dev1, bareFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("HEVC HDR10 still listed after failing on HDR")
	}
	if !hasID(dev1, bareFailed, "re-encoded-640x360") {
		t.Error("H.264 SDR withheld after failing only on HDR")
	}
	wantRefused(t, "HDR pick after HDR failed", deploy.play(dev1, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": bareFailed,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")

	// (b) Same device then tries SDR and fails too under the same bare entry -> both withheld, never alternates.
	sdrPlay := deploy.playedConverted(map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-640x360", "device": bareFailed,
	})
	deploy.report(dev1, sdrPlay.ID, sdrPlay.StartMs)
	deploy.end(dev1, sdrPlay.ID)

	if hasID(dev1, bareFailed, "re-encoded-hevc-hdr10-640x360") || hasID(dev1, bareFailed, "re-encoded-640x360") {
		t.Error("re-encoded renditions still listed after both HDR and SDR failed")
	}
	wantRefused(t, "automatic Play after both HDR and SDR failed", deploy.play(dev1, map[string]any{
		"titleId": titleID, "versionId": versionID, "device": bareFailed,
	}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	// (c) Device 2 fails on SDR first -> SDR withheld, HEVC HDR10 stays offered and playable.
	dev2 := deploy.signIn()
	var sdr2 converted
	deploy.decode(deploy.play(dev2, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-640x360", "device": baseDevice,
	}), http.StatusCreated, &sdr2)
	deploy.report(dev2, sdr2.ID, sdr2.StartMs)
	deploy.end(dev2, sdr2.ID)

	if hasID(dev2, bareFailed, "re-encoded-640x360") {
		t.Error("H.264 SDR still listed after failing on SDR")
	}
	if !hasID(dev2, bareFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("HEVC HDR10 withheld after failing only on SDR")
	}
	var hdr2 converted
	deploy.decode(deploy.play(dev2, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": bareFailed,
	}), http.StatusCreated, &hdr2)
	deploy.end(dev2, hdr2.ID)

	// (d) Device 3 has no 7-day record (expired >7 days ago) with bare "re-encoded":
	// withholds HDR keeps while permitting one bounded compatible SDR fallback.
	dev3 := deploy.signIn()
	if hasID(dev3, bareFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("expired bare re-encoded report did not withhold HDR keep")
	}
	if !hasID(dev3, bareFailed, "re-encoded-640x360") {
		t.Error("expired bare re-encoded report did not permit compatible SDR fallback")
	}
	wantRefused(t, "HDR pick on expired bare report", deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": bareFailed,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	var sdr3 converted
	deploy.decode(deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-640x360", "device": bareFailed,
	}), http.StatusCreated, &sdr3)
	deploy.report(dev3, sdr3.ID, sdr3.StartMs)
	deploy.end(dev3, sdr3.ID)
	// Failing that bounded SDR fallback created fresh history preventing repeat
	// SDR attempts AND keeping HDR keeps withheld (never re-offering HDR).
	if hasID(dev3, bareFailed, "re-encoded-640x360") {
		t.Error("SDR still offered after bounded fallback failed")
	}
	if hasID(dev3, bareFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("HDR re-offered after bounded SDR fallback failed")
	}
	wantRefused(t, "HDR pick after bounded SDR fallback failed", deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": bareFailed,
	}), http.StatusUnprocessableEntity, "rendition-unavailable", "choose-another")
	wantRefused(t, "automatic Play after bounded SDR fallback failed", deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "device": bareFailed,
	}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	// After the app clears its old failure entry and a later normal playback
	// succeeds (boundedFallback = false), the older boundedFallback marker must
	// not stick: a fresh failure on SDR leaves HDR listed and playable.
	var hdr3ok converted
	deploy.decode(deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": baseDevice,
	}), http.StatusCreated, &hdr3ok)
	deploy.report(dev3, hdr3ok.ID, hdr3ok.StartMs+15_000)
	deploy.end(dev3, hdr3ok.ID)

	var sdr3fail converted
	deploy.decode(deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-640x360", "device": baseDevice,
	}), http.StatusCreated, &sdr3fail)
	deploy.report(dev3, sdr3fail.ID, sdr3fail.StartMs)
	deploy.end(dev3, sdr3fail.ID)

	if hasID(dev3, bareFailed, "re-encoded-640x360") {
		t.Error("SDR still offered after fresh normal SDR failure")
	}
	if !hasID(dev3, bareFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("older boundedFallback marker stuck and withheld HDR after a later normal playback succeeded")
	}
	var hdr3retry converted
	deploy.decode(deploy.play(dev3, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": bareFailed,
	}), http.StatusCreated, &hdr3retry)
	deploy.end(dev3, hdr3retry.ID)

	// (e) Device 4 tests the per-kind 10 s progress history rule (cannotPlay without picture).
	dev4 := deploy.signIn()
	var hdr4 converted
	deploy.decode(deploy.play(dev4, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": baseDevice,
	}), http.StatusCreated, &hdr4)
	deploy.report(dev4, hdr4.ID, hdr4.StartMs)
	deploy.end(dev4, hdr4.ID)

	if hasID(dev4, historyFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("HDR still listed under history rule after 0 s progress")
	}
	if !hasID(dev4, historyFailed, "re-encoded-640x360") {
		t.Error("SDR withheld under history rule when only HDR failed to progress")
	}

	// Once HDR progresses past 10 s, it is offered again.
	var hdr4ok converted
	deploy.decode(deploy.play(dev4, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": baseDevice,
	}), http.StatusCreated, &hdr4ok)
	deploy.report(dev4, hdr4ok.ID, hdr4ok.StartMs+15_000)
	deploy.end(dev4, hdr4ok.ID)

	if !hasID(dev4, historyFailed, "re-encoded-hevc-hdr10-640x360") {
		t.Error("HDR not restored under history rule after >10 s progress")
	}

	// Ensure no stray connections.
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
}

// A newer non-re-encode playback supersedes an older unprogressed re-encode
// under a bare version-level cannotPlay, and picture="as-it-is" on clean
// history leaves re-encodes untouched.
func TestNewerNonReencodeSupersedesStaleReencodeAndAsIsReportKeepsReencodes(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Supersede Tide (2020).mp4": clip(t, ".mp4", "navy", 720),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16}))

	titleID := deploy.filmID("Supersede Tide")
	versionID := deploy.onlyVersion(titleID).ID
	browser := mp4Browser()

	// Step 1: Start an explicit SDR re-encode and end it at 0 s (unprogressed).
	var reenc converted
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-640x360", "device": browser,
	}), http.StatusCreated, &reenc)
	deploy.report(deploy.credential, reenc.ID, reenc.StartMs)
	deploy.end(deploy.credential, reenc.ID)

	// Step 2: Play the original file (a newer non-re-encode playback on the same device & version).
	var orig struct {
		ID       string `json:"id"`
		Delivery string `json:"delivery"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "device": browser,
	}), http.StatusCreated, &orig)
	if orig.Delivery != "file" {
		t.Fatalf("expected original file playback, got %q", orig.Delivery)
	}
	deploy.end(deploy.credential, orig.ID)

	// Step 3: Report version-level cannotPlay with picture omitted on the same
	// SDR-only device; the newer non-re-encode supersedes the stale unprogressed
	// re-encode so automatic Play succeeds with a re-encode (201).
	named := with(browser, "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil}})
	var retried converted
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "device": named,
	}), http.StatusCreated, &retried)
	deploy.end(deploy.credential, retried.ID)

	// A fresh device with clean history reporting picture="as-it-is" keeps re-encodes untouched.
	dev2 := deploy.signIn()
	asIsFailed := with(browser, "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil, "picture": "as-it-is"}})
	req, err := http.NewRequest(http.MethodPost, deploy.base+"/api/v1/titles/"+titleID+"/playability",
		strings.NewReader(asJSON(t, map[string]any{"device": asIsFailed})))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+dev2)
	var body playabilityAnswer
	deploy.decode(do(t, req), http.StatusOK, &body)
	entry := body.entry(t, versionID)
	if entry["playable"] != true {
		t.Fatalf("playability with picture=as-it-is on clean history = %v, want playable", entry)
	}
	var got2 converted
	deploy.decode(deploy.play(dev2, map[string]any{
		"titleId": titleID, "versionId": versionID, "device": asIsFailed,
	}), http.StatusCreated, &got2)
	deploy.end(dev2, got2.ID)
}

// Automatic Play delivers 10-bit HDR (preferring AV1 over HEVC at equal size)
// for HDR10, HLG, HDR10+, DV 8.1, and DV 8.4, keeps 10-bit SDR and DV 8.2 on
// H.264 SDR, refuses DV 5, cascades AV1 -> HEVC -> H.264 SDR across failure
// memory, and cascades HEVC -> AV1 on NoWorkerHoldsIt before falling back to
// H.264 SDR.
func TestAutomaticHDRSelectionAndMultiCodecCascade(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"PQ Auto (2020).mp4":    hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"HLG Auto (2020).mp4":   hdrFixture(t, testenv.HDRFilm{Base: "hlg", Seconds: 4}),
		"Plus Auto (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 4}),
		"DV81 Auto (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 4}),
		"DV84 Auto (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "hlg", DVProfile: 8, DVCompat: 4, Seconds: 4}),
		"DV82 Auto (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "sdr", DVProfile: 8, DVCompat: 2, Seconds: 4}),
		"SDR10 Auto (2020).mp4": hdr10BitSDR(t),
		"DV5 Auto (2020).mp4":   hdrFixture(t, testenv.HDRFilm{Base: "pq", DVProfile: 5, DVCompat: 0, Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16}))
	deploy.sql("UPDATE readings SET keyframes = NULL")

	fullDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10", "hlg"),
		capVideo("av1", []string{"main"}, 13, 1920, 1080, "hdr10", "hlg"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)

	type autoAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}

	for _, tc := range []struct {
		title            string
		wantRendition    string
		wantCodec        string
		wantShown        string
		wantPreservation string
		wantTransfer     string
		probeMedia       bool
	}{
		{"PQ Auto", "re-encoded-av1-hdr10-640x360", "av1", "hdr10", "full-preservation", "smpte2084", true},
		{"HLG Auto", "re-encoded-av1-hlg-640x360", "av1", "hlg", "full-preservation", "arib-std-b67", true},
		{"Plus Auto", "re-encoded-av1-hdr10-640x360", "av1", "hdr10", "base-layer-preservation", "smpte2084", false},
		{"DV81 Auto", "re-encoded-av1-hdr10-640x360", "av1", "hdr10", "base-layer-preservation", "smpte2084", false},
		{"DV84 Auto", "re-encoded-av1-hlg-640x360", "av1", "hlg", "base-layer-preservation", "arib-std-b67", false},
		{"DV82 Auto", "re-encoded-640x360", "h264", "sdr", "base-layer-preservation", "", false},
		{"SDR10 Auto", "re-encoded-640x360", "h264", "sdr", "full-preservation", "", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			titleID := deploy.filmID(tc.title)
			versionID := deploy.onlyVersion(titleID).ID
			var got autoAnswer
			deploy.decode(deploy.play(deploy.credential, map[string]any{
				"titleId": titleID, "device": fullDevice,
			}), http.StatusCreated, &got)
			if got.RenditionID != tc.wantRendition || got.How.Picture["codec"] != tc.wantCodec ||
				got.How.Picture["shown"] != tc.wantShown || got.How.Picture["rangePreservation"] != tc.wantPreservation {
				t.Errorf("got rendition=%v picture=%v, want %s %s %s %s",
					got.RenditionID, got.How.Picture, tc.wantRendition, tc.wantCodec, tc.wantShown, tc.wantPreservation)
			}
			offered := playableRenditionMaps(t, deploy.playability(titleID, fullDevice).entry(t, versionID))
			if len(offered) == 0 {
				t.Fatal("playability returned no renditions")
			}
			if got.RenditionID != fmt.Sprint(offered[0]["id"]) {
				t.Errorf("automatic Play renditionId=%q, want %v", got.RenditionID, offered[0]["id"])
			}
			same(t, "automatic Play how.picture matches first offered rendition", got.How.Picture, asJSON(t, offered[0]["picture"]))
			if tc.probeMedia {
				whole := deploy.whole(got.converted)
				if media := probed(t, whole, "v:0", "stream=codec_name,pix_fmt,color_transfer"); media != tc.wantCodec+",yuv420p10le,"+tc.wantTransfer {
					t.Errorf("probed stream = %q, want %s,yuv420p10le,%s", media, tc.wantCodec, tc.wantTransfer)
				}
			}
			deploy.end(deploy.credential, got.ID)
		})
	}

	// DV profile 5 is never re-encoded automatically.
	wantRefused(t, "DV 5 automatic Play", deploy.play(deploy.credential, map[string]any{
		"titleId": deploy.filmID("DV5 Auto"), "device": fullDevice,
	}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	// Multi-codec failure-memory cascade on automatic Play: AV1 fails -> HEVC
	// HDR10 -> HEVC fails -> H.264 SDR -> SDR fails -> device-cannot-play.
	pqTitle := deploy.filmID("PQ Auto")
	pqVersion := deploy.onlyVersion(pqTitle).ID
	cascadeCred := deploy.signIn()
	bareFailed := with(fullDevice, "cannotPlay", []map[string]any{{"versionId": pqVersion, "trackId": nil, "picture": "re-encoded"}})

	var step1 autoAnswer
	deploy.decode(deploy.play(cascadeCred, map[string]any{"titleId": pqTitle, "device": fullDevice}), http.StatusCreated, &step1)
	if step1.How.Picture["codec"] != "av1" || step1.How.Picture["shown"] != "hdr10" {
		t.Fatalf("step 1 = %v, want av1 hdr10", step1.How.Picture)
	}
	deploy.report(cascadeCred, step1.ID, step1.StartMs)
	deploy.end(cascadeCred, step1.ID)

	var step2 autoAnswer
	deploy.decode(deploy.play(cascadeCred, map[string]any{"titleId": pqTitle, "device": bareFailed}), http.StatusCreated, &step2)
	if step2.How.Picture["codec"] != "hevc" || step2.How.Picture["shown"] != "hdr10" ||
		step2.RenditionID != "re-encoded-hevc-hdr10-640x360" {
		t.Fatalf("step 2 after AV1 failure = %v (%v), want hevc hdr10", step2.How.Picture, step2.RenditionID)
	}
	deploy.report(cascadeCred, step2.ID, step2.StartMs)
	deploy.end(cascadeCred, step2.ID)

	var step3 autoAnswer
	deploy.decode(deploy.play(cascadeCred, map[string]any{"titleId": pqTitle, "device": bareFailed}), http.StatusCreated, &step3)
	if step3.How.Picture["codec"] != "h264" || step3.How.Picture["shown"] != "sdr" ||
		step3.How.Picture["rangePreservation"] != "range-conversion" ||
		step3.RenditionID != "re-encoded-640x360" {
		t.Fatalf("step 3 after AV1+HEVC failure = %v (%v), want h264 sdr", step3.How.Picture, step3.RenditionID)
	}
	if slices.Contains(step3.How.Why, "machines-too-slow") {
		t.Errorf("failure-memory SDR fallback unexpectedly included machines-too-slow: %v", step3.How.Why)
	}
	deploy.report(cascadeCred, step3.ID, step3.StartMs)
	deploy.end(cascadeCred, step3.ID)

	wantRefused(t, "step 4 after AV1+HEVC+SDR all failed", deploy.play(cascadeCred, map[string]any{
		"titleId": pqTitle, "device": bareFailed,
	}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")

	// Multi-codec admission cascade: on a 3-core worker, HEVC 640x360 (4.2 cores)
	// gets NoWorkerHoldsIt && !Joining and cascades to AV1 426x238 (1.8 cores)
	// before falling back to H.264 SDR.
	midDeploy := started(t, map[string][]byte{
		"Mid Cascade (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 3, maxProcs: 8}))
	midDeploy.sql("UPDATE readings SET keyframes = NULL")
	hevcBiggerAV1Smaller := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 640, 360, "hdr10"),
		capVideo("av1", []string{"main"}, 13, 426, 240, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 640, 360, "sdr"),
	)
	var mid autoAnswer
	midDeploy.decode(midDeploy.play(midDeploy.credential, map[string]any{
		"titleId": midDeploy.filmID("Mid Cascade"), "device": hevcBiggerAV1Smaller,
	}), http.StatusCreated, &mid)
	if mid.How.Picture["codec"] != "av1" || mid.How.Picture["shown"] != "hdr10" ||
		mid.RenditionID != "re-encoded-av1-hdr10-426x238" {
		t.Errorf("3-core admission cascade = %v (%v), want av1 hdr10 426x238", mid.How.Picture, mid.RenditionID)
	}
	if slices.Contains(mid.How.Why, "standard-range") || slices.Contains(mid.How.Why, "machines-too-slow") {
		t.Errorf("HDR-to-HDR admission cascade unexpected why: %v", mid.How.Why)
	}
	midDeploy.end(midDeploy.credential, mid.ID)
}

// Prepared SDR vs live HDR and admission fallback boundaries:
//   - An admitted live 10-bit HDR keep wins over a ready prepared SDR rendition
//     without touching prepared_renditions.kept_at.
//   - On NoWorkerHoldsIt && !Joining, automatic Play falls back to ready
//     prepared SDR (or admitted live SDR) disclosing range-conversion and
//     standard-range + machines-too-slow, while explicit HDR picks stay strict.
//   - Joining workers and cluster-full MachinesBusy stay truthful (never
//     silently downgraded to SDR).
//   - Multi-version titles prefer another version's admitted HDR keep over
//     downgrading the first version to SDR.
func TestAutomaticHDRPreparedSDRAndAdmissionFallbackBoundaries(t *testing.T) {
	hevcDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type playAnswer struct {
		converted
		VersionID string `json:"versionId"`
		How       struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}

	// 1. Ready prepared SDR + fast worker: live 10-bit HDR wins and does not touch kept_at.
	fastPrep := started(t, map[string][]byte{
		"Prep Auto (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16, sweepEvery: 300 * time.Millisecond}), preparing)
	fastPrep.waitForPrepared(2)
	fastPrep.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	fastPrep.sql("UPDATE readings SET keyframes = NULL")

	var liveWins playAnswer
	fastPrep.decode(fastPrep.play(fastPrep.credential, map[string]any{
		"titleId": fastPrep.filmID("Prep Auto"), "device": hevcDevice,
	}), http.StatusCreated, &liveWins)
	if liveWins.How.Picture["codec"] != "hevc" || liveWins.How.Picture["shown"] != "hdr10" ||
		liveWins.RenditionID != "re-encoded-hevc-hdr10-640x360" {
		t.Errorf("fast worker with ready prepared SDR got %v (%v), want live hevc hdr10", liveWins.How.Picture, liveWins.RenditionID)
	}
	if fastPrep.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 day'`) != 0 {
		t.Error("live automatic HDR win refreshed prepared SDR kept_at")
	}
	fastPrep.end(fastPrep.credential, liveWins.ID)

	// 2. Ready prepared SDR + slow worker (2 cores < 4.2 HEVC HDR): automatic
	// Play falls back to prepared SDR with standard-range + machines-too-slow,
	// while explicit HDR pick stays strict machines-too-slow.
	slowPrep := started(t, map[string][]byte{
		"Slow Prep Auto (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, sweepEvery: 300 * time.Millisecond}), preparing)
	slowPrep.waitForPrepared(2)
	slowPrep.sql("UPDATE readings SET keyframes = NULL")
	slowPrepTitle := slowPrep.filmID("Slow Prep Auto")
	slowPrepVersion := slowPrep.onlyVersion(slowPrepTitle).ID

	var prepFallback playAnswer
	slowPrep.decode(slowPrep.play(slowPrep.credential, map[string]any{
		"titleId": slowPrepTitle, "device": hevcDevice,
	}), http.StatusCreated, &prepFallback)
	if prepFallback.How.Picture["codec"] != "h264" || prepFallback.How.Picture["shown"] != "sdr" ||
		prepFallback.How.Picture["rangePreservation"] != "range-conversion" ||
		prepFallback.RenditionID != "re-encoded-640x360" {
		t.Errorf("slow worker prepared fallback = %v (%v), want h264 sdr", prepFallback.How.Picture, prepFallback.RenditionID)
	}
	if !slices.Contains(prepFallback.How.Why, "standard-range") || !slices.Contains(prepFallback.How.Why, "machines-too-slow") {
		t.Errorf("slow worker prepared fallback why = %v, want standard-range and machines-too-slow", prepFallback.How.Why)
	}
	if slowPrep.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND `+preparedStreamSQL, prepFallback.ID) != 1 {
		t.Error("slow worker fallback did not serve the ready prepared SDR rendition")
	}
	slowPrep.end(slowPrep.credential, prepFallback.ID)

	wantRefused(t, "explicit HDR pick stays strict on slow worker", slowPrep.play(slowPrep.credential, map[string]any{
		"titleId": slowPrepTitle, "versionId": slowPrepVersion, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": hevcDevice,
	}), http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	// 3. No prepared rendition + slow worker (2 cores): automatic Play falls
	// back to admitted live SDR; adding a joining worker keeps machines-busy
	// truthful instead of silently downgrading to SDR.
	slowLive := started(t, map[string][]byte{
		"Slow Live Auto (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	slowLive.sql("UPDATE readings SET keyframes = NULL")
	slowLiveTitle := slowLive.filmID("Slow Live Auto")

	var liveFallback playAnswer
	slowLive.decode(slowLive.play(slowLive.credential, map[string]any{
		"titleId": slowLiveTitle, "device": hevcDevice,
	}), http.StatusCreated, &liveFallback)
	if liveFallback.How.Picture["codec"] != "h264" || liveFallback.How.Picture["shown"] != "sdr" ||
		liveFallback.How.Picture["rangePreservation"] != "range-conversion" {
		t.Errorf("slow worker live fallback = %v, want h264 sdr range-conversion", liveFallback.How.Picture)
	}
	if !slices.Contains(liveFallback.How.Why, "standard-range") || !slices.Contains(liveFallback.How.Why, "machines-too-slow") {
		t.Errorf("slow worker live fallback why = %v, want standard-range and machines-too-slow", liveFallback.How.Why)
	}
	slowLive.end(slowLive.credential, liveFallback.ID)

	// Joining worker: NoWorkerHoldsIt && Joining must answer 503 machines-busy, never downgrade to SDR.
	slowLive.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', (SELECT max(output_version) FROM transcode_nodes))`)
	joiningRes := slowLive.play(slowLive.credential, map[string]any{
		"titleId": slowLiveTitle, "device": hevcDevice,
	})
	wantRefused(t, "joining worker stays truthful machines-busy", joiningRes, http.StatusServiceUnavailable, "machines-busy", "retry")
	if joiningRes.header.Get("Retry-After") == "" {
		t.Error("joining refusal missing Retry-After")
	}

	// 4. Cluster busy: 5-core worker can hold HEVC HDR (4.2 cores) when empty,
	// but 2 cores occupied by an SDR playback leave 3 free (enough for live SDR
	// 2.0, not HEVC HDR 4.2). Automatic Play steps down to SDR with
	// standard-range and machines-busy in how.why (never machines-too-slow).
	busyDeploy := started(t, map[string][]byte{
		"Busy HDR (2020).mp4":  hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"Busy Fill (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 5, maxProcs: 8}))
	busyDeploy.sql("UPDATE readings SET keyframes = NULL")
	sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	var occupying converted
	busyDeploy.decode(busyDeploy.play(busyDeploy.credential, map[string]any{
		"titleId": busyDeploy.filmID("Busy Fill"), "device": sdrOnly,
	}), http.StatusCreated, &occupying)
	// Hold the job in running state so its 2.0 cores stay reserved while we test.
	busyDeploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)

	var busyGot playAnswer
	busyDeploy.decode(busyDeploy.play(busyDeploy.signIn(), map[string]any{
		"titleId": busyDeploy.filmID("Busy HDR"), "device": hevcDevice,
	}), http.StatusCreated, &busyGot)
	if busyGot.How.Picture["codec"] != "h264" || busyGot.How.Picture["shown"] != "sdr" {
		t.Errorf("busy cluster automatic Play = %v, want h264 sdr", busyGot.How.Picture)
	}
	if !slices.Contains(busyGot.How.Why, "standard-range") || !slices.Contains(busyGot.How.Why, "machines-busy") {
		t.Errorf("busy cluster automatic Play why = %v, want standard-range and machines-busy", busyGot.How.Why)
	}
	if slices.Contains(busyGot.How.Why, "machines-too-slow") {
		t.Errorf("busy cluster automatic Play why = %v, unexpected machines-too-slow", busyGot.How.Why)
	}
	busyDeploy.end(busyDeploy.credential, busyGot.ID)
	busyDeploy.end(busyDeploy.credential, occupying.ID)

	// 5. Multi-version: Version 1 (4K HDR, HEVC 7.2 cores) + Version 2 (1080p
	// HDR, HEVC 4.2 cores) on a 4.3-core worker picks Version 2 in 10-bit HDR
	// rather than downgrading Version 1 to SDR.
	multi := started(t, map[string][]byte{
		"Dual HDR (2020)/Dual HDR (2020) - 4k.mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 4.3, maxProcs: 8}))
	multi.put("Dual HDR (2020)/Dual HDR (2020) - 1080p.mp4", hdr1080(t, "navy", 2))
	multi.rescan()
	multi.sql("UPDATE readings SET keyframes = NULL")
	dualTitle := multi.filmID("Dual HDR")
	v1080 := multi.versionOfHeight(dualTitle, 1080)

	var multiGot playAnswer
	multi.decode(multi.play(multi.credential, map[string]any{
		"titleId": dualTitle, "device": hevcDevice,
	}), http.StatusCreated, &multiGot)
	if multiGot.VersionID != v1080 || multiGot.How.Picture["codec"] != "hevc" || multiGot.How.Picture["shown"] != "hdr10" {
		t.Errorf("multi-version 4.3-core play = version %s picture %v, want 1080p version %s in hevc hdr10",
			multiGot.VersionID, multiGot.How.Picture, v1080)
	}
	multi.end(multi.credential, multiGot.ID)
}

// Under a data cap, automatic Play evaluates HDR keeps at 4 bits/pixel/sec,
// ranks a smaller 10-bit HDR keep above a larger SDR re-encode, does not run
// the capped own-size prepared-SDR re-look against an HDR keep, and honours
// expired (>7d) bare "re-encoded" reports with one bounded SDR fallback on
// automatic Play.
func TestAutomaticHDRDataCapsAndExpiredBoundedFallback(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Cap Auto (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16, sweepEvery: 300 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	// Mark peak unmeasured so capped Play must re-encode rather than keep the file.
	deploy.sql("UPDATE readings SET keyframes = NULL, peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL")

	titleID := deploy.filmID("Cap Auto")
	versionID := deploy.onlyVersion(titleID).ID

	fullDevice := hlsHDRDevice(
		capVideo("av1", []string{"main"}, 13, 1920, 1080, "hdr10"),
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type capAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}

	// 1,392,000 bps is the exact 640x360 HDR threshold (4 bpp/s + 192k + 25%);
	// SDR would only fit 426x238. Automatic Play delivers 640x360 AV1 HDR10
	// without touching the ready prepared SDR rendition.
	var at360 capAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "maxBitrate": 1_392_000, "device": fullDevice,
	}), http.StatusCreated, &at360)
	if at360.RenditionID != "re-encoded-av1-hdr10-640x360" || at360.How.Picture["codec"] != "av1" ||
		at360.How.Picture["shown"] != "hdr10" || !slices.Contains(at360.How.Why, "data-cap") {
		t.Errorf("capped 1,392,000 = %v %v why=%v, want av1 hdr10 640x360 with data-cap",
			at360.RenditionID, at360.How.Picture, at360.How.Why)
	}
	if deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 day'`) != 0 {
		t.Error("capped automatic HDR touched prepared SDR kept_at")
	}
	deploy.end(deploy.credential, at360.ID)

	// 1,391,999 bps drops HDR to the 426x238 box.
	var at240 capAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "maxBitrate": 1_391_999, "device": fullDevice,
	}), http.StatusCreated, &at240)
	if at240.RenditionID != "re-encoded-av1-hdr10-426x238" || at240.How.Picture["shown"] != "hdr10" {
		t.Errorf("capped 1,391,999 = %v %v, want av1 hdr10 426x238", at240.RenditionID, at240.How.Picture)
	}
	deploy.end(deploy.credential, at240.ID)

	// Smaller 10-bit HDR keep (426x238) outranks larger SDR (640x360) under a 2 Mbps cap.
	smallHDRBigSDR := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 426, 240, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 640, 360, "sdr"),
	)
	var smallerHDR capAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "maxBitrate": 2_000_000, "device": smallHDRBigSDR,
	}), http.StatusCreated, &smallerHDR)
	if smallerHDR.RenditionID != "re-encoded-hevc-hdr10-426x238" || smallerHDR.How.Picture["shown"] != "hdr10" {
		t.Errorf("smaller HDR vs larger SDR under cap = %v %v, want hevc hdr10 426x238", smallerHDR.RenditionID, smallerHDR.How.Picture)
	}
	deploy.end(deploy.credential, smallerHDR.ID)

	// Expired (>7d) bare picture="re-encoded" on automatic Play: fresh device
	// with no 7-day rows withholds HDR keeps, permits ONE bounded SDR fallback
	// (Plan.BoundedFallback == true), and failing it refuses the next automatic
	// Play with device-cannot-play.
	expiredCred := deploy.signIn()
	bareFailed := with(fullDevice, "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil, "picture": "re-encoded"}})
	var bounded capAnswer
	deploy.decode(deploy.play(expiredCred, map[string]any{
		"titleId": titleID, "device": bareFailed,
	}), http.StatusCreated, &bounded)
	if bounded.RenditionID != "re-encoded-640x360" || bounded.How.Picture["codec"] != "h264" ||
		bounded.How.Picture["shown"] != "sdr" || bounded.How.Picture["rangePreservation"] != "range-conversion" {
		t.Errorf("expired bare automatic Play = %v %v, want bounded h264 sdr fallback", bounded.RenditionID, bounded.How.Picture)
	}
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->>'boundedFallback')::boolean, false)`, bounded.ID) != 1 {
		t.Error("expired bare automatic Play did not mark plan.boundedFallback = true")
	}
	deploy.report(expiredCred, bounded.ID, bounded.StartMs)
	deploy.end(expiredCred, bounded.ID)

	wantRefused(t, "automatic Play after bounded SDR fallback failed", deploy.play(expiredCred, map[string]any{
		"titleId": titleID, "device": bareFailed,
	}), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
}

// When a ready whole prepared SDR rendition exists, an HDR-capable device still
// plays it without needing a worker whenever live 10-bit HDR admission is
// refused for no-worker, joining, or busy cluster (without emitting
// machines-too-slow in how.why), while explicit HDR picks stay strict and
// unready/non-prepared titles keep 503 refusals truthful.
func TestAutomaticHDRServesReadyPreparedSDROnNoWorkerJoiningAndBusy(t *testing.T) {
	hevcDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	sdrDevice := hlsHDRDevice(
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type playAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	assertWholePreparedSDR := func(t *testing.T, deploy *rig, titleID string, device map[string]any, label string) {
		t.Helper()
		var got playAnswer
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "device": device,
		}), http.StatusCreated, &got)
		if got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" ||
			got.How.Picture["rangePreservation"] != "range-conversion" ||
			got.RenditionID != "re-encoded-640x360" {
			t.Errorf("%s: got picture=%v rendition=%v, want h264 sdr range-conversion re-encoded-640x360",
				label, got.How.Picture, got.RenditionID)
		}
		if !slices.Contains(got.How.Why, "standard-range") {
			t.Errorf("%s: why=%v missing standard-range", label, got.How.Why)
		}
		if slices.Contains(got.How.Why, "machines-too-slow") {
			t.Errorf("%s: why=%v must not include machines-too-slow on non-too-slow refusal", label, got.How.Why)
		}
		if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND `+preparedStreamSQL, got.ID) != 1 {
			t.Errorf("%s: playback did not select the ready prepared SDR rendition", label)
		}
		deploy.end(deploy.credential, got.ID)
	}

	// (a) No worker running + (b) joining worker: ready prepared SDR plays for
	// both SDR-only and HDR-capable devices; explicit HDR pick still refuses 503.
	deploy := started(t, map[string][]byte{
		"Stored HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16, sweepEvery: 300 * time.Millisecond}), preparing)
	deploy.waitForPrepared(2)
	deploy.sql("UPDATE readings SET keyframes = NULL")
	titleID := deploy.filmID("Stored HDR")
	versionID := deploy.onlyVersion(titleID).ID

	deploy.worker.Terminate()
	deploy.waitForNoWorker()

	assertWholePreparedSDR(t, deploy, titleID, sdrDevice, "no-worker SDR device")
	assertWholePreparedSDR(t, deploy, titleID, hevcDevice, "no-worker HDR device")
	wantRefused(t, "explicit HDR pick with no worker", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": hevcDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// Insert a joining worker (cores = 0): HDR-capable device still serves the
	// ready prepared SDR rendition rather than 503 machines-busy, while an
	// explicit HDR pick stays 503 machines-busy.
	deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
		VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)
	assertWholePreparedSDR(t, deploy, titleID, sdrDevice, "joining SDR device")
	assertWholePreparedSDR(t, deploy, titleID, hevcDevice, "joining HDR device")
	wantRefused(t, "explicit HDR pick while joining", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": hevcDevice,
	}), http.StatusServiceUnavailable, "machines-busy", "retry")

	// Once the ready prepared rendition is gone, joining refuses 503 machines-busy truthfully.
	deploy.sql("DELETE FROM prepared_renditions")
	wantRefused(t, "unprepared HDR device while joining", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": hevcDevice,
	}), http.StatusServiceUnavailable, "machines-busy", "retry")

	// (c) Cluster busy (5-core worker with 1.4 cores occupied -> 3.6 free < 4.2 HEVC HDR):
	// ready prepared SDR serves on HDR-capable device without machines-too-slow;
	// explicit HDR pick and unprepared title still refuse 503 machines-busy.
	busyPrep := started(t, map[string][]byte{
		"Busy Prep HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		"Busy Fill SDR (2020).mp4": clip(t, ".mp4", "navy", 720),
	}, withOptions(rigOptions{workerCores: 5, maxProcs: 8, sweepEvery: 300 * time.Millisecond}), preparing)
	busyPrep.waitForPrepared(2)
	busyPrep.sql("UPDATE readings SET keyframes = NULL")
	busyTitle := busyPrep.filmID("Busy Prep HDR")
	busyVersion := busyPrep.onlyVersion(busyTitle).ID
	fillTitle := busyPrep.filmID("Busy Fill SDR")

	var occupying converted
	busyPrep.decode(busyPrep.play(busyPrep.credential, map[string]any{
		"titleId": fillTitle, "device": sdrDevice,
	}), http.StatusCreated, &occupying)
	busyPrep.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done') AND NOT prepare`)

	assertWholePreparedSDR(t, busyPrep, busyTitle, hevcDevice, "busy-cluster HDR device with ready prepared SDR")
	wantRefused(t, "explicit HDR pick on busy cluster", busyPrep.play(busyPrep.signIn(), map[string]any{
		"titleId": busyTitle, "versionId": busyVersion, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": hevcDevice,
	}), http.StatusServiceUnavailable, "machines-busy", "retry")

	// Delete ready prepared row on busyTitle: automatic Play now steps down to
	// live SDR with standard-range and machines-busy in how.why (not machines-too-slow).
	busyPrep.sql("DELETE FROM prepared_renditions")
	var liveBusy playAnswer
	busyPrep.decode(busyPrep.play(busyPrep.signIn(), map[string]any{
		"titleId": busyTitle, "device": hevcDevice,
	}), http.StatusCreated, &liveBusy)
	if liveBusy.How.Picture["codec"] != "h264" || liveBusy.How.Picture["shown"] != "sdr" {
		t.Errorf("unprepared busy-cluster HDR device = %v, want h264 sdr", liveBusy.How.Picture)
	}
	if !slices.Contains(liveBusy.How.Why, "standard-range") || !slices.Contains(liveBusy.How.Why, "machines-busy") {
		t.Errorf("unprepared busy-cluster HDR why = %v, want standard-range and machines-busy", liveBusy.How.Why)
	}
	if slices.Contains(liveBusy.How.Why, "machines-too-slow") {
		t.Errorf("unprepared busy-cluster HDR why = %v, unexpected machines-too-slow", liveBusy.How.Why)
	}
	busyPrep.end(busyPrep.credential, liveBusy.ID)
	busyPrep.end(busyPrep.credential, occupying.ID)
}

// A title with a 4K and a 1080p version, both with a 20-day-old prepared SDR rendition, on a device that takes
// neither file: the 4K version's ready copy goes before converting the 1080p version live, HDR though that would be,
// and only the rendition played starts its keep again.
func TestAReady4KCopyGoesBeforeAnotherVersionsLiveHDR(t *testing.T) {
	hevcDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	multi := started(t, map[string][]byte{
		"Kept Dual (2020)/Kept Dual (2020) - 4k.mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 4.3, maxProcs: 8, sweepEvery: 300 * time.Millisecond}), preparing)
	multi.put("Kept Dual (2020)/Kept Dual (2020) - 1080p.mp4", hdr1080(t, "navy", 2))
	multi.rescan()
	multi.waitForPrepared(4)

	// Backdate both prepared SDR renditions by 20 days.
	multi.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	multi.sql("UPDATE readings SET keyframes = NULL")

	titleID := multi.filmID("Kept Dual")
	v4k := multi.versionOfHeight(titleID, 2160)

	var got struct {
		converted
		VersionID string `json:"versionId"`
		How       struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
	}
	multi.decode(multi.play(multi.credential, map[string]any{
		"titleId": titleID, "device": hevcDevice,
	}), http.StatusCreated, &got)
	if got.VersionID != v4k || got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
		t.Fatalf("multi-version play = version %s picture %v, want the 4K version %s from its ready copy",
			got.VersionID, got.How.Picture, v4k)
	}
	if others := multi.count(`SELECT count(*) FROM prepared_renditions r JOIN media_sources m ON replace(m.id::text, '-', '') = r.source_id
		WHERE r.kept_at > now() - interval '19 days' AND m.reading_id <> $1::uuid`, v4k); others != 0 {
		t.Errorf("%d rendition(s) of the version not played had their keep started again", others)
	}
	multi.end(multi.credential, got.ID)
}

// Above-1080p 10-bit HDR re-encodes pick worker-sustainable sizes automatically
// (4K -> 1440p -> 1080p HDR -> H.264 SDR) strictly by worker cores and memory
// budgets without hardcoded CPU cutoffs, keep explicit >1080p picks strict,
// honour 4 bpp/s caps at 4K (41,712,000) and 1440p (18,672,000), stay truthful
// machines-busy when a capable worker is occupied, and write plan revision 11
// (rejecting a later revision with 503 WaitAgain).
func TestAbove1080pHDRStepDownExplicitPickAndPlanRevision(t *testing.T) {
	fourKDevice := hlsHDRDevice(
		capVideo("av1", []string{"main"}, 13, 3840, 2160, "hdr10"),
		capVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	hevcOnly4K := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type playAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}

	// 1. 8-core / 8 GiB worker: automatic Play selects 4K AV1 HDR,
	// strict explicit 4K HEVC pick (16.0 > 8.0) refuses machines-too-slow,
	// capped explicit 4K/1440p picks honour 4 bpp/s thresholds, and busy worker
	// stays truthful 503 machines-busy instead of downgrading 4K.
	big := started(t, map[string][]byte{
		"UHD Auto (2020).mp4": hdr4k(t, "pq", 2),
		"UHD Busy (2020).mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 8, workerMemory: 8 << 30, maxProcs: 16}))
	big.sql("UPDATE readings SET keyframes = NULL")
	bigTitle := big.filmID("UHD Auto")
	bigVersion := big.onlyVersion(bigTitle).ID

	var auto4K playAnswer
	big.decode(big.play(big.credential, map[string]any{
		"titleId": bigTitle, "device": fourKDevice,
	}), http.StatusCreated, &auto4K)
	if auto4K.RenditionID != "re-encoded-av1-hdr10-3840x2160" ||
		auto4K.How.Picture["codec"] != "av1" || auto4K.How.Picture["shown"] != "hdr10" ||
		auto4K.How.Picture["width"] != float64(3840) || auto4K.How.Picture["height"] != float64(2160) {
		t.Errorf("8c/8G automatic Play = %v %v, want av1 hdr10 3840x2160", auto4K.RenditionID, auto4K.How.Picture)
	}
	if slices.Contains(auto4K.How.Why, "fewer-lines") || slices.Contains(auto4K.How.Why, "machines-too-slow") {
		t.Errorf("4K automatic Play unexpected why: %v", auto4K.How.Why)
	}
	if rev := big.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, auto4K.ID); rev != 11 {
		t.Errorf("4K HDR plan revision = %d, want 11", rev)
	}
	master := fetch(t, big.base, auto4K.Link, nil)
	if master.status != http.StatusOK || !strings.Contains(string(master.body), `CODECS="av01.0.13M.10,mp4a.40.2"`) ||
		!strings.Contains(string(master.body), "VIDEO-RANGE=PQ") || !strings.Contains(string(master.body), "RESOLUTION=3840x2160") {
		t.Errorf("4K master playlist = %d %s", master.status, master.body)
	}
	big.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{revision}', to_jsonb($2::int)) WHERE id = $1::uuid`, auto4K.ID, playbacks.PlanRevision+1)
	if got := fetch(t, big.base, auto4K.Link, nil); got.status != http.StatusServiceUnavailable {
		t.Errorf("fetching a plan of a later revision = %d %s, want 503 WaitAgain", got.status, got.body)
	}
	big.end(big.credential, auto4K.ID)

	wantRefused(t, "explicit 4K HEVC pick on 8c worker", big.play(big.credential, map[string]any{
		"titleId": bigTitle, "versionId": bigVersion, "renditionId": "re-encoded-hevc-hdr10-3840x2160", "device": fourKDevice,
	}), http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

	wantRefused(t, "explicit 4K AV1 pick under 41,711,999 cap", big.play(big.credential, map[string]any{
		"titleId": bigTitle, "versionId": bigVersion, "renditionId": "re-encoded-av1-hdr10-3840x2160",
		"maxBitrate": 41_711_999, "device": fourKDevice,
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	var cap4K playAnswer
	big.decode(big.play(big.credential, map[string]any{
		"titleId": bigTitle, "versionId": bigVersion, "renditionId": "re-encoded-av1-hdr10-3840x2160",
		"maxBitrate": 41_712_000, "device": fourKDevice,
	}), http.StatusCreated, &cap4K)
	if cap4K.RenditionID != "re-encoded-av1-hdr10-3840x2160" {
		t.Errorf("capped 4K pick = %v", cap4K.RenditionID)
	}
	big.end(big.credential, cap4K.ID)

	wantRefused(t, "explicit 1440p AV1 pick under 18,671,999 cap", big.play(big.credential, map[string]any{
		"titleId": bigTitle, "versionId": bigVersion, "renditionId": "re-encoded-av1-hdr10-2560x1440",
		"maxBitrate": 18_671_999, "device": fourKDevice,
	}), http.StatusUnprocessableEntity, "data-cap-not-met", "choose-another")
	var cap1440 playAnswer
	big.decode(big.play(big.credential, map[string]any{
		"titleId": bigTitle, "versionId": bigVersion, "renditionId": "re-encoded-av1-hdr10-2560x1440",
		"maxBitrate": 18_672_000, "device": fourKDevice,
	}), http.StatusCreated, &cap1440)
	if cap1440.RenditionID != "re-encoded-av1-hdr10-2560x1440" {
		t.Errorf("capped 1440p pick = %v", cap1440.RenditionID)
	}
	big.end(big.credential, cap1440.ID)

	// Occupy 3.6 cores on the 8-core worker (leaving 4.4 free: enough for 1080p SDR
	// tone-map 3.6, not 6.0 for 4K AV1): automatic Play steps down to 1080p SDR
	// with standard-range and machines-busy in how.why (never machines-too-slow).
	sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	var busyFill converted
	big.decode(big.play(big.credential, map[string]any{
		"titleId": big.filmID("UHD Busy"), "device": sdrOnly,
	}), http.StatusCreated, &busyFill)
	big.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)
	var busy4K playAnswer
	big.decode(big.play(big.signIn(), map[string]any{
		"titleId": bigTitle, "device": fourKDevice,
	}), http.StatusCreated, &busy4K)
	if busy4K.RenditionID != "re-encoded-1920x1080" ||
		busy4K.How.Picture["codec"] != "h264" || busy4K.How.Picture["shown"] != "sdr" {
		t.Errorf("busy 8c worker automatic Play = %v %v, want h264 sdr 1920x1080", busy4K.RenditionID, busy4K.How.Picture)
	}
	if !slices.Contains(busy4K.How.Why, "standard-range") || !slices.Contains(busy4K.How.Why, "machines-busy") {
		t.Errorf("busy 8c worker why = %v, want standard-range and machines-busy", busy4K.How.Why)
	}
	if slices.Contains(busy4K.How.Why, "machines-too-slow") {
		t.Errorf("busy 8c worker why = %v, unexpected machines-too-slow", busy4K.How.Why)
	}
	big.end(big.credential, busy4K.ID)
	big.end(big.credential, busyFill.ID)

	// 2. 8-core worker with 3296 MiB, 2396 MiB of it budget: 4K AV1 (3.7 GiB)
	// steps down on memory budget to 1440p AV1 HDR (2.3 GiB), while explicit 4K
	// pick refuses strictly cannot-convert-now. The 1440p picture leaves no room
	// for sound apart (100 MiB), so it comes as one combined stream.
	memBound := started(t, map[string][]byte{
		"UHD Mem (2020).mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 8, workerMemory: 3296 * spec.MiB, maxProcs: 16}))
	memBound.sql("UPDATE readings SET keyframes = NULL")
	memTitle := memBound.filmID("UHD Mem")
	memVersion := memBound.onlyVersion(memTitle).ID

	var step1440 playAnswer
	memBound.decode(memBound.play(memBound.credential, map[string]any{
		"titleId": memTitle, "device": fourKDevice,
	}), http.StatusCreated, &step1440)
	if step1440.RenditionID != "re-encoded-av1-hdr10-2560x1440" ||
		step1440.How.Picture["codec"] != "av1" || step1440.How.Picture["shown"] != "hdr10" {
		t.Errorf("8c/3.2G step-down = %v %v, want av1 hdr10 2560x1440", step1440.RenditionID, step1440.How.Picture)
	}
	if !slices.Contains(step1440.How.Why, "fewer-lines") || slices.Contains(step1440.How.Why, "machines-too-slow") {
		t.Errorf("1440p HDR step-down why = %v, want fewer-lines without machines-too-slow", step1440.How.Why)
	}
	if rev := memBound.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, step1440.ID); rev != 5 {
		t.Errorf("1440p HDR plan revision = %d, want 5", rev)
	}
	if memBound.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND plan->>'combinedReason' = 'separate-admission-refused'`, step1440.ID) != 1 {
		t.Error("1440p HDR is not combined because its sound apart was refused")
	}
	memBound.end(memBound.credential, step1440.ID)

	wantRefused(t, "explicit 4K AV1 pick on 3.2 GiB worker", memBound.play(memBound.credential, map[string]any{
		"titleId": memTitle, "versionId": memVersion, "renditionId": "re-encoded-av1-hdr10-3840x2160", "device": fourKDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// 3. 4-core / 3.2 GiB-budget worker (single default pod): 4K -> 1440p -> 1080p AV1 HDR.
	defaultPod := started(t, map[string][]byte{
		"UHD Default (2020).mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 4, workerMemory: 3296 * spec.MiB, maxProcs: 8}))
	defaultPod.sql("UPDATE readings SET keyframes = NULL")

	var step1080 playAnswer
	defaultPod.decode(defaultPod.play(defaultPod.credential, map[string]any{
		"titleId": defaultPod.filmID("UHD Default"), "device": fourKDevice,
	}), http.StatusCreated, &step1080)
	if step1080.RenditionID != "re-encoded-av1-hdr10-1920x1080" ||
		step1080.How.Picture["codec"] != "av1" || step1080.How.Picture["shown"] != "hdr10" {
		t.Errorf("4c/3.2G step-down = %v %v, want av1 hdr10 1920x1080", step1080.RenditionID, step1080.How.Picture)
	}
	if !slices.Contains(step1080.How.Why, "fewer-lines") || slices.Contains(step1080.How.Why, "machines-too-slow") {
		t.Errorf("1080p HDR step-down why = %v, want fewer-lines without machines-too-slow", step1080.How.Why)
	}
	if rev := defaultPod.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, step1080.ID); rev != 11 {
		t.Errorf("1080p HDR plan revision = %d, want 11", rev)
	}
	defaultPod.end(defaultPod.credential, step1080.ID)

	// 4. 3.6-core / 8 GiB worker on HEVC-only 4K device: 4K HEVC (16.0) -> 1440p HEVC (8.2)
	// -> 1080p HEVC (7.2) -> H.264 SDR 1080p (3.6) with standard-range + machines-too-slow.
	sdrFall := started(t, map[string][]byte{
		"UHD SDRFall (2020).mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 3.6, workerMemory: 8 << 30, maxProcs: 8}))
	sdrFall.sql("UPDATE readings SET keyframes = NULL")

	var stepSDR playAnswer
	sdrFall.decode(sdrFall.play(sdrFall.credential, map[string]any{
		"titleId": sdrFall.filmID("UHD SDRFall"), "device": hevcOnly4K,
	}), http.StatusCreated, &stepSDR)
	if stepSDR.RenditionID != "re-encoded-1920x1080" ||
		stepSDR.How.Picture["codec"] != "h264" || stepSDR.How.Picture["shown"] != "sdr" {
		t.Errorf("3.6c HEVC-only step-down = %v %v, want h264 sdr 1920x1080", stepSDR.RenditionID, stepSDR.How.Picture)
	}
	for _, wantWhy := range []string{"fewer-lines", "standard-range", "machines-too-slow"} {
		if !slices.Contains(stepSDR.How.Why, wantWhy) {
			t.Errorf("SDR fallback why = %v, missing %q", stepSDR.How.Why, wantWhy)
		}
	}
	if rev := sdrFall.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, stepSDR.ID); rev != 11 {
		t.Errorf("SDR fallback plan revision = %d, want 11", rev)
	}
	sdrFall.end(sdrFall.credential, stepSDR.ID)

	// 5. Mixed-capacity cluster: Worker A (16 cores, 4 GiB limit -> 3296 MiB budget)
	// + Worker B (2 cores, 9 GiB limit -> ~8.2 GiB budget). Neither holds 4K AV1
	// HDR (6.0c, 3.7 GiB) even empty and they cannot pair (2c < 3.9c share);
	// admission returns permanent NoWorkerHasTheMemory so automatic Play steps
	// down to 1440p AV1 HDR on Worker A instead of returning 503 machines-busy.
	mixed := started(t, map[string][]byte{
		"UHD Mixed (2020).mp4": hdr4k(t, "pq", 2),
	}, withOptions(rigOptions{workerCores: 16, workerMemory: 4 << 30, maxProcs: 16}))
	mixed.anotherWorker(workerOptions{cores: 2, memory: 9 << 30, maxProcs: 16})
	mixed.sql("UPDATE readings SET keyframes = NULL")

	var mixedGot playAnswer
	mixed.decode(mixed.play(mixed.credential, map[string]any{
		"titleId": mixed.filmID("UHD Mixed"), "device": fourKDevice,
	}), http.StatusCreated, &mixedGot)
	if mixedGot.RenditionID != "re-encoded-av1-hdr10-2560x1440" ||
		mixedGot.How.Picture["codec"] != "av1" || mixedGot.How.Picture["shown"] != "hdr10" {
		t.Errorf("mixed cluster (16c/4G + 2c/9G) = %v %v, want av1 hdr10 2560x1440", mixedGot.RenditionID, mixedGot.How.Picture)
	}
	if !slices.Contains(mixedGot.How.Why, "fewer-lines") || slices.Contains(mixedGot.How.Why, "machines-too-slow") {
		t.Errorf("mixed cluster 1440p HDR step-down why = %v, want fewer-lines without machines-too-slow", mixedGot.How.Why)
	}
	if rev := mixed.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, mixedGot.ID); rev != 11 {
		t.Errorf("mixed cluster 1440p HDR plan revision = %d, want 11", rev)
	}
	mixed.end(mixed.credential, mixedGot.ID)
}

// Opting in via location.films.prepare = 4k-hdr is demand-driven: unwatched HDR
// and 4K SDR films create zero speculative background jobs; when an HEVC-only
// viewer plays a 4K HDR film, its 4K HEVC prepared rendition is created on
// demand and promoted; once ready, a dual-codec (AV1+HEVC) device's automatic
// Play reuses that ready 4K HEVC prepared rendition offline (without duplicating
// a second 4K AV1 variant), writes plan revision 6 (rejecting a later revision
// with 503 WaitAgain), serves explicit HEVC picks and fitting data caps offline
// while keeping explicit AV1 picks 100% strict, refuses expired automatic and
// explicit Play truthfully offline, and clears the tombstone + completes in the
// background on an idle worker when re-demanded.
func TestPrepared4KHDRServesOfflineExplicitCapExpiryAndPlanRevision6(t *testing.T) {
	preparingHDR := func(deploy *rig) {
		deploy.lines = append(deploy.lines, "location.films.prepare = 4k-hdr", "made.budget = 20480")
	}
	deploy := started(t, map[string][]byte{
		"UHD Prep HDR (2020).mp4": hdr4k(t, "pq", 2),
		"UHD Prep SDR (2020).mp4": uhd(t, "teal", 2, false),
	}, withOptions(rigOptions{workerCores: 24, workerMemory: 8 << 30, maxProcs: 48, sweepEvery: 300 * time.Millisecond}), preparingHDR)

	// Wait for at least one prepare sweep tick (sweeps row recorded), then confirm
	// zero speculative prepared_renditions rows exist before any viewer Play.
	waitFor(t, "at least one prepare sweep tick", func() bool {
		return deploy.count(`SELECT count(*) FROM sweeps WHERE name = 'prepare'`) >= 1
	})
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions`); n != 0 {
		t.Fatalf("%d speculative prepared_renditions rows created before any viewer Play, want 0", n)
	}

	deploy.sql("UPDATE readings SET keyframes = NULL")

	hevcOnlyDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 156, 3840, 2160, "hdr10", "hlg"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	dualCodecDevice := hlsHDRDevice(
		capVideo("av1", []string{"main"}, 14, 3840, 2160, "hdr10", "hlg"),
		capVideo("hevc", []string{"main-10"}, 156, 3840, 2160, "hdr10", "hlg"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type playAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}
	titleID := deploy.filmID("UHD Prep HDR")
	versionID := deploy.onlyVersion(titleID).ID

	// 0. Real viewer demand from an HEVC-only device prepares and promotes 4K HEVC HDR on demand.
	var demandPlay playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": hevcOnlyDevice,
	}), http.StatusCreated, &demandPlay)
	if demandPlay.RenditionID != "re-encoded-hevc-hdr10-3840x2160" {
		t.Fatalf("HEVC-only demand Play = %v, want re-encoded-hevc-hdr10-3840x2160", demandPlay.RenditionID)
	}
	_ = deploy.whole(demandPlay.converted)
	deploy.end(deploy.credential, demandPlay.ID)
	deploy.waitForPrepared(1)
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions`); n != 1 {
		t.Fatalf("%d prepared_renditions rows after HEVC demand, want 1", n)
	}

	// 0b. While the worker is still online, a dual-codec (AV1+HEVC) automatic Play
	// must reuse the ready 4K HEVC prepared rendition directly instead of starting
	// a fresh 4K AV1 on-demand encode (zero new jobs, still 1 prepared row).
	deploy.sql("DELETE FROM transcode_jobs")
	var onlineReuse playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": dualCodecDevice,
	}), http.StatusCreated, &onlineReuse)
	if onlineReuse.RenditionID != "re-encoded-hevc-hdr10-3840x2160" {
		t.Fatalf("online dual-codec automatic 4K HDR Play = %v, want reused re-encoded-hevc-hdr10-3840x2160", onlineReuse.RenditionID)
	}
	if n := deploy.count(`SELECT count(*) FROM prepared_renditions`); n != 1 {
		t.Fatalf("%d prepared_renditions rows after online dual-codec Play, want 1 (must not start duplicate AV1 row)", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs`); n != 0 {
		t.Fatalf("%d transcode_jobs created during online dual-codec reuse, want 0", n)
	}
	deploy.end(deploy.credential, onlineReuse.ID)

	// Shut down the worker completely so every ready-prepared Play below proves
	// offline-worker delivery with zero live jobs.
	deploy.worker.Terminate()
	deploy.waitForNoWorker()
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")
	deploy.sql("DELETE FROM transcode_jobs")

	// 1. Dual-codec (AV1+HEVC) automatic Play reuses the already-ready 4K HEVC prepared
	// rendition offline instead of trying to start a fresh 4K AV1 encode, writes revision 6,
	// and refreshes kept_at.
	var auto playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": dualCodecDevice,
	}), http.StatusCreated, &auto)
	if auto.RenditionID != "re-encoded-hevc-hdr10-3840x2160" ||
		auto.How.Picture["codec"] != "hevc" || auto.How.Picture["shown"] != "hdr10" ||
		auto.How.Picture["width"] != float64(3840) || auto.How.Picture["height"] != float64(2160) ||
		auto.How.Picture["rangePreservation"] != "full-preservation" {
		t.Errorf("dual-codec automatic 4K HDR Play = %v %v, want reused ready hevc hdr10 3840x2160", auto.RenditionID, auto.How.Picture)
	}
	if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, auto.ID); rev != 6 {
		t.Errorf("prepared 4K HDR plan revision = %d, want 6", rev)
	}
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((COALESCE(plan->'streams'->'v', plan->'streams'->'p')->'spec'->>'Prepared')::boolean, false)`, auto.ID) != 1 {
		t.Error("offline automatic 4K HDR Play did not use Prepared spec")
	}
	if deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 minute'`) != 1 {
		t.Error("selecting ready 4K HDR prepared rendition did not refresh kept_at")
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE NOT prepare`); n != 0 {
		t.Errorf("offline prepared 4K HDR Play created %d live jobs", n)
	}
	whole := deploy.whole(auto.converted)
	if got := probed(t, whole, "v:0", "stream=codec_name,width,height,pix_fmt,color_transfer"); got != "hevc,3840,2160,yuv420p10le,smpte2084" {
		t.Errorf("delivered prepared 4K HDR stream = %q, want hevc,3840,2160,yuv420p10le,smpte2084", got)
	}
	// Revision 6 reads cleanly (just proved by deploy.whole); a later revision than planRevision answers 503 WaitAgain.
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{revision}', to_jsonb($2::int)) WHERE id = $1::uuid`, auto.ID, playbacks.PlanRevision+1)
	if got := fetch(t, deploy.base, auto.Link, nil); got.status != http.StatusServiceUnavailable {
		t.Errorf("fetching a plan of a later revision = %d %s, want 503 WaitAgain", got.status, got.body)
	}
	deploy.end(deploy.credential, auto.ID)

	// 2. Explicit renditionId pick serves ready 4K HEVC offline; explicit unready AV1 pick
	// stays 100% strict and refuses truthfully (cannot-convert-now) rather than silently swapping to HEVC.
	var picked playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-3840x2160", "device": dualCodecDevice,
	}), http.StatusCreated, &picked)
	if picked.RenditionID != "re-encoded-hevc-hdr10-3840x2160" {
		t.Errorf("explicit offline 4K HEVC pick = %v", picked.RenditionID)
	}
	deploy.end(deploy.credential, picked.ID)

	wantRefused(t, "explicit unready 4K AV1 pick stays strict without silent swap to ready HEVC", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-av1-hdr10-3840x2160", "device": dualCodecDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// 3. Data cap that holds the 4K HDR prepared ceiling (41,712,000 bps) reuses ready 4K HEVC offline
	// on the dual-codec device; a cap below it refuses truthfully with no worker instead of ignoring the cap.
	var cappedOK playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "maxBitrate": 41_712_000, "device": dualCodecDevice,
	}), http.StatusCreated, &cappedOK)
	if cappedOK.RenditionID != "re-encoded-hevc-hdr10-3840x2160" {
		t.Errorf("capped offline 4K HDR Play = %v, want re-encoded-hevc-hdr10-3840x2160", cappedOK.RenditionID)
	}
	deploy.end(deploy.credential, cappedOK.ID)

	wantRefused(t, "cap below 4K HDR ceiling refuses offline with no worker", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "maxBitrate": 20_000_000, "device": dualCodecDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	// 4. Expired / evicted 4K HDR prepared rendition: with no worker, both automatic Play
	// and explicit pick refuse truthfully rather than silently swapping to evicted segments
	// or unheld live encodes; with a worker back, re-demanding the evicted HEVC rendition
	// clears evicted_at and background idle preparation finishes it even if the viewer stops early.
	deploy.sql(`UPDATE prepared_renditions SET ready_at = NULL, made = 0, evicted_at = now(), kept_at = now() - interval '31 days'`)
	wantRefused(t, "expired automatic 4K HDR Play refuses truthfully offline", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "device": dualCodecDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	wantRefused(t, "expired explicit 4K HEVC pick refuses truthfully offline", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-3840x2160", "device": dualCodecDevice,
	}), http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")

	deploy.anotherWorker(workerOptions{cores: 24, memory: 8 << 30, maxProcs: 48, sweepEvery: 300 * time.Millisecond})
	var regen playAnswer
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-3840x2160", "device": dualCodecDevice,
	}), http.StatusCreated, &regen)
	if regen.RenditionID != "re-encoded-hevc-hdr10-3840x2160" ||
		regen.How.Picture["codec"] != "hevc" || regen.How.Picture["shown"] != "hdr10" {
		t.Errorf("regenerated explicit 4K HEVC pick = %v %v", regen.RenditionID, regen.How.Picture)
	}
	if deploy.count(`SELECT count(*) FROM prepared_renditions WHERE evicted_at IS NULL`) != 1 {
		t.Error("playing an expired 4K HDR rendition did not clear its evicted_at tombstone")
	}
	// Stop the viewer before fetching any segment: background idle preparation completes the demanded HEVC row.
	deploy.end(deploy.credential, regen.ID)
	deploy.waitForPrepared(1)
}

// On a shared worker pair, automatic Play picks 1080p HDR10 HEVC when the pair
// holds its 7.2-core cost (0.65 * 7.2 = 4.68 <= 5.0), falls back to 1080p SDR
// tone-map (0.65 * 3.6 = 2.34 <= 3.0) with standard-range + machines-too-slow
// on a 3.0 + 3.5 pair while keeping explicit HEVC HDR picks strict, and refuses
// machines-too-slow on a 2.0 + 2.0 pair that holds neither.
func TestSharedPairHDRHEVC4KFallbackToSDRToneMap(t *testing.T) {
	hevcDevice := hlsHDRDevice(
		capVideo("hevc", []string{"main-10"}, 153, 1920, 1080, "hdr10"),
		capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	type playAnswer struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		RenditionID string `json:"renditionId"`
	}

	t.Run("5.0 and 5.0 pair keeps 1080p HEVC HDR10", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Shared HDR (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 5.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 5.0, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")

		var got playAnswer
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": deploy.filmID("Shared HDR"), "device": hevcDevice,
		}), http.StatusCreated, &got)
		if got.RenditionID != "re-encoded-hevc-hdr10-1920x1080" ||
			got.How.Picture["codec"] != "hevc" || got.How.Picture["shown"] != "hdr10" {
			t.Errorf("5.0+5.0 pair = %v %v, want hevc hdr10 1920x1080", got.RenditionID, got.How.Picture)
		}
		if slices.Contains(got.How.Why, "standard-range") || slices.Contains(got.How.Why, "machines-too-slow") {
			t.Errorf("5.0+5.0 pair why = %v, unexpected fallback", got.How.Why)
		}
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("3.0 and 3.5 pair falls back to 1080p SDR tone-map and refuses explicit HDR10 pick", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Shared Fallback (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 3.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 3.5, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")
		titleID := deploy.filmID("Shared Fallback")
		versionID := deploy.onlyVersion(titleID).ID

		wantRefused(t, "explicit 1080p HEVC HDR10 on 3.0+3.5 pair", deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-1920x1080", "device": hevcDevice,
		}), http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")

		var got playAnswer
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "device": hevcDevice,
		}), http.StatusCreated, &got)
		if got.RenditionID != "re-encoded-1920x1080" ||
			got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
			t.Errorf("3.0+3.5 pair = %v %v, want h264 sdr 1920x1080", got.RenditionID, got.How.Picture)
		}
		for _, wantWhy := range []string{"fewer-lines", "standard-range", "machines-too-slow"} {
			if !slices.Contains(got.How.Why, wantWhy) {
				t.Errorf("3.0+3.5 pair fallback why = %v, missing %q", got.How.Why, wantWhy)
			}
		}
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("2.0 and 2.0 pair steps down to 720p SDR", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Shared Slow (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 2.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 2.0, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")

		var got deliveryPlay
		deploy.decode(deploy.play(deploy.credential, map[string]any{
			"titleId": deploy.filmID("Shared Slow"), "device": hevcDevice,
		}), http.StatusCreated, &got)
		if got.RenditionID != "re-encoded-1280x720" ||
			got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
			t.Errorf("2.0+2.0 pair = %v %v, want h264 sdr 1280x720", got.RenditionID, got.How.Picture)
		}
		for _, wantWhy := range []string{"fewer-lines", "standard-range", "machines-too-slow"} {
			if !slices.Contains(got.How.Why, wantWhy) {
				t.Errorf("2.0+2.0 pair fallback why = %v, missing %q", got.How.Why, wantWhy)
			}
		}
		deploy.end(deploy.credential, got.ID)
	})

	t.Run("1.5 and 1.5 pair refuses both", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Shared Too Slow (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 1.5, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 1.5, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")

		wantRefused(t, "1.5+1.5 pair refuses both HDR10 and SDR tone-map", deploy.play(deploy.credential, map[string]any{
			"titleId": deploy.filmID("Shared Too Slow"), "device": hevcDevice,
		}), http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	})

	t.Run("busy 5.0 and 5.0 pair steps automatic Play down to 1080p SDR only", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Busy Fill (2020).mp4": hdr4k(t, "pq", 2),
			"Busy HDR (2020).mp4":  hdr4k(t, "pq", 2),
			"Busy Full (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 5.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 5.0, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")

		// Viewer 1 takes a 1080p SDR tone-map (3.6 cores -> 2.34 shared per
		// worker, leaving 2.66 free: room for one more SDR tone-map, not for
		// the 7.2-core HEVC HDR10 keep at 4.68 shared).
		sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
		viewer1 := deploy.signIn()
		var fill converted
		deploy.decode(deploy.play(viewer1, map[string]any{
			"titleId": deploy.filmID("Busy Fill"), "device": sdrOnly,
		}), http.StatusCreated, &fill)
		deploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)

		// Explicit HDR10 pick stays strict 503 machines-busy.
		hdrTitle := deploy.filmID("Busy HDR")
		hdrVersion := deploy.onlyVersion(hdrTitle).ID
		viewer2 := deploy.signIn()
		wantRefused(t, "explicit HDR10 pick on busy 5.0+5.0 pair", deploy.play(viewer2, map[string]any{
			"titleId": hdrTitle, "versionId": hdrVersion, "renditionId": "re-encoded-hevc-hdr10-1920x1080", "device": hevcDevice,
		}), http.StatusServiceUnavailable, "machines-busy", "retry")

		// Automatic Play steps down to 1080p SDR tone-map with standard-range + machines-busy.
		var got playAnswer
		deploy.decode(deploy.play(viewer2, map[string]any{
			"titleId": hdrTitle, "device": hevcDevice,
		}), http.StatusCreated, &got)
		if got.RenditionID != "re-encoded-1920x1080" ||
			got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
			t.Errorf("busy 5.0+5.0 automatic Play = %v %v, want h264 sdr 1920x1080", got.RenditionID, got.How.Picture)
		}
		for _, wantWhy := range []string{"fewer-lines", "standard-range", "machines-busy"} {
			if !slices.Contains(got.How.Why, wantWhy) {
				t.Errorf("busy 5.0+5.0 automatic Play why = %v, missing %q", got.How.Why, wantWhy)
			}
		}
		if slices.Contains(got.How.Why, "machines-too-slow") {
			t.Errorf("busy 5.0+5.0 automatic Play why = %v, unexpected machines-too-slow", got.How.Why)
		}

		// With both workers now holding 4.68 cores (0.32 free), even 1080p SDR
		// is busy: automatic Play returns 503 machines-busy without falling down to 720p.
		deploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)
		viewer3 := deploy.signIn()
		wantRefused(t, "fully busy 5.0+5.0 pair stays machines-busy", deploy.play(viewer3, map[string]any{
			"titleId": deploy.filmID("Busy Full"), "device": hevcDevice,
		}), http.StatusServiceUnavailable, "machines-busy", "retry")

		deploy.end(viewer2, got.ID)
		deploy.end(viewer1, fill.ID)
	})

	t.Run("busy 5.0 and 5.0 pair with confirmed 0.60x rehearsal keeps machines-busy", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Busy Keep (2020).mp4":   hdr4k(t, "pq", 2),
			"Busy Keep 2 (2020).mp4": hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 5.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 5.0, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")
		deploy.sql(`UPDATE transcode_nodes SET start_cores = 5.0, class_cores = '{"rehearsal": 0.60}'::jsonb`)

		viewer1 := deploy.signIn()
		var keep playAnswer
		deploy.decode(deploy.play(viewer1, map[string]any{
			"titleId": deploy.filmID("Busy Keep"), "device": hevcDevice,
		}), http.StatusCreated, &keep)
		deploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)

		// A busy HDR keep whose SDR fallback fails a confirmed slow rehearsal
		// must keep returning 503 machines-busy (never 422 machines-too-slow).
		titleID := deploy.filmID("Busy Keep 2")
		versionID := deploy.onlyVersion(titleID).ID
		viewer2 := deploy.signIn()
		wantRefused(t, "busy keep with confirmed 0.60x rehearsal", deploy.play(viewer2, map[string]any{
			"titleId": titleID, "device": hevcDevice,
		}), http.StatusServiceUnavailable, "machines-busy", "retry")
		wantRefused(t, "busy keep with versionId and confirmed 0.60x rehearsal", deploy.play(viewer2, map[string]any{
			"titleId": titleID, "versionId": versionID, "device": hevcDevice,
		}), http.StatusServiceUnavailable, "machines-busy", "retry")
		deploy.end(viewer1, keep.ID)
	})

	t.Run("busy 5.0 and 5.0 pair with joining worker stays machines-busy", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Busy Join Fill (2020).mp4": hdr4k(t, "pq", 2),
			"Busy Join HDR (2020).mp4":  hdr4k(t, "pq", 2),
		}, withOptions(rigOptions{workerCores: 5.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.anotherWorker(workerOptions{cores: 5.0, memory: 8 << 30, maxProcs: 8})
		deploy.sql("UPDATE readings SET keyframes = NULL")

		sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
		viewer1 := deploy.signIn()
		var fill converted
		deploy.decode(deploy.play(viewer1, map[string]any{
			"titleId": deploy.filmID("Busy Join Fill"), "device": sdrOnly,
		}), http.StatusCreated, &fill)
		deploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)
		deploy.sql(`INSERT INTO transcode_nodes (memory_budget, scratch_budget, id, roles, store, output_version)
			VALUES (1099511627776, 1099511627776, 'joining', 'worker', '', $1)`, spec.OutputVersion)

		hdrTitle := deploy.filmID("Busy Join HDR")
		hdrVersion := deploy.onlyVersion(hdrTitle).ID
		viewer2 := deploy.signIn()
		res := deploy.play(viewer2, map[string]any{
			"titleId": hdrTitle, "device": hevcDevice,
		})
		wantRefused(t, "busy keep with joining worker", res, http.StatusServiceUnavailable, "machines-busy", "retry")
		if res.header.Get("Retry-After") == "" {
			t.Error("busy+joining refusal missing Retry-After")
		}
		resV := deploy.play(viewer2, map[string]any{
			"titleId": hdrTitle, "versionId": hdrVersion, "device": hevcDevice,
		})
		wantRefused(t, "busy keep with versionId and joining worker", resV, http.StatusServiceUnavailable, "machines-busy", "retry")
		if resV.header.Get("Retry-After") == "" {
			t.Error("busy+joining refusal with versionId missing Retry-After")
		}
		deploy.end(viewer1, fill.ID)
	})

	t.Run("multi-version 4K and 1080p HDR on busy 5.0 worker still steps down to SDR", func(t *testing.T) {
		deploy := started(t, map[string][]byte{
			"Busy Multi (2020)/Busy Multi (2020) - 4k.mp4": hdr4k(t, "pq", 2),
			"Busy Multi Fill (2020).mp4":                   hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
		}, withOptions(rigOptions{workerCores: 5.0, workerMemory: 8 << 30, maxProcs: 8}))
		deploy.put("Busy Multi (2020)/Busy Multi (2020) - 1080p.mp4", hdr1080(t, "navy", 2))
		deploy.rescan()
		deploy.sql("UPDATE readings SET keyframes = NULL")

		// Occupy 2.0 cores (3.0 free): neither 4K HDR (7.2) nor 1080p HDR (4.2)
		// fits now, while a 1080p SDR tone-map (2.0) of the 1080p version fits.
		sdrOnly := hlsHDRDevice(capVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
		viewer1 := deploy.signIn()
		var fill converted
		deploy.decode(deploy.play(viewer1, map[string]any{
			"titleId": deploy.filmID("Busy Multi Fill"), "device": sdrOnly,
		}), http.StatusCreated, &fill)
		deploy.sql(`UPDATE transcode_jobs SET state = 'running', lease_expires_at = now() + interval '1 minute' WHERE state IN ('queued','running','done')`)

		viewer2 := deploy.signIn()
		var got playAnswer
		deploy.decode(deploy.play(viewer2, map[string]any{
			"titleId": deploy.filmID("Busy Multi"), "device": hevcDevice,
		}), http.StatusCreated, &got)
		if got.How.Picture["codec"] != "h264" || got.How.Picture["shown"] != "sdr" {
			t.Errorf("multi-version busy Play = %v, want h264 sdr", got.How.Picture)
		}
		if !slices.Contains(got.How.Why, "standard-range") || !slices.Contains(got.How.Why, "machines-busy") {
			t.Errorf("multi-version busy Play why = %v, want standard-range and machines-busy", got.How.Why)
		}
		deploy.end(viewer2, got.ID)
		deploy.end(viewer1, fill.ID)
	})
}
