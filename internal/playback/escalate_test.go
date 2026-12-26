package playback

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func TestDistinctIncidentsCountAndResetAfterHealthyWindow(t *testing.T) {
	var row incident
	// Incident 1 at t=0: initial refusal begins incident #1.
	row, began, spent := refused(row, 0, 5*time.Millisecond)
	if !began || spent || row.count != 1 {
		t.Fatalf("first refusal: began=%v spent=%v count=%d, want true false 1", began, spent, row.count)
	}
	// Retry inside open incident 1 must NOT increment count.
	row, began, spent = refused(row, 8.005, 5*time.Millisecond)
	if began || spent || row.count != 1 {
		t.Fatalf("retry inside open incident: began=%v spent=%v count=%d, want false false 1", began, spent, row.count)
	}
	// Incident 2 after ReportEvery past wait end (t=30) begins incident #2.
	row, began, spent = row.refuse(clockAt(30), 0, 2*time.Second, testBudget)
	if !began || row.count != 2 {
		t.Fatalf("second distinct incident: began=%v count=%d, want true 2", began, row.count)
	}
	if got := row.columns().incident().count; got != 2 {
		t.Fatalf("column round-trip count=%d, want 2", got)
	}

	// Pause and seek must NOT reset count or budget.
	row, reset := row.reported(clockAt(40), 40_000, reportInterval{elapsed: 10 * time.Second, paused: true})
	if reset || row.count != 2 {
		t.Fatalf("pause reset incident: reset=%v count=%d, want false 2", reset, row.count)
	}
	row, reset = row.reported(clockAt(50), 120_000, reportInterval{elapsed: 10 * time.Second, advance: 80 * time.Second})
	if reset || row.count != 2 {
		t.Fatalf("seek reset incident: reset=%v count=%d, want false 2", reset, row.count)
	}

	// 40 s of continuous real-time playback clears count and budget.
	row, resets := playedAtSpeed(row, 1, 60, 70, 80, 90, 100)
	if len(resets) != 1 || resets[0] != 100 || row.count != 0 || row.used != 0 {
		t.Fatalf("healthy reset: resets=%v count=%d used=%v, want [100] 0 0", resets, row.count, row.used)
	}
}

func TestEscalationAllowedEnforcesLocksBottleneckAndAntiOscillation(t *testing.T) {
	baseSpec := spec.Spec{VideoCodec: "h264", Width: 1280, Height: 720, Recode: "h264", VideoBitrate: 3_000_000, AudioBitrate: 192_000}
	hdrSpec := spec.Spec{VideoCodec: "hevc", Width: 1920, Height: 1080, Recode: "hevc", HDR: spec.PQ, VideoBitrate: 4_000_000, AudioBitrate: 192_000}
	prepSpec := baseSpec
	prepSpec.Prepared = true
	copySpec := spec.Spec{Copy: true, AudioCopy: "aac", AudioBitrate: 192_000}
	streamMoveDevice := Device{HLS: &HLSCapability{StreamMove: true}}

	cand := func(versionID string, s spec.Spec, reencoded, prepared bool, peakBps int64) candidate {
		return candidate{
			version: collection.Version{ID: versionID},
			copy:    collection.Copy{ID: "c-" + versionID, Peak: media.Peak{Bps: peakBps, Exact: true}},
			conversion: &conversion{
				made:          s,
				reencoded:     reencoded,
				prepared:      prepared,
				streamStartMs: 1000,
				lengthMs:      60_000,
			},
		}
	}

	basePlan := Plan{Delivery: "hls"}
	reencCurrent := PlanStream{Hash: "current-reenc", Reencoded: true, StreamStartMs: 1000, LengthMs: 60_000}
	copyCurrent := PlanStream{Hash: "current-copy", Reencoded: false, StreamStartMs: 1000, LengthMs: 60_000}
	lockedRend := "re-encoded-1920x1080"

	tests := []struct {
		name        string
		cand        candidate
		currentPlan Plan
		current     PlanStream
		bottleneck  bottleneckKind
		esc         EscalationContext
		blocked     map[string]bool
		want        bool
	}{
		{
			name:        "missing device.hls.streamMove blocks stream move",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: Device{}},
			want:        false,
		},
		{
			name:        "explicit renditionId blocks downgrade",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, RenditionID: &lockedRend},
			want:        false,
		},
		{
			name:        "explicit version blocks other version",
			cand:        cand("v2", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, VersionID: "v1"},
			want:        false,
		},
		{
			name:        "explicit version allows same version",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, VersionID: "v1"},
			want:        true,
		},
		{
			name:        "blocked config prevents oscillation",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice},
			blocked:     map[string]bool{"hls:" + baseSpec.Hash(): true},
			want:        false,
		},
		{
			name:        "storage bottleneck never turns copy into live re-encode",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     copyCurrent,
			bottleneck:  bottleneckStore,
			esc:         EscalationContext{Device: streamMoveDevice},
			want:        false,
		},
		{
			name:        "storage bottleneck never turns copy into prepared re-encode",
			cand:        cand("v1", prepSpec, true, true, 0),
			currentPlan: basePlan,
			current:     copyCurrent,
			bottleneck:  bottleneckStore,
			esc:         EscalationContext{Device: streamMoveDevice},
			want:        false,
		},
		{
			name:        "storage bottleneck blocks new live re-encode from re-encode",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStore,
			esc:         EscalationContext{Device: streamMoveDevice},
			want:        false,
		},
		{
			name:        "storage bottleneck allows ready prepared rendition from re-encode",
			cand:        cand("v1", prepSpec, true, true, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStore,
			esc:         EscalationContext{Device: streamMoveDevice},
			want:        true,
		},
		{
			name:        "maxBitrate blocks re-encode over cap ceiling",
			cand:        cand("v1", hdrSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, MaxBitrate: 5_000_000}, // needs 4.192M * 1.25 = 5.24M
			want:        false,
		},
		{
			name:        "maxBitrate allows re-encode under cap ceiling",
			cand:        cand("v1", baseSpec, true, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, MaxBitrate: 5_000_000}, // 3.192M * 1.25 = 3.99M
			want:        true,
		},
		{
			name:        "maxBitrate blocks copy with unmeasured or over-cap peak",
			cand:        cand("v1", copySpec, false, false, 0),
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice, MaxBitrate: 5_000_000},
			want:        false,
		},
		{
			name:        "direct file candidate excluded on in-place HLS link",
			cand:        candidate{version: collection.Version{ID: "v1"}},
			currentPlan: basePlan,
			current:     reencCurrent,
			bottleneck:  bottleneckStarvation,
			esc:         EscalationContext{Device: streamMoveDevice},
			want:        false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := escalationAllowed(tc.cand, tc.currentPlan, tc.current, tc.current.LengthMs, streamLanguages{}, tc.bottleneck, tc.esc, tc.blocked)
			if got != tc.want {
				t.Errorf("escalationAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIncidentIgnoresStaleCountWhenIncidentAtIsNil(t *testing.T) {
	cols := incidentColumns{count: 3}
	got := cols.incident()
	if got.count != 0 || !got.at.IsZero() {
		t.Fatalf("stale incident_count without incident_at returned %+v, want zero incident", got)
	}
	now := clockAt(10)
	cols.at = &now
	got = cols.incident()
	if got.count != 3 || !got.at.Equal(now) {
		t.Fatalf("active incident_at returned %+v, want count=3 at=%v", got, now)
	}
}

func TestStreamMoveCompatibleRejectsMismatchedStartDurationSubtitlesAndLanguages(t *testing.T) {
	sub2 := 2
	sub3 := 3
	basePlan := Plan{Delivery: "hls", WebVTT: &sub2, Bitmap: map[string]int{"sub.1": 4}}
	baseStream := PlanStream{StreamStartMs: 1000, LengthMs: 60_000}
	langs := streamLanguages{audioKnown: true, audio: "eng", subtitleKnown: true, subtitle: "eng"}
	matching := candidate{
		version: collection.Version{
			ID: "v1",
			Tracks: []collection.Track{
				{ID: "a1", Kind: "audio", Language: "eng"},
				{ID: "a2", Kind: "audio", Language: "fra"},
			},
		},
		picks:      trackPicks{subtitle: collection.Track{ID: "s1", Kind: "subtitle", Language: "eng"}},
		conversion: &conversion{streamStartMs: 1000, lengthMs: 60_000, soundID: "a1"},
		webVTT:     &sub2,
		bitmap:     map[string]int{"sub.1": 4},
	}
	if !streamMoveCompatible(basePlan, baseStream, 60_000, langs, matching) {
		t.Fatal("expected matching candidate to be compatible")
	}
	diffStart := matching
	diffStart.conversion = &conversion{streamStartMs: 2000, lengthMs: 60_000, soundID: "a1"}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffStart) {
		t.Error("candidate with different streamStartMs must be rejected")
	}
	diffDur := matching
	diffDur.conversion = &conversion{streamStartMs: 1000, lengthMs: 59_000, soundID: "a1"}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffDur) {
		t.Error("candidate with different duration must be rejected")
	}
	diffWebVTT := matching
	diffWebVTT.webVTT = &sub3
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffWebVTT) {
		t.Error("candidate with different webVTT stream must be rejected")
	}
	noWebVTT := matching
	noWebVTT.webVTT = nil
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, noWebVTT) {
		t.Error("candidate missing webVTT link must be rejected")
	}
	diffBitmap := matching
	diffBitmap.bitmap = map[string]int{"sub.1": 5}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffBitmap) {
		t.Error("candidate with different bitmap subtitle map must be rejected")
	}
	derived := matching
	derived.picks.subtitle = collection.Track{ID: "s1", Kind: "subtitle", Language: "eng", Derived: true}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, derived) {
		t.Error("candidate with different derived flag must be rejected")
	}
	diffAudioLang := matching
	diffAudioLang.conversion = &conversion{streamStartMs: 1000, lengthMs: 60_000, soundID: "a2"}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffAudioLang) {
		t.Error("candidate with different audio language must be rejected")
	}
	diffSubLang := matching
	diffSubLang.picks.subtitle = collection.Track{ID: "s2", Kind: "subtitle", Language: "spa"}
	if streamMoveCompatible(basePlan, baseStream, 60_000, langs, diffSubLang) {
		t.Error("candidate with different subtitle language must be rejected")
	}
}

func TestSeparateAudioActiveStreamLanguagesAndCompatibility(t *testing.T) {
	makeCopy := func(langs []string) collection.Copy {
		tracks := make([]media.Track, len(langs))
		for i, lang := range langs {
			tracks[i] = media.Track{Index: i + 1, Kind: "audio", Codec: "eac3", Language: lang, Channels: 6}
		}
		return collection.Copy{
			ID:        "c1",
			VersionID: "v1",
			Reading:   media.Reading{Tracks: tracks},
		}
	}
	makePlan := func(langs []string, trackIDs []string) Plan {
		members := make([]PlanAudioMember, len(trackIDs))
		streams := map[string]PlanStream{
			"v": {
				Spec:          spec.Spec{AudioIndex: -1, Recode: "hevc"},
				Hash:          "v-hash",
				ReadingID:     "v1",
				StreamStartMs: 0,
				LengthMs:      60_000,
			},
		}
		for i, id := range trackIDs {
			name := "a" + string(rune('0'+i))
			langAttr := langs[i]
			if langAttr == "" {
				langAttr = "und"
			}
			members[i] = PlanAudioMember{
				Stream:         name,
				TrackID:        id,
				HLSRenditionID: id,
				Language:       langAttr,
				Default:        i == 0,
			}
			streams[name] = PlanStream{
				Spec:          spec.Spec{AudioIndex: i + 1, AudioOnly: true},
				Hash:          name + "-hash",
				ReadingID:     "v1",
				StreamStartMs: 0,
				LengthMs:      60_000,
			}
		}
		return Plan{
			Delivery:      "hls",
			SeparateAudio: true,
			CopyID:        "c1",
			Streams:       streams,
			AudioGroups:   []PlanAudioGroup{{GroupID: "audio-eac3", Members: members}},
		}
	}

	t.Run("tagged default and switched", func(t *testing.T) {
		copies := []collection.Copy{makeCopy([]string{"eng", "fra"})}
		plan := makePlan([]string{"eng", "fra"}, []string{"v1.0", "v1.1"})
		vStream := plan.Streams["v"]

		defLangs := activeStreamLanguages(copies, plan, vStream, "", "")
		if !defLangs.audioKnown || defLangs.audio != "eng" || defLangs.audioTrackID != "v1.0" || defLangs.audioVersionID != "v1" {
			t.Fatalf("default tagged langs = %+v, want known=true eng v1.0 v1", defLangs)
		}
		swLangs := activeStreamLanguages(copies, plan, vStream, "v1.1", "v1.1")
		if !swLangs.audioKnown || swLangs.audio != "fra" || swLangs.audioTrackID != "v1.1" || swLangs.audioVersionID != "v1" {
			t.Fatalf("switched tagged langs = %+v, want known=true fra v1.1 v1", swLangs)
		}

		sameVer := candidate{
			version: collection.Version{
				ID: "v1",
				Tracks: []collection.Track{
					{ID: "v1.0", Kind: "audio", Language: "eng"},
					{ID: "v1.1", Kind: "audio", Language: "fra"},
				},
			},
			conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v1.1"},
		}
		if !streamMoveCompatible(plan, vStream, 60_000, swLangs, sameVer) {
			t.Error("expected matching switched tagged track to be compatible")
		}
		wrongTrack := sameVer
		wrongTrack.conversion = &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v1.0"}
		if streamMoveCompatible(plan, vStream, 60_000, swLangs, wrongTrack) {
			t.Error("expected wrong tagged track to be rejected")
		}
		otherVerSameLang := candidate{
			version: collection.Version{
				ID: "v2",
				Tracks: []collection.Track{
					{ID: "v2.0", Kind: "audio", Language: "fra"},
				},
			},
			conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v2.0"},
		}
		if !streamMoveCompatible(plan, vStream, 60_000, swLangs, otherVerSameLang) {
			t.Error("expected same-language tagged track on another version to be compatible")
		}
	})

	t.Run("untagged tracks stay pinned to exact track id", func(t *testing.T) {
		copies := []collection.Copy{makeCopy([]string{"", ""})}
		plan := makePlan([]string{"", ""}, []string{"v1.0", "v1.1"})
		vStream := plan.Streams["v"]

		swLangs := activeStreamLanguages(copies, plan, vStream, "v1.1", "v1.1")
		if !swLangs.audioKnown || swLangs.audio != "" || swLangs.audioTrackID != "v1.1" || swLangs.audioVersionID != "v1" {
			t.Fatalf("switched untagged langs = %+v, want known=true '' v1.1 v1", swLangs)
		}

		sameTrack := candidate{
			version: collection.Version{
				ID: "v1",
				Tracks: []collection.Track{
					{ID: "v1.0", Kind: "audio", Language: ""},
					{ID: "v1.1", Kind: "audio", Language: ""},
				},
			},
			conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v1.1"},
		}
		if !streamMoveCompatible(plan, vStream, 60_000, swLangs, sameTrack) {
			t.Error("expected exact untagged track v1.1 to be compatible")
		}
		wrongTrack := sameTrack
		wrongTrack.conversion = &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v1.0"}
		if streamMoveCompatible(plan, vStream, 60_000, swLangs, wrongTrack) {
			t.Error("expected different untagged track v1.0 to be rejected")
		}
		otherVerUntagged := candidate{
			version: collection.Version{
				ID: "v2",
				Tracks: []collection.Track{
					{ID: "v2.0", Kind: "audio", Language: ""},
				},
			},
			conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v2.0"},
		}
		if streamMoveCompatible(plan, vStream, 60_000, swLangs, otherVerUntagged) {
			t.Error("expected cross-version untagged track to be rejected")
		}
	})

	t.Run("combined post-move plan keeps pinning SelectedAudioTrackID", func(t *testing.T) {
		for _, lang := range []string{"", "fra"} {
			copies := []collection.Copy{makeCopy([]string{"eng", lang})}
			p1 := PlanStream{
				Spec:          spec.Spec{AudioIndex: 2, Recode: "h264"},
				Hash:          "p1-hash",
				ReadingID:     "v1",
				StreamStartMs: 0,
				LengthMs:      60_000,
			}
			plan := Plan{
				Delivery:             "hls",
				SeparateAudio:        false,
				ActiveStream:         "p1",
				SelectedAudioTrackID: "v1.1",
				CopyID:               "c1",
				Streams:              map[string]PlanStream{"p1": p1},
			}
			langs := activeStreamLanguages(copies, plan, p1, "", "")
			if !langs.audioKnown || langs.audio != lang || langs.audioTrackID != "v1.1" || langs.audioVersionID != "v1" {
				t.Fatalf("combined post-move langs (lang=%q) = %+v, want known=true %q v1.1 v1", lang, langs, lang)
			}
			wrongTrack := candidate{
				version: collection.Version{
					ID: "v1",
					Tracks: []collection.Track{
						{ID: "v1.0", Kind: "audio", Language: "eng"},
						{ID: "v1.1", Kind: "audio", Language: lang},
					},
				},
				conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v1.0"},
			}
			if streamMoveCompatible(plan, p1, 60_000, langs, wrongTrack) {
				t.Errorf("combined post-move plan (lang=%q) must reject wrong track v1.0", lang)
			}
		}
	})

	t.Run("pre-fix moved row heals automatically via isSeparateAudio", func(t *testing.T) {
		plan := makePlan([]string{"eng", "fra"}, []string{"v1.0", "v1.1"})
		plan.ActiveStream = "p1"
		plan.SelectedAudioTrackID = "v1.0"
		plan.Streams["p1"] = PlanStream{
			Spec:          spec.Spec{AudioIndex: 1, Recode: "h264"},
			Hash:          "p1-hash",
			ReadingID:     "v1",
			StreamStartMs: 0,
			LengthMs:      60_000,
			Variant:       `BANDWIDTH=1000000,CODECS="avc1.640028,mp4a.40.2"`,
		}
		if plan.isSeparateAudio() {
			t.Fatal("plan with SeparateAudio=true and ActiveStream=p1 must not be treated as separate-audio")
		}
		master, err := (&Service{}).Playlist(Link{Plan: plan})
		if err != nil {
			t.Fatalf("Playlist: %v", err)
		}
		if !strings.Contains(master, "p1/index.m3u8") || strings.Contains(master, "v/index.m3u8") || strings.Contains(master, "#EXT-X-MEDIA:") {
			t.Fatalf("healed master playlist unexpected:\n%s", master)
		}
		if isActiveOrAudioStream(plan, "v", plan.Streams["v"]) || isActiveOrAudioStream(plan, "a0", plan.Streams["a0"]) {
			t.Fatal("retired v/a0 must not be active on healed moved row")
		}
		if !isActiveOrAudioStream(plan, "p1", plan.Streams["p1"]) {
			t.Fatal("p1 must be active on healed moved row")
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, changed := applyReportedAudio(raw, nil, "", "", "v1.1"); changed {
			t.Fatal("stale hlsRenditionId report must be ignored on healed moved row")
		}
	})

	t.Run("single-audio untagged allows cross-version move while multi-track untagged does not", func(t *testing.T) {
		singleCopy := []collection.Copy{makeCopy([]string{""})}
		p1 := PlanStream{
			Spec:          spec.Spec{AudioIndex: 1, Recode: "h264"},
			Hash:          "p1-hash",
			ReadingID:     "v1",
			StreamStartMs: 0,
			LengthMs:      60_000,
		}
		plan := Plan{
			Delivery:             "hls",
			ActiveStream:         "p",
			SelectedAudioTrackID: "v1.0",
			CopyID:               "c1",
			Streams:              map[string]PlanStream{"p": p1},
		}
		langs := activeStreamLanguages(singleCopy, plan, p1, "", "")
		if !langs.audioSingleTrack {
			t.Fatalf("expected audioSingleTrack=true for single-audio copy, got %+v", langs)
		}
		otherVer := candidate{
			version: collection.Version{
				ID:     "v2",
				Tracks: []collection.Track{{ID: "v2.0", Kind: "audio", Language: ""}},
			},
			conversion: &conversion{streamStartMs: 0, lengthMs: 60_000, soundID: "v2.0"},
		}
		if !streamMoveCompatible(plan, p1, 60_000, langs, otherVer) {
			t.Error("expected single-audio untagged cross-version candidate to be compatible")
		}

		multiCopy := []collection.Copy{makeCopy([]string{"", ""})}
		multiLangs := activeStreamLanguages(multiCopy, plan, p1, "", "")
		if multiLangs.audioSingleTrack {
			t.Fatalf("expected audioSingleTrack=false for multi-track copy, got %+v", multiLangs)
		}
		if streamMoveCompatible(plan, p1, 60_000, multiLangs, otherVer) {
			t.Error("expected multi-track untagged cross-version candidate to be rejected")
		}
	})
}

func TestRankEscalationCandidatesPrefersKeptThenHDRThenPreparedThenSize(t *testing.T) {
	device := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{
			{Codec: "hevc", Profiles: []string{"main-10"}, MaxWidth: 3840, MaxHeight: 2160, Ranges: []string{"hdr10"}},
			{Codec: "h264", Profiles: []string{"high"}, MaxWidth: 1920, MaxHeight: 1080, Ranges: []string{"sdr"}},
		},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	film := &media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: "smpte2084"}
	makeCand := func(id string, reencoded, prepared bool, codec, shown string, w, h int) candidate {
		return candidate{
			version: collection.Version{ID: id},
			copy:    collection.Copy{ID: id, Reading: media.Reading{Picture: film}},
			shown:   shown,
			conversion: &conversion{
				reencoded: reencoded,
				prepared:  prepared,
				picture:   PictureSent{Codec: codec, Width: w, Height: h, HDR: "hdr10", Shown: shown},
			},
		}
	}

	cands := []candidate{
		makeCand("sdr-live-1080", true, false, "h264", "sdr", 1920, 1080),
		makeCand("sdr-prep-1080", true, true, "h264", "sdr", 1920, 1080),
		makeCand("hdr-live-1440", true, false, "hevc", "hdr10", 2560, 1440),
		makeCand("hdr-prep-1080", true, true, "hevc", "hdr10", 1920, 1080),
		makeCand("hdr-live-1080", true, false, "hevc", "hdr10", 1920, 1080),
		makeCand("hdr-copy-4k", false, false, "hevc", "hdr10", 3840, 2160),
	}
	order := rankEscalationCandidates(device, cands)
	var got []string
	for _, idx := range order {
		got = append(got, cands[idx].version.ID)
	}
	want := []string{"hdr-copy-4k", "hdr-prep-1080", "hdr-live-1440", "hdr-live-1080", "sdr-prep-1080", "sdr-live-1080"}
	if !slices.Equal(got, want) {
		t.Fatalf("rankEscalationCandidates = %v, want %v", got, want)
	}
}

func TestNextStreamNameAndNo720pOverloadRung(t *testing.T) {
	plan := Plan{Streams: map[string]PlanStream{"p": {}, "p1": {}}}
	if got := nextStreamName(plan); got != "p2" {
		t.Fatalf("nextStreamName = %q, want p2", got)
	}
	for _, box := range hdrStepBoxes {
		if box.Height == 720 {
			t.Fatalf("hdrStepBoxes contains unmeasured 720p overload rung: %+v", hdrStepBoxes)
		}
	}
	if _, ok := causeCodes[renditionLockedUnsustainable.code]; !ok {
		t.Fatalf("renditionLockedUnsustainable code %q missing from causeCodes", renditionLockedUnsustainable.code)
	}
	if got := configKeyFor("v1", "file", nil); got != "file:v1" {
		t.Fatalf("configKeyFor(file) = %q, want file:v1", got)
	}
	if got := configKeyFor("v1", "hls", &PlanStream{Hash: "abc"}); got != "hls:abc" {
		t.Fatalf("configKeyFor(hls) = %q, want hls:abc", got)
	}
}

func TestEscalatedRecoveryEventCountedAndLogged(t *testing.T) {
	const playbackID = "10000000-0000-4000-8000-000000000099"
	service := &Service{}
	before := counterValue(t, recoveries.WithLabelValues("escalated", noWorkerTook.code))
	lines := logged(t, func() {
		service.recordRecovery(recoveryEscalated, playbackID, noWorkerTook, 7*time.Second)
	})
	if got := counterValue(t, recoveries.WithLabelValues("escalated", noWorkerTook.code)) - before; got != 1 {
		t.Fatalf("escalated counter delta = %v, want 1", got)
	}
	if len(lines) != 1 || lines[0]["event"] != "escalated" || lines[0]["playback"] != playbackID {
		t.Fatalf("unexpected escalated log line: %v", lines)
	}
}

func TestReplacementForReadsActiveStreamAfterMove(t *testing.T) {
	retiredSpec := spec.Spec{Source: "src", VideoCodec: "hevc", Width: 3840, Height: 2160, Recode: "hevc", HDR: spec.PQ, VideoBitrate: 12_000_000, AudioBitrate: 192_000}
	activeSpec := spec.Spec{Source: "src", VideoCodec: "h264", Width: 1920, Height: 1080, Recode: "h264", VideoBitrate: 4_000_000, AudioBitrate: 192_000}
	live := []replacedPlayback{{
		id: "pb-moved",
		plan: Plan{
			Delivery:     "hls",
			ActiveStream: "p1",
			Streams: map[string]PlanStream{
				"p":  {Spec: retiredSpec, Hash: retiredSpec.Hash(), OutputVersion: spec.OutputVersion, Reencoded: true},
				"p1": {Spec: activeSpec, Hash: activeSpec.Hash(), OutputVersion: spec.OutputVersion, Reencoded: true},
			},
		},
	}}
	// Same resolution/codec/range as retired p, but strictly above active p1 (4K HDR vs 1080p SDR):
	// replacement must be judged against p1, not retired p.
	got := replacementFor(live, retiredSpec)
	if got == nil || got.PlaySessionID != "pb-moved" || got.SpecHash != activeSpec.Hash() {
		t.Fatalf("replacementFor = %+v, want active spec %s", got, activeSpec.Hash())
	}
	if got.Admitted != nil {
		t.Fatalf("replacementFor unexpectedly waived admission against retired stream: %+v", got)
	}
}
