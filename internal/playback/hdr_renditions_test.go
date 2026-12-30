package playback

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// 10-bit HDR re-encode renditions are listed only for HDR10/HLG films (and
// HDR10+/DV compatible base layers) when the device declares HEVC Main 10 or
// AV1 Main showing that range at the required size, level, and frame rate.
// Never offered for SDR, 10-bit BT.709 SDR, DV profile 5/10.0, or DV 8.2.
func TestHDRRenditionListingRules(t *testing.T) {
	hevcHDR10 := renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10")
	hevcHLG := renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hlg")
	hevc8Bit := renditionVideo("hevc", []string{"main"}, 153, 3840, 2160, "sdr", "hdr10")
	av1HDR10 := renditionVideo("av1", []string{"main"}, 13, 3840, 2160, "sdr", "hdr10")
	h264SDR := renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr")

	hdrIDs := func(renditions []Rendition) []string {
		var ids []string
		for _, r := range renditions {
			if r.Picture.Sent == "re-encoded" && r.Picture.Shown != "sdr" {
				ids = append(ids, r.ID)
			}
		}
		return ids
	}

	// 10-bit BT.709 SDR film gets zero HDR renditions even on an HEVC Main 10 + AV1 HDR10 device.
	sdr10Version, sdr10Found := renditionFilm(3840, 2160, "hevc", "Main 10", 153, "bt709")
	sdr10Found.Reading.Picture.BitDepth = 10
	if got := hdrIDs(renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), sdr10Version, sdr10Found)); len(got) != 0 {
		t.Errorf("10-bit BT.709 SDR offered HDR renditions: %v", got)
	}

	// DV profile 5 (compat 0) gets zero re-encodes at all.
	dv5Version, dv5Found := ranged(spec.PQ, false, &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0})
	if got := hdrIDs(renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), dv5Version, dv5Found)); len(got) != 0 {
		t.Errorf("DV profile 5 offered HDR renditions: %v", got)
	}

	// DV 8.2 (SDR base layer) gets zero HDR renditions.
	dv82Version, dv82Found := ranged("bt709", false, &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 2})
	if got := hdrIDs(renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), dv82Version, dv82Found)); len(got) != 0 {
		t.Errorf("DV 8.2 offered HDR renditions: %v", got)
	}

	// HEVC 8-bit Main (without main-10) gets zero HEVC HDR renditions.
	pqVersion, pqFound := ranged(spec.PQ, false, nil)
	if got := hdrIDs(renditionsFor(renditionDevice(hevc8Bit, h264SDR), pqVersion, pqFound)); len(got) != 0 {
		t.Errorf("HEVC 8-bit main offered HDR renditions: %v", got)
	}

	// HLG film on HDR10-only device gets zero HDR renditions; on HLG device gets HLG renditions.
	hlgVersion, hlgFound := ranged(spec.HLG, false, nil)
	if got := hdrIDs(renditionsFor(renditionDevice(hevcHDR10, h264SDR), hlgVersion, hlgFound)); len(got) != 0 {
		t.Errorf("HLG film on HDR10-only device offered HDR renditions: %v", got)
	}
	if got := hdrIDs(renditionsFor(renditionDevice(hevcHLG, h264SDR), hlgVersion, hlgFound)); len(got) != 6 || got[0] != "re-encoded-hevc-hlg-2560x1440" {
		t.Errorf("HLG film on HLG device = %v, want 6 hevc-hlg renditions starting at 1440p", got)
	}

	// Device declaring both HEVC Main 10 and AV1 Main HDR10 lists both distinct codecs
	// up to 1440p below the playable 4K original, including AV1 level 2.0 at 426x238,
	// while H.264 SDR stays capped at 1080p.
	both := renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), pqVersion, pqFound)
	for _, wantID := range []string{
		"re-encoded-av1-hdr10-2560x1440",
		"re-encoded-hevc-hdr10-2560x1440",
		"re-encoded-av1-hdr10-1920x1080",
		"re-encoded-av1-hdr10-426x238",
		"re-encoded-hevc-hdr10-1920x1080",
		"re-encoded-1920x1080",
	} {
		if findRendition(both, wantID) == nil {
			t.Errorf("missing expected rendition %q in %+v", wantID, hdrIDs(both))
		}
	}
	if findRendition(both, "re-encoded-2560x1440") != nil || findRendition(both, "re-encoded-3840x2160") != nil {
		t.Errorf("H.264 SDR unexpectedly offered above-1080p rendition in %+v", both)
	}

	// When original cannot be copied over HLS (e.g. missing keyframes), 4K HDR
	// re-encodes at 3840x2160 are offered while a 1080p source is never upscaled.
	noCopyFound := pqFound
	noCopyFound.Keyframes = nil
	noCopy := renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), pqVersion, noCopyFound)
	for _, wantID := range []string{"re-encoded-av1-hdr10-3840x2160", "re-encoded-hevc-hdr10-3840x2160"} {
		if findRendition(noCopy, wantID) == nil {
			t.Errorf("missing 4K HDR rendition %q when copy unavailable: %+v", wantID, hdrIDs(noCopy))
		}
	}
	pq1080Version, pq1080Found := renditionFilm(1920, 1080, "hevc", "Main 10", 120, spec.PQ)
	pq1080Found.Keyframes = nil
	noUpscale := renditionsFor(renditionDevice(hevcHDR10, av1HDR10, h264SDR), pq1080Version, pq1080Found)
	for _, r := range noUpscale {
		if r.Picture.Width > 1920 || r.Picture.Height > 1080 {
			t.Errorf("1080p source was upscaled to %s (%dx%d)", r.ID, r.Picture.Width, r.Picture.Height)
		}
	}

	// Level gate: HEVC MaxLevel 150 (5.0, max 25 Mbps) admits 1440p (14.7 Mbps)
	// and scope 3840x1600 (24.6 Mbps), but refuses 3840x2160 (33.2 Mbps, needs L5.1).
	hevcL50 := renditionVideo("hevc", []string{"main-10"}, 150, 3840, 2160, "hdr10")
	l50 := renditionsFor(renditionDevice(hevcL50), pqVersion, noCopyFound)
	if findRendition(l50, "re-encoded-hevc-hdr10-3840x2160") != nil {
		t.Error("HEVC MaxLevel 150 offered 3840x2160 HDR rendition")
	}
	if findRendition(l50, "re-encoded-hevc-hdr10-2560x1440") == nil {
		t.Error("HEVC MaxLevel 150 did not offer 2560x1440 HDR rendition")
	}

	// Level gate: HEVC MaxLevel 93 (3.1) admits 720p but refuses 1080p (needs 120).
	hevcL31 := renditionVideo("hevc", []string{"main-10"}, 93, 1920, 1080, "hdr10")
	lowLevel := renditionsFor(renditionDevice(hevcL31), pqVersion, pqFound)
	if findRendition(lowLevel, "re-encoded-hevc-hdr10-1920x1080") != nil {
		t.Error("HEVC MaxLevel 93 offered 1080p HDR rendition")
	}
	if findRendition(lowLevel, "re-encoded-hevc-hdr10-1280x720") == nil {
		t.Error("HEVC MaxLevel 93 did not offer 720p HDR rendition")
	}

	// Frame-rate gate: 60 fps film on a 30 fps HDR entry gets zero HDR renditions.
	pq60Version, pq60Found := ranged(spec.PQ, false, nil)
	pq60Found.Reading.Picture.FrameRate = 60
	hevc30fps := VideoCapability{Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
		MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 30, Ranges: []string{"hdr10"}}
	if got := hdrIDs(renditionsFor(renditionDevice(hevc30fps, h264SDR), pq60Version, pq60Found)); len(got) != 0 {
		t.Errorf("60 fps film on 30 fps HDR entry offered HDR renditions: %v", got)
	}
}

// HDR re-encode rangePreservation reports full-preservation for HDR10/HLG,
// base-layer-preservation for HDR10+ and DV compatible base layers, and
// range-conversion only when tone-mapped to SDR.
func TestHDRReencodeRangePreservation(t *testing.T) {
	hdr10 := media.Picture{Transfer: spec.PQ}
	hlg := media.Picture{Transfer: spec.HLG}
	hdr10Plus := media.Picture{Transfer: spec.PQ, HDR10Plus: true}
	for _, tc := range []struct {
		name    string
		picture media.Picture
		shown   string
		want    string
	}{
		{"HDR10 re-encoded as HDR10", hdr10, "hdr10", fullPreservation},
		{"HLG re-encoded as HLG", hlg, "hlg", fullPreservation},
		{"HDR10+ re-encoded as HDR10", hdr10Plus, "hdr10", baseLayerPreservation},
		{"DV 8.1 re-encoded as HDR10", dolbyVisionOf(spec.PQ, 8, 1), "hdr10", baseLayerPreservation},
		{"DV 7 re-encoded as HDR10", dolbyVisionOf(spec.PQ, 7, 6), "hdr10", baseLayerPreservation},
		{"DV 10.1 re-encoded as HDR10", dolbyVisionOf(spec.PQ, 10, 1), "hdr10", baseLayerPreservation},
		{"DV 8.4 re-encoded as HLG", dolbyVisionOf(spec.HLG, 8, 4), "hlg", baseLayerPreservation},
		{"DV 10.4 re-encoded as HLG", dolbyVisionOf(spec.HLG, 10, 4), "hlg", baseLayerPreservation},
		{"HDR10 tone-mapped to SDR", hdr10, "sdr", rangeConversion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rangePreservation(tc.picture, tc.shown, true); got != tc.want {
				t.Errorf("rangePreservation = %q, want %q", got, tc.want)
			}
		})
	}
}

// renditionFitsCap uses 4 bits/pixel/sec + 25% headroom for 10-bit HDR
// re-encodes (up to 3840x2160) and keeps 6 bits/pixel/sec for H.264 SDR.
func TestHDRRenditionCapUsesFourBitsPerPixel(t *testing.T) {
	// 4K: (3840*2160*4 + 192000) * 1.25 = 41,712,000.
	hdr4K := Rendition{Picture: RenditionPicture{Sent: "re-encoded", Codec: "av1", Width: 3840, Height: 2160, Shown: "hdr10"}}
	if !renditionFitsCap(hdr4K, 41_712_000) {
		t.Error("4K HDR did not fit 41,712,000 cap")
	}
	if renditionFitsCap(hdr4K, 41_711_999) {
		t.Error("4K HDR fit 41,711,999 cap")
	}
	// 1440p: (2560*1440*4 + 192000) * 1.25 = 18,672,000.
	hdr1440 := Rendition{Picture: RenditionPicture{Sent: "re-encoded", Codec: "hevc", Width: 2560, Height: 1440, Shown: "hdr10"}}
	if !renditionFitsCap(hdr1440, 18_672_000) {
		t.Error("1440p HDR did not fit 18,672,000 cap")
	}
	if renditionFitsCap(hdr1440, 18_671_999) {
		t.Error("1440p HDR fit 18,671,999 cap")
	}
	// 1080p: (1920*1080*4 + 192000) * 1.25 = 10,608,000.
	hdr1080 := Rendition{Picture: RenditionPicture{Sent: "re-encoded", Codec: "hevc", Width: 1920, Height: 1080, Shown: "hdr10"}}
	if !renditionFitsCap(hdr1080, 10_608_000) {
		t.Error("1080p HDR did not fit 10,608,000 cap")
	}
	if renditionFitsCap(hdr1080, 10_607_999) {
		t.Error("1080p HDR fit 10,607,999 cap")
	}
	sdr1080 := Rendition{Picture: RenditionPicture{Sent: "re-encoded", Codec: "h264", Width: 1920, Height: 1080, Shown: "sdr"}}
	if renditionFitsCap(sdr1080, 10_608_000) {
		t.Error("1080p SDR fit 10,608,000 cap (needs 15,792,000)")
	}
}

// Explicit HDR pick answers its own distinct rendition id with matching codec,
// hdr, shown, and rangePreservation, and refuses unavailable picks without
// substituting SDR or another codec.
func TestExplicitHDRRenditionAnswerAndStrictRefusal(t *testing.T) {
	version, found := ranged(spec.PQ, true, nil)
	device := renditionDevice(
		renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)

	// Confirm answer + renditionOfStarted for an HDR10+ film re-encoded as HEVC HDR10.
	chosen := candidate{version: version, copy: found, conversion: &conversion{
		reencoded: true,
		made:      spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "hevc", spec.PQ),
		picture: PictureSent{Codec: "hevc", Width: 1920, Height: 1080, HDR: "hdr10-plus", Shown: "hdr10",
			FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160},
		sound: SoundSent{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
	}}
	started := answer(Request{TitleID: "title", Device: device}, chosen, nil, 0)
	if started.Rendition.ID != "re-encoded-hevc-hdr10-1920x1080" ||
		started.Rendition.Picture.Codec != "hevc" ||
		started.Rendition.Picture.Shown != "hdr10" ||
		started.Rendition.Picture.HDR != "hdr10-plus" ||
		started.Rendition.Picture.RangePreservation != baseLayerPreservation ||
		started.Picture.RangePreservation != baseLayerPreservation {
		t.Errorf("HDR started answer = %+v", started)
	}

	// Picking AV1 HDR10 on an HEVC-only device refuses rendition-unavailable, never substitutes HEVC or SDR.
	av1ID := "re-encoded-av1-hdr10-1920x1080"
	req := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device, VersionID: version.ID, RenditionID: &av1ID}
	each := assess(req, version, []collection.Copy{found})
	if err := (&Service{}).withRendition(context.Background(), Who{}, req, &each); err != nil {
		t.Fatal(err)
	}
	if each.refusal != RenditionUnavailable || each.conversion != nil {
		t.Errorf("unavailable AV1 HDR pick = (%s, %v), want rendition-unavailable and nil conversion", each.refusal, each.conversion)
	}
}

// planOf writes plan revision 6 only for prepared 10-bit HDR re-encode plans,
// revision 5 for live above-1080p 10-bit HDR re-encode plans, revision 4 for
// live <=1080p 10-bit HDR re-encode plans, and keeps all other plans (including
// prepared SDR) at revision 2 (or 3 with WebVTT).
func TestPlanRevisionBySpecKind(t *testing.T) {
	version, found := ranged(spec.PQ, false, nil)
	sdrSpec := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000, ToneMap: spec.PQ}.Framed(1920, 1080, 40, "hevc")
	preparedSDR := sdrSpec
	preparedSDR.Prepared = true
	hdr1080 := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "hevc", spec.PQ)
	hdr1440 := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(2560, 1440, 12, "hevc", "av1", spec.PQ)
	hdrScope1440 := spec.Spec{SourceHeight: 1606, AudioBitrate: 192_000}.FramedHDR(2560, 1070, 12, "hevc", "av1", spec.PQ)
	hdr4K := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(3840, 2160, 13, "hevc", "av1", spec.PQ)
	preparedHDR1080 := hdr1080
	preparedHDR1080.Prepared = true
	preparedHDR4K := hdr4K
	preparedHDR4K.Prepared = true
	subIdx := 2

	filePlan := planOf(candidate{version: version, copy: found}, Started{Delivery: "file"})
	if filePlan.Revision != 2 {
		t.Errorf("file plan revision = %d, want 2", filePlan.Revision)
	}
	webVTTPlan := planOf(candidate{version: version, copy: found, webVTT: &subIdx}, Started{Delivery: "file"})
	if webVTTPlan.Revision != 3 {
		t.Errorf("webvtt plan revision = %d, want 3", webVTTPlan.Revision)
	}
	for name, s := range map[string]spec.Spec{"SDR": sdrSpec, "prepared SDR": preparedSDR} {
		p := planOf(candidate{version: version, copy: found, conversion: &conversion{made: s, reencoded: true}}, Started{Delivery: "hls"})
		if p.Revision != 2 {
			t.Errorf("%s re-encode plan revision = %d, want 2", name, p.Revision)
		}
	}
	hdrPlan := planOf(candidate{version: version, copy: found, conversion: &conversion{made: hdr1080, reencoded: true}}, Started{Delivery: "hls"})
	if hdrPlan.Revision != 4 {
		t.Errorf("1080p HDR re-encode plan revision = %d, want 4", hdrPlan.Revision)
	}
	hdrWithVTT := planOf(candidate{version: version, copy: found, webVTT: &subIdx, conversion: &conversion{made: hdr1080, reencoded: true}}, Started{Delivery: "hls"})
	if hdrWithVTT.Revision != 4 {
		t.Errorf("1080p HDR re-encode + webvtt plan revision = %d, want 4", hdrWithVTT.Revision)
	}
	for name, s := range map[string]spec.Spec{"1440p": hdr1440, "scope 1440p": hdrScope1440, "4K": hdr4K} {
		p := planOf(candidate{version: version, copy: found, conversion: &conversion{made: s, reencoded: true}}, Started{Delivery: "hls"})
		if p.Revision != 5 {
			t.Errorf("%s HDR re-encode plan revision = %d, want 5", name, p.Revision)
		}
	}
	for name, s := range map[string]spec.Spec{"prepared 1080p HDR": preparedHDR1080, "prepared 4K HDR": preparedHDR4K} {
		p := planOf(candidate{version: version, copy: found, conversion: &conversion{made: s, reencoded: true, prepared: true}}, Started{Delivery: "hls"})
		if p.Revision != 6 {
			t.Errorf("%s plan revision = %d, want 6", name, p.Revision)
		}
	}
}

// inputsOf records VideoCodec in specSummary for machines-too-slow refusals.
func TestInputsOfRecordsHDRVideoCodec(t *testing.T) {
	hdrSpec := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "hevc", spec.PQ)
	inputs := inputsOf(MachinesTooSlow, transcode.Admission{Cost: hdrSpec.Cost()}, hdrSpec)
	if inputs == nil || inputs.Spec.VideoCodec != "hevc" || inputs.Spec.HDR != spec.PQ {
		t.Errorf("inputsOf = %+v, want VideoCodec=hevc HDR=%s", inputs, spec.PQ)
	}
}

// reencodeFailures.withholds keeps HDR and SDR failures isolated and, when no
// 7-day record exists for a bare "re-encoded" report, withholds HDR keeps while
// permitting one compatible SDR fallback on HDR-capable devices.
func TestReencodeFailurePolicyByPictureKind(t *testing.T) {
	hdrFailed := reencodeFailures{failed: map[string]bool{"hevc:hdr10": true}}
	if !hdrFailed.withholds("hevc", "hdr10", true) || hdrFailed.withholds("h264", "sdr", true) || hdrFailed.withholds("av1", "hdr10", true) {
		t.Error("hevc:hdr10 failure must withhold only hevc:hdr10")
	}
	sdrFailed := reencodeFailures{failed: map[string]bool{"h264:sdr": true}}
	if !sdrFailed.withholds("h264", "sdr", true) || sdrFailed.withholds("hevc", "hdr10", true) {
		t.Error("h264:sdr failure must withhold only h264:sdr")
	}
	expiredBare := reencodeFailures{withholdHDR: true}
	if !expiredBare.withholds("hevc", "hdr10", true) || !expiredBare.withholds("av1", "hdr10", true) {
		t.Error("expired bare re-encoded report must withhold HDR keeps")
	}
	if expiredBare.withholds("h264", "sdr", true) {
		t.Error("expired bare re-encoded report must allow compatible SDR fallback on HDR-capable device")
	}
	if !expiredBare.withholds("h264", "sdr", false) {
		t.Error("expired bare re-encoded report on SDR-only device/film must withhold SDR")
	}
}

// Automatic re-encode option ordering prefers 10-bit HDR over H.264 SDR,
// ranks larger pixel area first among HDR codecs and prefers AV1 over HEVC at
// equal size, steps down on tight MaxLevel, uses 4 bpp/s cap boxes for HDR
// (so a smaller HDR keep outranks a larger SDR re-encode), honours per-kind
// failure memory and expired bare reports, and excludes 10-bit SDR, DV 5, and
// DV 8.2 from HDR keeps.
func TestAutomaticReencodeOptionsOrderingCapsAndFailures(t *testing.T) {
	pq4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: spec.PQ}
	hlg4k := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: spec.HLG}
	sdr10 := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: "bt709"}
	dv5 := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: spec.PQ,
		DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}}
	dv82 := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: 24, BitDepth: 10, Transfer: "bt709",
		DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 2}}

	av1HDR := renditionVideo("av1", []string{"main"}, 13, 3840, 2160, "hdr10", "hlg")
	hevcHDR := renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "hdr10", "hlg")
	h264SDR := renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr")

	describe := func(opts []reencodeOption) []string {
		out := make([]string, len(opts))
		for i, o := range opts {
			out[i] = reencodedRenditionID(o.target.codec, o.target.shown, o.width, o.height)
		}
		return out
	}

	// Both AV1 and HEVC on a 4K device: 4K -> 1440p -> 1080p, AV1 before HEVC at equal size, then SDR 1080p -> 720p.
	both := renditionDevice(hevcHDR, av1HDR, h264SDR)
	if got, want := describe(automaticReencodeOptions(both, pq4k, 0, reencodeFailures{})),
		[]string{
			"re-encoded-av1-hdr10-3840x2160", "re-encoded-hevc-hdr10-3840x2160",
			"re-encoded-av1-hdr10-2560x1440", "re-encoded-hevc-hdr10-2560x1440",
			"re-encoded-av1-hdr10-1920x1080", "re-encoded-hevc-hdr10-1920x1080",
			"re-encoded-1920x1080", "re-encoded-1280x720",
		}; !slicesEqual(got, want) {
		t.Errorf("both equal size = %v, want %v", got, want)
	}

	// Scope 4K (3840x1600) keeps aspect ratio without letterboxing across 4K -> 1440p -> 1080p and SDR 1080p -> 720p.
	pqScope := pq4k
	pqScope.Height = 1600
	if got, want := describe(automaticReencodeOptions(renditionDevice(av1HDR, h264SDR), pqScope, 0, reencodeFailures{})),
		[]string{
			"re-encoded-av1-hdr10-3840x1600",
			"re-encoded-av1-hdr10-2560x1066",
			"re-encoded-av1-hdr10-1920x800",
			"re-encoded-1920x800",
			"re-encoded-1280x532",
		}; !slicesEqual(got, want) {
		t.Errorf("scope 4K step-down = %v, want %v", got, want)
	}

	// HLG film selects HLG range with 4K -> 1440p -> 1080p, AV1 before HEVC before SDR 1080p -> 720p.
	if got, want := describe(automaticReencodeOptions(both, hlg4k, 0, reencodeFailures{})),
		[]string{
			"re-encoded-av1-hlg-3840x2160", "re-encoded-hevc-hlg-3840x2160",
			"re-encoded-av1-hlg-2560x1440", "re-encoded-hevc-hlg-2560x1440",
			"re-encoded-av1-hlg-1920x1080", "re-encoded-hevc-hlg-1920x1080",
			"re-encoded-1920x1080", "re-encoded-1280x720",
		}; !slicesEqual(got, want) {
		t.Errorf("HLG both equal size = %v, want %v", got, want)
	}

	// Larger HDR codec (HEVC 4K/1440p/1080p) outranks smaller HDR codec (AV1 720p), all before SDR 1080p -> 720p.
	av1720 := renditionVideo("av1", []string{"main"}, 13, 1280, 720, "hdr10")
	if got, want := describe(automaticReencodeOptions(renditionDevice(av1720, hevcHDR, h264SDR), pq4k, 0, reencodeFailures{})),
		[]string{
			"re-encoded-hevc-hdr10-3840x2160", "re-encoded-hevc-hdr10-2560x1440",
			"re-encoded-hevc-hdr10-1920x1080", "re-encoded-av1-hdr10-1280x720",
			"re-encoded-1920x1080", "re-encoded-1280x720",
		}; !slicesEqual(got, want) {
		t.Errorf("HEVC 4K vs AV1 720p = %v, want %v", got, want)
	}

	// Tight MaxLevel (HEVC L5.0 = 150 on a 4K entry) steps down to 1440p -> 1080p HDR, then SDR 1080p -> 720p.
	hevcL50 := renditionVideo("hevc", []string{"main-10"}, 150, 3840, 2160, "hdr10")
	if got, want := describe(automaticReencodeOptions(renditionDevice(hevcL50, h264SDR), pq4k, 0, reencodeFailures{})),
		[]string{"re-encoded-hevc-hdr10-2560x1440", "re-encoded-hevc-hdr10-1920x1080", "re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("HEVC L5.0 step-down = %v, want %v", got, want)
	}

	// Tight MaxLevel (HEVC L3.1 = 93 on a 1080p entry) steps down to 720p HDR and still outranks 1080p SDR.
	hevcL31 := renditionVideo("hevc", []string{"main-10"}, 93, 1920, 1080, "hdr10")
	if got, want := describe(automaticReencodeOptions(renditionDevice(hevcL31, h264SDR), pq4k, 0, reencodeFailures{})),
		[]string{"re-encoded-hevc-hdr10-1280x720", "re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("HEVC L3.1 step-down = %v, want %v", got, want)
	}

	// Capped at 20 Mbps: HDR fits 1440p (18,672,000) -> 1080p, SDR fits 1080p (15,792,000) -> 720p.
	if got, want := describe(automaticReencodeOptions(both, pq4k, 20_000_000, reencodeFailures{})),
		[]string{
			"re-encoded-av1-hdr10-2560x1440", "re-encoded-hevc-hdr10-2560x1440",
			"re-encoded-av1-hdr10-1920x1080", "re-encoded-hevc-hdr10-1920x1080",
			"re-encoded-1920x1080", "re-encoded-1280x720",
		}; !slicesEqual(got, want) {
		t.Errorf("capped 20 Mbps = %v, want %v", got, want)
	}

	// Capped at 5 Mbps: HDR uses 4 bpp/s (720p fits 4,848,000), SDR uses 6 bpp/s (540p fits 4,128,000).
	if got, want := describe(automaticReencodeOptions(both, pq4k, 5_000_000, reencodeFailures{})),
		[]string{"re-encoded-av1-hdr10-1280x720", "re-encoded-hevc-hdr10-1280x720", "re-encoded-960x540"}; !slicesEqual(got, want) {
		t.Errorf("capped 5 Mbps = %v, want %v", got, want)
	}

	// Capped at 16 Mbps with HEVC 720p + H.264 1080p: smaller 720p HDR still outranks 1080p SDR -> 720p SDR.
	hevc720 := renditionVideo("hevc", []string{"main-10"}, 153, 1280, 720, "hdr10")
	if got, want := describe(automaticReencodeOptions(renditionDevice(hevc720, h264SDR), pq4k, 16_000_000, reencodeFailures{})),
		[]string{"re-encoded-hevc-hdr10-1280x720", "re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("capped smaller HDR vs larger SDR = %v, want %v", got, want)
	}

	// Failure memory cascades AV1 -> HEVC -> SDR 1080p -> 720p, and expired bare report withholds HDR keeps.
	if got, want := describe(automaticReencodeOptions(both, pq4k, 0, reencodeFailures{failed: map[string]bool{"av1:hdr10": true}})),
		[]string{"re-encoded-hevc-hdr10-3840x2160", "re-encoded-hevc-hdr10-2560x1440", "re-encoded-hevc-hdr10-1920x1080", "re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("AV1 withheld = %v, want %v", got, want)
	}
	if got, want := describe(automaticReencodeOptions(both, pq4k, 0, reencodeFailures{failed: map[string]bool{"av1:hdr10": true, "hevc:hdr10": true}})),
		[]string{"re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("both HDR withheld = %v, want %v", got, want)
	}
	if got, want := describe(automaticReencodeOptions(both, pq4k, 0, reencodeFailures{withholdHDR: true})),
		[]string{"re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("expired bare withholdHDR = %v, want %v", got, want)
	}
	if got, want := describe(automaticReencodeOptions(both, pq4k, 0, reencodeFailures{failed: map[string]bool{"h264:sdr": true}})),
		[]string{
			"re-encoded-av1-hdr10-3840x2160", "re-encoded-hevc-hdr10-3840x2160",
			"re-encoded-av1-hdr10-2560x1440", "re-encoded-hevc-hdr10-2560x1440",
			"re-encoded-av1-hdr10-1920x1080", "re-encoded-hevc-hdr10-1920x1080",
		}; !slicesEqual(got, want) {
		t.Errorf("SDR withheld = %v, want %v", got, want)
	}

	// SDR-only device on 4K HDR gets 1080p -> 720p step-down; 1080p HDR and 720p device stay single-option.
	sdrOnly := renditionDevice(h264SDR)
	if got, want := describe(automaticReencodeOptions(sdrOnly, pq4k, 0, reencodeFailures{})),
		[]string{"re-encoded-1920x1080", "re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("SDR-only 4K HDR = %v, want %v", got, want)
	}
	pq1080 := pq4k
	pq1080.Width, pq1080.Height = 1920, 1080
	if got, want := describe(automaticReencodeOptions(sdrOnly, pq1080, 0, reencodeFailures{})),
		[]string{"re-encoded-1920x1080"}; !slicesEqual(got, want) {
		t.Errorf("SDR-only 1080p HDR = %v, want %v", got, want)
	}
	h264720 := renditionVideo("h264", []string{"high"}, 41, 1280, 720, "sdr")
	if got, want := describe(automaticReencodeOptions(renditionDevice(h264720), pq4k, 0, reencodeFailures{})),
		[]string{"re-encoded-1280x720"}; !slicesEqual(got, want) {
		t.Errorf("SDR-only 720p device on 4K HDR = %v, want %v", got, want)
	}

	// Excluded sources: 10-bit SDR and DV 8.2 get SDR only; DV 5 gets nothing.
	if got, want := describe(automaticReencodeOptions(both, sdr10, 0, reencodeFailures{})),
		[]string{"re-encoded-1920x1080"}; !slicesEqual(got, want) {
		t.Errorf("10-bit SDR = %v, want %v", got, want)
	}
	if got, want := describe(automaticReencodeOptions(both, dv82, 0, reencodeFailures{})),
		[]string{"re-encoded-1920x1080"}; !slicesEqual(got, want) {
		t.Errorf("DV 8.2 = %v, want %v", got, want)
	}
	if got := automaticReencodeOptions(both, dv5, 0, reencodeFailures{}); len(got) != 0 {
		t.Errorf("DV 5 = %v, want empty", got)
	}
}

func slicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
