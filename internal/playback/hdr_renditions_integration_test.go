//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
		"file":       map[string]any{"containers": []string{}, "choosesAudio": false, "subtitles": []string{}},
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
// the 4 bpp/s data-cap ceiling, write plan revision 4 (and reject revision 5
// with WaitAgain), exclude 10-bit SDR and DV profile 5, and keep automatic
// Play on H.264 SDR.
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
				Rendition map[string]any `json:"rendition"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{
				"titleId": titleID, "versionId": versionID, "renditionId": tc.renditionID, "device": fullDevice,
			}), http.StatusCreated, &got)
			if got.Rendition["id"] != tc.renditionID {
				t.Errorf("rendition id = %v, want %s", got.Rendition["id"], tc.renditionID)
			}
			if got.How.Picture["sent"] != "re-encoded" || got.How.Picture["codec"] != tc.wantCodec ||
				got.How.Picture["shown"] != tc.wantShown || got.How.Picture["rangePreservation"] != tc.wantPreservation {
				t.Errorf("how.picture = %v, want codec=%s shown=%s rangePreservation=%s",
					got.How.Picture, tc.wantCodec, tc.wantShown, tc.wantPreservation)
			}
			same(t, "rendition.picture matches how.picture", got.Rendition["picture"], asJSON(t, got.How.Picture))
			if slices.Contains(got.How.Why, "standard-range") {
				t.Errorf("HDR re-encode unexpectedly reported standard-range in why: %v", got.How.Why)
			}
			if !slices.Contains(got.How.Why, "rendition-chosen") {
				t.Errorf("HDR re-encode missing rendition-chosen in why: %v", got.How.Why)
			}
			// HDR re-encode plans carry revision 4.
			if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, got.ID); rev != 4 {
				t.Errorf("HDR plan revision = %d, want 4", rev)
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

	// Automatic Play (no renditionId) stays H.264 SDR with plan revision 2.
	pqTitle := deploy.filmID("PQ Tide")
	pqVersion := deploy.onlyVersion(pqTitle).ID
	var auto struct {
		converted
		How struct {
			Picture map[string]any `json:"picture"`
			Why     []string       `json:"why"`
		} `json:"how"`
		Rendition map[string]any `json:"rendition"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "device": fullDevice,
	}), http.StatusCreated, &auto)
	if auto.Rendition["id"] != "re-encoded-640x360" || auto.How.Picture["codec"] != "h264" ||
		auto.How.Picture["shown"] != "sdr" || auto.How.Picture["rangePreservation"] != "range-conversion" {
		t.Errorf("automatic Play changed from H.264 SDR: rendition=%v picture=%v", auto.Rendition, auto.How.Picture)
	}
	if rev := deploy.count(`SELECT (plan->>'revision')::int FROM playbacks WHERE id = $1::uuid`, auto.ID); rev != 2 {
		t.Errorf("SDR plan revision = %d, want 2", rev)
	}
	deploy.end(deploy.credential, auto.ID)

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
		Rendition map[string]any `json:"rendition"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": pqTitle, "versionId": pqVersion, "renditionId": "re-encoded-hevc-hdr10-640x360",
		"maxBitrate": 1_392_000, "device": fullDevice,
	}), http.StatusCreated, &cappedHDR)
	if cappedHDR.Rendition["id"] != "re-encoded-hevc-hdr10-640x360" {
		t.Errorf("capped HDR rendition = %v", cappedHDR.Rendition)
	}
	// A stored plan at revision 5 (> planRevision 4) answers 503 WaitAgain on OpenLink.
	deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{revision}', '5'::jsonb) WHERE id = $1::uuid`, cappedHDR.ID)
	if got := fetch(t, deploy.base, cappedHDR.Link, nil); got.status != http.StatusServiceUnavailable {
		t.Errorf("fetching revision 5 plan = %d %s, want 503 WaitAgain", got.status, got.body)
	}
	deploy.end(deploy.credential, cappedHDR.ID)
}

// With prepare = 1080p enabled (both ready and on-demand), an explicit HDR
// pick delivers HDR or an admission refusal, never swaps to the prepared SDR
// rendition, and never calls SelectPrepared for it.
func TestExplicitHDRPickNeverSwapsToPreparedSDRRendition(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Prep HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 8, maxProcs: 16, sweepEvery: 300 * time.Millisecond}), preparing)
	deploy.waitForPrepared(1)

	// Backdate kept_at so we can prove SelectPrepared is not called by an explicit HDR pick.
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
		Rendition map[string]any `json:"rendition"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": versionID, "renditionId": "re-encoded-hevc-hdr10-640x360", "device": device,
	}), http.StatusCreated, &got)
	if got.How.Picture["codec"] != "hevc" || got.How.Picture["shown"] != "hdr10" ||
		got.Rendition["id"] != "re-encoded-hevc-hdr10-640x360" {
		t.Errorf("explicit HDR pick with ready prepared SDR got picture=%v rendition=%v", got.How.Picture, got.Rendition)
	}
	if deploy.count(`SELECT count(*) FROM prepared_renditions WHERE kept_at > now() - interval '1 day'`) != 0 {
		t.Error("explicit HDR pick refreshed prepared SDR rendition kept_at")
	}
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->'streams'->'p'->'spec'->>'Prepared')::boolean, false)`, got.ID) != 0 {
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
	if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND COALESCE((plan->'streams'->'p'->'spec'->>'Prepared')::boolean, false)`, got.ID) != 0 {
		t.Error("explicit HDR pick triggered on-demand prepared SDR spec")
	}
	deploy.end(deploy.credential, got.ID)

	// Even when a ready prepared SDR rendition exists and the worker is too small
	// to hold the explicit HEVC HDR pick (4.2 cores), Play refuses machines-too-slow
	// rather than silently substituting the prepared SDR rendition.
	slowDeploy := started(t, map[string][]byte{
		"Slow Prep HDR (2020).mp4": hdrFixture(t, testenv.HDRFilm{Base: "pq", Seconds: 4}),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, sweepEvery: 300 * time.Millisecond}), preparing)
	slowDeploy.waitForPrepared(1)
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
