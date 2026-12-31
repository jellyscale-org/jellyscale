package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func TestBuiltinReadinessProfilesAndResolution(t *testing.T) {
	profiles := BuiltinReadinessProfiles()
	if len(profiles) != 3 {
		t.Fatalf("got %d built-in profiles, want 3", len(profiles))
	}
	wantNames := []string{"web-sdr", "tv-4k-hdr", "home-theater-earc"}
	for i, want := range wantNames {
		if profiles[i].Name != want {
			t.Fatalf("profile[%d] = %q, want %q", i, profiles[i].Name, want)
		}
		if !profiles[i].Device.SeparateAudio() {
			t.Errorf("profile %q must enable separateAudio", want)
		}
		if !profiles[i].Device.drawsWebVTT() || !profiles[i].Device.drawsBitmapCues() {
			t.Errorf("profile %q must declare webvtt and bitmap-cues-png", want)
		}
	}
	if profiles[0].Device.declaresLosslessAudio() || profiles[1].Device.declaresLosslessAudio() {
		t.Fatal("web-sdr and tv-4k-hdr must not declare lossless audio")
	}
	if !profiles[2].Device.declaresLosslessAudio() {
		t.Fatal("home-theater-earc must declare lossless audio")
	}

	// Custom device appended and unknown profile rejected.
	custom := ReadinessProfile{Name: "handheld", Device: webSDRDevice()}
	resolved, err := ResolveReadinessProfiles([]string{"web-sdr"}, []ReadinessProfile{custom})
	if err != nil || len(resolved) != 2 || resolved[1].Name != "handheld" || !resolved[1].Custom {
		t.Fatalf("ResolveReadinessProfiles = (%+v, %v)", resolved, err)
	}
	if _, err := ResolveReadinessProfiles([]string{"unknown-profile"}, nil); err == nil {
		t.Fatal("expected error for unknown profile")
	}
	if _, err := ResolveReadinessProfiles(nil, nil); err == nil {
		t.Fatal("expected error when no profiles selected")
	}
}

func TestReadinessDVProfilesAndLosslessAudioClassification(t *testing.T) {
	lengthMs := int64(600_000)
	videoEnd := lengthMs * ticksPerMs
	const enoughMem = int64(8) * 1024 * 1024 * 1024
	const enoughScratch = int64(32) * 1024 * 1024 * 1024
	bigWorker := transcode.ClusterSnapshot{
		OutputVersion:   spec.OutputVersion,
		LiveWorkerCount: 1,
		Nodes: []transcode.ClusterNode{{
			ID: "w1", Cores: 32, Start: 32, Memory: enoughMem, Scratch: enoughScratch,
		}},
	}
	profiles := BuiltinReadinessProfiles()
	opts := ReadinessOptions{Profiles: profiles, Scope: ReadinessScopeAll}

	makeCopy := func(container string, pic media.Picture, audio ...media.Track) (collection.Version, collection.Copy, readinessRow) {
		reading := media.Reading{Picture: &pic, Tracks: audio}
		v := collection.VersionFromReading("ver-1", "tl-1", &lengthMs, reading, "")
		c := collection.Copy{
			ID: "copy-1", VersionID: "ver-1", TrackList: "tl-1", Location: "films",
			Key: "Sample (2026)." + container, Token: "etag-1", Size: 1000,
			Container: container, VideoEndTicks: videoEnd, Reading: reading,
		}
		row := readinessRow{
			copyID: c.ID, itemID: "item-1", readingID: "ver-1", location: "films",
			storeKey: c.Key, token: c.Token, state: "present", readingState: "read",
			container: container, lengthMs: &lengthMs, videoEnd: &videoEnd,
			keyframeState: "read", cueState: "read", hasFirstKeyframe: true,
			keyframesCuttable: true, readingCurrent: true,
		}
		return v, c, row
	}

	t.Run("DV Profile 5 emits dv-no-base-layer and is unplayable on web-sdr", func(t *testing.T) {
		pic := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
			DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0},
		}
		v, c, row := makeCopy("mp4", pic, media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Default: true})
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}, {Profile: "tv-4k-hdr"}, {Profile: "home-theater-earc"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Amber Horizon"}, "Amber Horizon", "films", v, c, row, nil, bigWorker, opts, &report)
		if !hasCategory(report.Findings, CatDVNoBaseLayer) {
			t.Fatalf("expected %s, got %+v", CatDVNoBaseLayer, report.Findings)
		}
		if report.Profiles[0].Unplayable != 1 {
			t.Errorf("web-sdr unplayable = %d, want 1", report.Profiles[0].Unplayable)
		}
		if report.Profiles[1].DirectPlay != 1 {
			t.Errorf("tv-4k-hdr directPlay = %d, want 1", report.Profiles[1].DirectPlay)
		}
	})

	t.Run("DV Profile 5 with non-zero compatibility emits dv-no-base-layer and is unplayable on web-sdr", func(t *testing.T) {
		pic := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
			DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1},
		}
		v, c, row := makeCopy("mp4", pic, media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Default: true})
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}, {Profile: "tv-4k-hdr"}, {Profile: "home-theater-earc"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1b", name: "Ochre Horizon"}, "Ochre Horizon", "films", v, c, row, nil, bigWorker, opts, &report)
		if !hasCategory(report.Findings, CatDVNoBaseLayer) {
			t.Fatalf("expected %s, got %+v", CatDVNoBaseLayer, report.Findings)
		}
		if report.Profiles[0].Unplayable != 1 {
			t.Errorf("web-sdr unplayable = %d, want 1", report.Profiles[0].Unplayable)
		}
	})

	t.Run("DV Profile 7.6 FEL emits dv-p7-fel and direct plays via 7.6->hdr10 on tv-4k-hdr", func(t *testing.T) {
		pic := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
			DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6, EnhancementLayer: media.DolbyVisionFEL},
		}
		v, c, row := makeCopy("mkv", pic, media.Track{Index: 1, Kind: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Default: true})
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}, {Profile: "tv-4k-hdr"}, {Profile: "home-theater-earc"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Cobalt Drift"}, "Cobalt Drift", "films", v, c, row, nil, bigWorker, opts, &report)
		if !hasCategory(report.Findings, CatDVP7FEL) {
			t.Fatalf("expected %s, got %+v", CatDVP7FEL, report.Findings)
		}
		if report.Profiles[1].AudioConvert != 1 || report.Profiles[2].DirectPlay != 1 {
			t.Errorf("tv-4k-hdr audioConvert=%d eARC directPlay=%d, want (1, 1)", report.Profiles[1].AudioConvert, report.Profiles[2].DirectPlay)
		}
		// TrueHD direct-plays on home-theater-earc inside MKV, so lossless-audio-forced-convert must NOT fire.
		if hasCategory(report.Findings, CatLosslessForcedConvert) {
			t.Errorf("unexpected %s for direct-play MKV on home-theater-earc", CatLosslessForcedConvert)
		}
	})

	t.Run("lossless audio forced to convert over HLS fires only on lossless profiles", func(t *testing.T) {
		// Container 'm2ts' is not in home-theater-earc's file.containers, forcing HLS fallback.
		pic := media.Picture{
			Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
			BitDepth: 8, FrameRate: 24, LengthMs: lengthMs,
		}
		v, c, row := makeCopy("m2ts", pic, media.Track{Index: 1, Kind: "audio", Codec: "truehd", Channels: 8, Default: true})
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}, {Profile: "tv-4k-hdr"}, {Profile: "home-theater-earc"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Silver Echo"}, "Silver Echo", "films", v, c, row, nil, bigWorker, opts, &report)
		var found *ReadinessFinding
		for i := range report.Findings {
			if report.Findings[i].Category == CatLosslessForcedConvert {
				found = &report.Findings[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("expected %s, got %+v", CatLosslessForcedConvert, report.Findings)
		}
		if !slices.Equal(found.Profiles, []string{"home-theater-earc"}) {
			t.Fatalf("lossless profiles = %v, want [home-theater-earc]", found.Profiles)
		}
	})

	t.Run("FailCode ignores transient state and returns 2 on matching findings", func(t *testing.T) {
		clean := ReadinessReport{
			Transient: ReadinessTransient{BusyWorkers: 3, QueuedViewerJobs: 5, LatestScanNotesCount: 12},
			Summary:   ReadinessSummary{Info: 2, Total: 2},
		}
		if clean.FailCode("none") != 0 || clean.FailCode("error") != 0 || clean.FailCode("warn") != 0 {
			t.Fatalf("clean/info report triggered non-zero exit code")
		}
		warnOnly := ReadinessReport{Summary: ReadinessSummary{Warnings: 1, Total: 1}}
		if warnOnly.FailCode("error") != 0 || warnOnly.FailCode("warn") != 2 {
			t.Fatalf("warnOnly FailCode unexpected")
		}
		withErr := ReadinessReport{Summary: ReadinessSummary{Errors: 1, Total: 1}}
		if withErr.FailCode("none") != 0 || withErr.FailCode("error") != 2 || withErr.FailCode("warn") != 2 {
			t.Fatalf("withErr FailCode unexpected")
		}
	})

	t.Run("lossless audio forced convert suppressed when copyable same-language companion exists", func(t *testing.T) {
		pic := media.Picture{
			Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
			BitDepth: 8, FrameRate: 24, LengthMs: lengthMs,
		}
		v, c, row := makeCopy("m2ts", pic,
			media.Track{Index: 1, Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true},
			media.Track{Index: 2, Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus", Channels: 8, Language: "eng", BitRate: 640_000},
		)
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}, {Profile: "tv-4k-hdr"}, {Profile: "home-theater-earc"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Companion Sound"}, "Companion Sound", "films", v, c, row, nil, bigWorker, opts, &report)
		if hasCategory(report.Findings, CatLosslessForcedConvert) {
			t.Fatalf("unexpected %s when copyable same-language eac3 companion exists: %+v", CatLosslessForcedConvert, report.Findings)
		}
	})

	t.Run("unconfirmed startup rehearsal does not emit structural error", func(t *testing.T) {
		pic := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
		}
		v, c, row := makeCopy("mkv", pic, media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Default: true})
		unconfWorker := transcode.ClusterSnapshot{
			OutputVersion:        spec.OutputVersion,
			LiveWorkerCount:      1,
			UnconfirmedRehearsal: 1,
			Nodes: []transcode.ClusterNode{{
				ID: "w-unc", Cores: 8, Start: 8, Memory: enoughMem, Scratch: enoughScratch,
				Classes: map[string]float64{"rehearsal": 0.5, "rehearsal_unconfirmed": 1},
			}},
		}
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Unconfirmed Node"}, "Unconfirmed Node", "films", v, c, row, nil, unconfWorker, ReadinessOptions{
			Profiles: []ReadinessProfile{profiles[0]}, Scope: ReadinessScopeAll,
		}, &report)
		if hasCategory(report.Findings, CatClusterTooSlowTonemap) || report.Profiles[0].LiveReencodeBlocked != 0 {
			t.Fatalf("unconfirmed rehearsal emitted structural block: profiles=%+v findings=%+v", report.Profiles, report.Findings)
		}
	})

	t.Run("fallback re-encode rung suppresses structural error when top rung is too heavy", func(t *testing.T) {
		// 4K HDR on a 4.0-core worker: 4K HEVC/AV1 HDR rungs fail, but 1080p SDR tone-map (3.6 cores) fits.
		pic := media.Picture{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
			BitDepth: 10, FrameRate: 24, LengthMs: lengthMs, Transfer: spec.PQ,
		}
		// Force HLS re-encode on tv-4k-hdr by using an unsupported container and missing keyframes.
		v, c, row := makeCopy("m2ts", pic, media.Track{Index: 1, Kind: "audio", Codec: "eac3", Channels: 6, Default: true})
		row.keyframeState = "none"
		row.hasFirstKeyframe = false
		row.keyframesCuttable = false
		fourCore := transcode.ClusterSnapshot{
			OutputVersion:   spec.OutputVersion,
			LiveWorkerCount: 1,
			Nodes: []transcode.ClusterNode{{
				ID: "w-4", Cores: 4, Start: 4, Memory: enoughMem, Scratch: enoughScratch,
			}},
		}
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "tv-4k-hdr"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Fallback Rung"}, "Fallback Rung", "films", v, c, row, nil, fourCore, ReadinessOptions{
			Profiles: []ReadinessProfile{profiles[1]}, Scope: ReadinessScopeAll,
		}, &report)
		if hasCategory(report.Findings, CatClusterTooSlowTonemap) || hasCategory(report.Findings, CatClusterTooSlowEncode) {
			t.Fatalf("expected lower 1080p SDR rung to satisfy admission without structural error, got %+v", report.Findings)
		}
		if report.Profiles[0].LiveReencodeCPU != 1 || report.Profiles[0].LiveReencodeBlocked != 0 {
			t.Fatalf("unexpected profile counts: %+v", report.Profiles[0])
		}
	})

	t.Run("keyframe gap over 12 seconds emits no-keyframe-index", func(t *testing.T) {
		pic := media.Picture{
			Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
			BitDepth: 8, FrameRate: 24, LengthMs: lengthMs,
		}
		v, c, row := makeCopy("mkv", pic, media.Track{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Default: true})
		row.keyframesCuttable = false
		report := ReadinessReport{
			Scope:    ReadinessScopeAll,
			Profiles: []ReadinessProfileSummary{{Profile: "web-sdr"}},
			Summary:  ReadinessSummary{ByCategory: map[string]int{}},
		}
		evaluateVersionReadiness(readinessItem{id: "item-1", name: "Wide GOP"}, "Wide GOP", "films", v, c, row, nil, bigWorker, ReadinessOptions{
			Profiles: []ReadinessProfile{profiles[0]}, Scope: ReadinessScopeAll,
		}, &report)
		if !hasCategory(report.Findings, CatNoKeyframeIndex) {
			t.Fatalf("expected %s for non-cuttable keyframe gaps, got %+v", CatNoKeyframeIndex, report.Findings)
		}
	})

	t.Run("unknown category is rejected and known category is case-insensitive", func(t *testing.T) {
		if IsKnownReadinessCategory("not-a-category") {
			t.Fatal("expected unknown category to return false")
		}
		if !IsKnownReadinessCategory("DV-NO-BASE-LAYER") {
			t.Fatal("expected uppercase known category to return true")
		}
	})

	t.Run("preparedCombinedMatches checks audio encoding fields", func(t *testing.T) {
		base := spec.Spec{
			Item: "i", Source: "s", ETag: "e", AudioIndex: 1, AudioBitrate: 192_000,
			VideoBitrate: spec.Unlimited - 192_000, Width: 1920, Height: 1080, Level: 40,
			SourceCodec: "hevc", SourceHeight: 2160, ToneMap: spec.PQ,
		}
		rend := base
		rend.Prepared = true
		rend.AudioEncode = "aac"
		rend.AudioEncodeChannels = 2
		rend.AudioBitrate = 192_000
		if !preparedCombinedMatches(base, rend) {
			t.Fatal("expected preparedCombinedMatches to apply AudioEncode/AudioEncodeChannels/AudioBitrate")
		}
		diff := base
		diff.AudioBitrate = 384_000
		if !preparedCombinedMatches(diff, rend) {
			t.Fatal("expected preparedCombinedMatches to override AudioBitrate from rendition")
		}
	})
}

func hasCategory(findings []ReadinessFinding, category string) bool {
	return slices.ContainsFunc(findings, func(f ReadinessFinding) bool { return f.Category == category })
}
