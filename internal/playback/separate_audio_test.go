package playback

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func separateTestFixture(startMs int64, audioStarts []*int64, profiles []string) (collection.Version, collection.Copy) {
	tracks := []collection.Track{
		{ID: "v1.0", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true},
		{ID: "v1.1", Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6},
		{ID: "v1.2", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, AudioDescription: true},
		{ID: "v1.3", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, Commentary: true},
		{ID: "v1.4", Kind: "audio", Codec: "truehd", Language: "eng", Channels: 8},
	}
	readingTracks := []media.Track{
		{Index: 1, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, Default: true},
		{Index: 2, Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6, SampleRate: 48000, BitRate: 640_000},
		{Index: 3, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, AudioDescription: true},
		{Index: 4, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, Commentary: true},
		{Index: 5, Kind: "audio", Codec: "truehd", Language: "eng", Channels: 8, SampleRate: 48000, BitRate: 4_000_000},
	}
	for i := range readingTracks {
		if i < len(audioStarts) && audioStarts[i] != nil {
			ticks := *audioStarts[i] * ticksPerMs
			readingTracks[i].StartTicks = &ticks
		}
		if i < len(profiles) {
			readingTracks[i].Profile = profiles[i]
		}
	}
	lengthMs := int64(24_000)
	version := collection.Version{ID: "11111111-1111-4111-8111-111111111111", State: "read", LengthMs: &lengthMs, Tracks: tracks}
	found := collection.Copy{
		ID:             "22222222-2222-4222-8222-222222222222",
		VersionID:      version.ID,
		Token:          "etag-1",
		Container:      "mkv",
		StartMs:        0,
		PictureStartMs: startMs,
		Keyframes:      []int64{startMs * ticksPerMs, (startMs + 4000) * ticksPerMs, (startMs + 8000) * ticksPerMs, (startMs + 12000) * ticksPerMs, (startMs + 16000) * ticksPerMs, (startMs + 20000) * ticksPerMs},
		VideoEndTicks:  (startMs + lengthMs) * ticksPerMs,
		Reading: media.Reading{
			Picture: &media.Picture{Index: 0, Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 23.976, Transfer: spec.PQ, LengthMs: lengthMs},
			Tracks:  readingTracks,
		},
	}
	return version, found
}

func testCopyConversion(version collection.Version, found collection.Copy, soundIdx int, soundCodec string, soundCh int, copied bool, startMs int64) *conversion {
	made := spec.Spec{
		Item:         compact(version.ID),
		Source:       compact(found.ID),
		ETag:         found.Token,
		AudioIndex:   found.Reading.Tracks[soundIdx].Index,
		VideoBitrate: 15_000_000,
		AudioBitrate: 640_000,
		Width:        3840,
		Height:       2160,
		Copy:         true,
	}
	if copied {
		made.AudioCopy = soundCodec
	} else {
		made.AudioEncode = soundCodec
		made.AudioEncodeChannels = soundCh
	}
	return &conversion{
		made:          made,
		readingID:     version.ID,
		digest:        indexDigest(found.Keyframes, found.VideoEndTicks),
		streamStartMs: startMs,
		firstKeyframe: startMs * ticksPerMs,
		lengthMs:      *version.LengthMs,
		soundID:       version.Tracks[soundIdx].ID,
		sound:         SoundSent{Sent: "as-it-is", Codec: soundCodec, Channels: soundCh},
		why:           []string{"container-not-played"},
	}
}

func TestSeparateAudioFallbackReasons(t *testing.T) {
	zero := int64(0)
	late := int64(457)
	version, found := separateTestFixture(0, []*int64{&zero, &zero, &zero, &zero, &zero}, []string{"Dolby Digital Plus + Dolby Atmos"})
	conv := testCopyConversion(version, found, 0, "eac3", 6, true, 0)

	t.Run("non-declaring client", func(t *testing.T) {
		dev := Device{
			Delivery: []string{"hls"},
			Audio:    []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}},
		}
		if sep, reason := planSeparateAudio(dev, version, found, conv, 0); sep != nil || reason != "not-declared" {
			t.Fatalf("got sep=%v reason=%q, want nil and not-declared", sep, reason)
		}
	})

	t.Run("prepared rendition stays combined", func(t *testing.T) {
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
		}
		prep := *conv
		prep.prepared = true
		if sep, reason := planSeparateAudio(dev, version, found, &prep, 0); sep != nil || reason != "prepared-rendition" {
			t.Fatalf("got sep=%v reason=%q, want nil and prepared-rendition", sep, reason)
		}
	})

	t.Run("late-starting copied Atmos stays combined", func(t *testing.T) {
		lateV, lateF := separateTestFixture(0, []*int64{&late, &zero}, []string{"Dolby Digital Plus + Dolby Atmos"})
		lateConv := testCopyConversion(lateV, lateF, 0, "eac3", 6, true, 0)
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
		}
		if sep, reason := planSeparateAudio(dev, lateV, lateF, lateConv, 0); sep != nil || reason != "audio-start-offset" {
			t.Fatalf("got sep=%v reason=%q, want nil and audio-start-offset", sep, reason)
		}
	})

	t.Run("single-audio copy stays combined", func(t *testing.T) {
		singleV, singleF := separateTestFixture(0, []*int64{&zero}, nil)
		singleV.Tracks = singleV.Tracks[:1]
		singleF.Reading.Tracks = singleF.Reading.Tracks[:1]
		singleConv := testCopyConversion(singleV, singleF, 0, "eac3", 6, true, 0)
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
		}
		if sep, reason := planSeparateAudio(dev, singleV, singleF, singleConv, 0); sep != nil || reason != "single-audio-copy" {
			t.Fatalf("got sep=%v reason=%q, want nil and single-audio-copy", sep, reason)
		}
	})

	t.Run("missing startTicks stays combined", func(t *testing.T) {
		noStartV, noStartF := separateTestFixture(0, nil, nil)
		noStartConv := testCopyConversion(noStartV, noStartF, 0, "eac3", 6, true, 0)
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
		}
		if sep, reason := planSeparateAudio(dev, noStartV, noStartF, noStartConv, 0); sep != nil || reason != "audio-start-offset" {
			t.Fatalf("got sep=%v reason=%q, want nil and audio-start-offset", sep, reason)
		}
	})

	t.Run("AAC priming packet aligned at 0ms but rejected at +10ms video offset", func(t *testing.T) {
		aacV, aacF := separateTestFixture(0, nil, nil)
		aacV.Tracks[0].Codec = "aac"
		aacV.Tracks[0].Channels = 2
		aacF.Reading.Tracks[0].Codec = "aac"
		aacF.Reading.Tracks[0].Channels = 2
		primingTicks := int64(-213330) // -21.333 ms AAC priming frame
		aacF.Reading.Tracks[0].StartTicks = &primingTicks
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
		}
		conv0 := testCopyConversion(aacV, aacF, 0, "aac", 2, true, 0)
		if sep, reason := planSeparateAudio(dev, aacV, aacF, conv0, 0); sep == nil || reason != "" {
			t.Fatalf("0ms AAC priming should align: sep=%v reason=%q", sep, reason)
		}
		aacV10, aacF10 := separateTestFixture(10, nil, nil)
		aacV10.Tracks[0].Codec = "aac"
		aacV10.Tracks[0].Channels = 2
		aacF10.Reading.Tracks[0].Codec = "aac"
		aacF10.Reading.Tracks[0].Channels = 2
		aacF10.Reading.Tracks[0].StartTicks = &primingTicks
		conv10 := testCopyConversion(aacV10, aacF10, 0, "aac", 2, true, 10)
		if sep, reason := planSeparateAudio(dev, aacV10, aacF10, conv10, 0); sep != nil || reason != "audio-start-offset" {
			t.Fatalf("+10ms offset with AAC priming must stay combined: sep=%v reason=%q", sep, reason)
		}
	})

	t.Run("lossless FLAC stays combined instead of converting to AAC", func(t *testing.T) {
		flacV, flacF := separateTestFixture(0, []*int64{&zero, &zero}, nil)
		flacV.Tracks[0].Codec = "flac"
		flacF.Reading.Tracks[0].Codec = "flac"
		flacConv := testCopyConversion(flacV, flacF, 0, "flac", 6, true, 0)
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "flac", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}},
		}
		if sep, reason := planSeparateAudio(dev, flacV, flacF, flacConv, 0); sep != nil || reason != "audio-codec-combined" {
			t.Fatalf("FLAC got sep=%v reason=%q, want nil and audio-codec-combined", sep, reason)
		}
	})

	t.Run("on-demand prepared spec stays combined", func(t *testing.T) {
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
		}
		prep := *conv
		prep.made.Prepared = true
		if sep, reason := planSeparateAudio(dev, version, found, &prep, 0); sep != nil || reason != "prepared-rendition" {
			t.Fatalf("made.Prepared got sep=%v reason=%q, want nil and prepared-rendition", sep, reason)
		}
	})

	t.Run("capped AAC re-encode preserves planned stereo 192k bitrate", func(t *testing.T) {
		capV, capF := separateTestFixture(0, []*int64{&zero}, nil)
		capConv := testCopyConversion(capV, capF, 0, "aac", 2, false, 0)
		capConv.reencoded = true
		capConv.made.Copy = false
		capConv.made.Level = 41
		capConv.made.AudioEncode = "aac"
		capConv.made.AudioEncodeChannels = 2
		capConv.made.AudioBitrate = convertedAudioBitrate
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 6}}},
		}
		sep, reason := planSeparateAudio(dev, capV, capF, capConv, 1_100_000)
		if sep == nil || reason != "" {
			t.Fatalf("capped re-encode got sep=%v reason=%q, want separate plan", sep, reason)
		}
		a0 := sep.streams[sep.selectedStream].Spec
		if a0.AudioEncodeChannels != 2 || a0.AudioBitrate != convertedAudioBitrate {
			t.Fatalf("capped audio spec = (%dch, %dbps), want (2ch, %dbps)", a0.AudioEncodeChannels, a0.AudioBitrate, convertedAudioBitrate)
		}
	})

	t.Run("capped copied audio stays combined", func(t *testing.T) {
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}},
		}
		if sep, reason := planSeparateAudio(dev, version, found, conv, 5_000_000); sep != nil || reason != "capped-audio" {
			t.Fatalf("capped copy got sep=%v reason=%q, want nil and capped-audio", sep, reason)
		}
	})

	t.Run("single-audio re-encode separates", func(t *testing.T) {
		singleV, singleF := separateTestFixture(0, []*int64{&zero}, nil)
		singleV.Tracks = singleV.Tracks[:1]
		singleF.Reading.Tracks = singleF.Reading.Tracks[:1]
		reenc := testCopyConversion(singleV, singleF, 0, "aac", 2, false, 0)
		reenc.reencoded = true
		reenc.made.Copy = false
		reenc.made.Level = 41
		dev := Device{
			Delivery: []string{"hls"},
			HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}},
		}
		sep, reason := planSeparateAudio(dev, singleV, singleF, reenc, 0)
		if sep == nil || reason != "" {
			t.Fatalf("got sep=%v reason=%q, want separate plan", sep, reason)
		}
	})
}

func TestSeparateAudioParallelGroupsAndMasterPlaylist(t *testing.T) {
	startMs := int64(42)
	aStart := int64(42)
	version, found := separateTestFixture(startMs, []*int64{&aStart, &aStart, &aStart, &aStart, &aStart}, []string{"Dolby Digital Plus + Dolby Atmos"})
	dev := Device{
		Delivery: []string{"hls"},
		HLS: &HLSCapability{
			SeparateAudio: true,
			Audio: []AudioCapability{
				{Codec: "eac3", MaxChannels: 6},
				{Codec: "aac", MaxChannels: 2},
			},
		},
	}

	conv0 := testCopyConversion(version, found, 0, "eac3", 6, true, startMs)
	sep0, reason0 := planSeparateAudio(dev, version, found, conv0, 0)
	if sep0 == nil || reason0 != "" {
		t.Fatalf("planSeparateAudio failed: %q", reason0)
	}
	if len(sep0.groups) != 2 {
		t.Fatalf("got %d groups, want 2 (audio-eac3, audio-aac)", len(sep0.groups))
	}
	if sep0.groups[0].GroupID != "audio-eac3" || sep0.groups[1].GroupID != "audio-aac" {
		t.Fatalf("group order = [%s, %s], want [audio-eac3, audio-aac]", sep0.groups[0].GroupID, sep0.groups[1].GroupID)
	}
	// Parallel groups must have identical member attributes except URI, CHANNELS, STABLE-RENDITION-ID.
	if len(sep0.groups[0].Members) != 4 || len(sep0.groups[1].Members) != 4 {
		t.Fatalf("members = (%d, %d), want (4, 4) with TrueHD excluded", len(sep0.groups[0].Members), len(sep0.groups[1].Members))
	}
	for i := range sep0.groups[0].Members {
		m0 := sep0.groups[0].Members[i]
		m1 := sep0.groups[1].Members[i]
		if m0.Name != m1.Name || m0.Language != m1.Language || m0.Default != m1.Default ||
			m0.Autoselect != m1.Autoselect || m0.Characteristics != m1.Characteristics {
			t.Errorf("member %d attribute mismatch across groups: %+v vs %+v", i, m0, m1)
		}
		if m0.HLSRenditionID == m1.HLSRenditionID {
			t.Errorf("member %d STABLE-RENDITION-ID collided across groups: %s", i, m0.HLSRenditionID)
		}
	}
	// Verify Atmos JOC, AD, commentary, and excluded TrueHD track.
	if sep0.groups[0].Members[0].ChannelsAttr != "16/JOC" {
		t.Errorf("Atmos channels attr = %q, want 16/JOC", sep0.groups[0].Members[0].ChannelsAttr)
	}
	if !sep0.groups[0].Members[2].Autoselect || sep0.groups[0].Members[2].Characteristics != "public.accessibility.describes-video" {
		t.Errorf("AD member = %+v, want AUTOSELECT=YES and describes-video", sep0.groups[0].Members[2])
	}
	if sep0.groups[0].Members[3].Autoselect {
		t.Errorf("commentary member should have AUTOSELECT=NO: %+v", sep0.groups[0].Members[3])
	}
	if entry := sep0.trackEntries["v1.4"]; entry.Delivery != "unavailable" || entry.Reason != "not-yet" || len(entry.HLSRenditions) != 0 {
		t.Errorf("TrueHD entry = %+v, want unavailable/not-yet with no hlsRenditions", entry)
	}

	// Changing selected audio track must yield the exact same video Spec.Hash().
	conv1 := testCopyConversion(version, found, 1, "eac3", 6, true, startMs)
	sep1, reason1 := planSeparateAudio(dev, version, found, conv1, 0)
	if sep1 == nil || reason1 != "" {
		t.Fatalf("second planSeparateAudio failed: %q", reason1)
	}
	if sep0.videoSpec.Hash() != sep1.videoSpec.Hash() {
		t.Fatalf("video hash changed across audio switch: %s vs %s", sep0.videoSpec.Hash(), sep1.videoSpec.Hash())
	}

	// Master playlist formatting check.
	plan := Plan{
		Revision:      separateAudioPlanRevision,
		Delivery:      "hls",
		StartMs:       12_042,
		SeparateAudio: true,
		AudioGroups:   sep0.groups,
		Streams:       sep0.streams,
	}
	m3u8 := formatSeparateMasterPlaylist(plan)
	for _, want := range []string{
		"#EXT-X-VERSION:7",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		"#EXT-X-START:TIME-OFFSET=12.000,PRECISE=YES",
		`GROUP-ID="audio-eac3"`,
		`GROUP-ID="audio-aac"`,
		`LANGUAGE="en"`,
		`LANGUAGE="fr"`,
		`CHANNELS="16/JOC"`,
		`CHARACTERISTICS="public.accessibility.describes-video"`,
		`STABLE-RENDITION-ID="v1.0.eac3"`,
		`STABLE-RENDITION-ID="v1.0.aac"`,
		"v/index.m3u8",
	} {
		if !strings.Contains(m3u8, want) {
			t.Errorf("master playlist missing %q:\n%s", want, m3u8)
		}
	}
	if strings.Contains(m3u8, "v1.4") {
		t.Errorf("master playlist included excluded new-play track v1.4:\n%s", m3u8)
	}
}

func TestSeparateAudioUniqueNamesAndHLSQuoting(t *testing.T) {
	zero := int64(0)
	version, found := separateTestFixture(0, []*int64{&zero, &zero, &zero, &zero, &zero}, nil)
	version.Tracks = []collection.Track{
		{ID: "t.0", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true},
		{ID: "t.1", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6},
		{ID: "t.2", Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, Title: "2"},
		{ID: "t.3", Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6, Title: "The \"Director\"\nMix\u00a0Stéréo"},
		{ID: "t.4", Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6, Title: "The 'Director' Mix\u00a0Stéréo"},
	}
	found.Reading.Tracks = []media.Track{
		{Index: 1, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, Default: true, StartTicks: &zero},
		{Index: 2, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, StartTicks: &zero},
		{Index: 3, Kind: "audio", Codec: "eac3", Language: "eng", Channels: 6, SampleRate: 48000, BitRate: 640_000, StartTicks: &zero},
		{Index: 4, Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6, SampleRate: 48000, BitRate: 640_000, StartTicks: &zero},
		{Index: 5, Kind: "audio", Codec: "eac3", Language: "fra", Channels: 6, SampleRate: 48000, BitRate: 640_000, StartTicks: &zero},
	}
	dev := Device{
		Delivery: []string{"hls"},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}}},
	}
	conv := testCopyConversion(version, found, 0, "eac3", 6, true, 0)
	sep, reason := planSeparateAudio(dev, version, found, conv, 0)
	if sep == nil || reason != "" {
		t.Fatalf("planSeparateAudio failed: %q", reason)
	}
	seen := map[string]bool{}
	for _, m := range sep.groups[0].Members {
		if seen[m.Name] {
			t.Errorf("duplicate NAME %q in group %s", m.Name, sep.groups[0].GroupID)
		}
		seen[m.Name] = true
		if strings.ContainsAny(m.Name, "\"\r\n") {
			t.Errorf("unsanitized API name %q", m.Name)
		}
	}
	m3u8 := formatSeparateMasterPlaylist(Plan{
		Revision: separateAudioPlanRevision, Delivery: "hls", SeparateAudio: true,
		AudioGroups: sep.groups, Streams: sep.streams,
	})
	if strings.Contains(m3u8, `\"`) || strings.Contains(m3u8, `\u00a0`) || strings.Contains(m3u8, "\nMix") {
		t.Errorf("master playlist contains invalid HLS quoted-string escapes:\n%s", m3u8)
	}
	if !strings.Contains(m3u8, "\u00a0Stéréo") {
		t.Errorf("master playlist should preserve raw UTF-8 non-breaking space:\n%s", m3u8)
	}
	if strings.Count(m3u8, `NAME="French (The 'Director' Mix`+"\u00a0"+`Stéréo)"`) != 1 {
		t.Errorf("expected quote-colliding titles to be disambiguated before rendering:\n%s", m3u8)
	}
}

func TestSeparateAudioUncappedReencodeMatchesPlannedStereoSound(t *testing.T) {
	zero := int64(0)
	version, found := separateTestFixture(0, []*int64{&zero}, nil)
	version.Tracks = version.Tracks[:1]
	found.Reading.Tracks = found.Reading.Tracks[:1]
	// Picture re-encode with AudioEncode="" and sound={aac, 2ch} on a 6-ch-capable device.
	reenc := testCopyConversion(version, found, 0, "aac", 2, false, 0)
	reenc.reencoded = true
	reenc.made.Copy = false
	reenc.made.Level = 41
	reenc.made.AudioEncode = ""
	reenc.made.AudioEncodeChannels = 0
	reenc.made.AudioBitrate = 0
	dev := Device{
		Delivery: []string{"hls"},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 6}}},
	}
	sep, reason := planSeparateAudio(dev, version, found, reenc, 0)
	if sep == nil || reason != "" {
		t.Fatalf("planSeparateAudio failed: %q", reason)
	}
	a0 := sep.streams[sep.selectedStream].Spec
	if a0.AudioEncode != "aac" || a0.AudioEncodeChannels != 2 || a0.AudioBitrate != convertedAudioBitrate {
		t.Fatalf("uncapped re-encode audio = (%q, %dch, %dbps), want (aac, 2ch, %dbps)",
			a0.AudioEncode, a0.AudioEncodeChannels, a0.AudioBitrate, convertedAudioBitrate)
	}
}

func TestApplyReportedAudio(t *testing.T) {
	plan := Plan{
		SeparateAudio: true,
		PlannedHow: &How{
			As:      "converted",
			Picture: HowPicture{Sent: "re-encoded", Codec: "h264", Width: 1920, Height: 1080, HDR: "sdr", Shown: "sdr"},
			Sound:   HowSound{Sent: "as-it-is", Codec: "eac3", Channels: 6, FilmCodec: "eac3", FilmChannels: 6},
			Why:     []string{"picture-not-played"},
		},
		AudioGroups: []PlanAudioGroup{
			{
				GroupID: "audio-eac3",
				Members: []PlanAudioMember{
					{Stream: "a0", TrackID: "t.0", HLSRenditionID: "t.0.eac3", Codec: "eac3", Channels: 6, Default: true},
					{Stream: "a1", TrackID: "t.1", HLSRenditionID: "t.1.eac3", Codec: "eac3", Channels: 6},
				},
			},
			{
				GroupID: "audio-aac",
				Members: []PlanAudioMember{
					{Stream: "a2", TrackID: "t.0", HLSRenditionID: "t.0.aac", Codec: "aac", Channels: 2, Default: true},
					{Stream: "a3", TrackID: "t.1", HLSRenditionID: "t.1.aac", Codec: "aac", Channels: 2},
				},
			},
		},
		Streams: map[string]PlanStream{
			"a0": {Spec: spec.Spec{AudioOnly: true, AudioCopy: "eac3"}},
			"a1": {Spec: spec.Spec{AudioOnly: true, AudioCopy: "eac3"}},
			"a2": {Spec: spec.Spec{AudioOnly: true, AudioEncode: "aac", AudioEncodeChannels: 2}},
			"a3": {Spec: spec.Spec{AudioOnly: true, AudioEncode: "aac", AudioEncodeChannels: 2}},
		},
	}
	planRaw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	// Repeating default is a no-op.
	if _, _, _, changed := applyReportedAudio(planRaw, nil, "", "", "t.0.eac3"); changed {
		t.Fatal("reporting initial default should not bump revision")
	}
	// Unknown values are ignored safely.
	if _, _, _, changed := applyReportedAudio(planRaw, nil, "", "", "unknown"); changed {
		t.Fatal("unknown audio report should be ignored")
	}
	// Codec-group switch on same track updates how.sound while preserving how.picture.
	trackID, rendID, nextRaw, changed := applyReportedAudio(planRaw, nil, "", "", "t.0.aac")
	if !changed || trackID != "t.0" || rendID != "t.0.aac" {
		t.Fatalf("got (%q, %q, %v), want (t.0, t.0.aac, true)", trackID, rendID, changed)
	}
	var updated How
	if err := json.Unmarshal(nextRaw, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Sound.Sent != "converted" || updated.Sound.Codec != "aac" || updated.Sound.Channels != 2 {
		t.Errorf("updated how.sound = %+v, want converted aac 2", updated.Sound)
	}
	if updated.Picture != plan.PlannedHow.Picture {
		t.Errorf("how.picture changed: %+v vs %+v", updated.Picture, plan.PlannedHow.Picture)
	}
	// Switching to a1 updates selected track.
	trackID, rendID, _, changed = applyReportedAudio(planRaw, nextRaw, trackID, rendID, "t.1.eac3")
	if !changed || trackID != "t.1" || rendID != "t.1.eac3" {
		t.Fatalf("got (%q, %q, %v), want (t.1, t.1.eac3, true)", trackID, rendID, changed)
	}
	// Repeating switched track is idempotent.
	if _, _, _, changed := applyReportedAudio(planRaw, nextRaw, "t.1", "t.1.eac3", "t.1.eac3"); changed {
		t.Fatal("repeating active track should not bump revision")
	}
}

func TestSeparateAudioPreparedVideoReusesSameVideoHashAcrossTracks(t *testing.T) {
	zero := int64(0)
	late := int64(500_000) // 50 ms offset
	version, found := separateTestFixture(0, []*int64{&zero, &zero, &late, &zero, &zero}, nil)
	dev := Device{
		Delivery: []string{"hls"},
		HLS: &HLSCapability{
			SeparateAudio: true,
			Audio: []AudioCapability{
				{Codec: "eac3", MaxChannels: 6},
				{Codec: "aac", MaxChannels: 2},
			},
		},
	}

	makePrepVideo := func(trackIdx int, codec string, ch int, copied bool) *conversion {
		c := testCopyConversion(version, found, trackIdx, codec, ch, copied, 0)
		c.reencoded = true
		c.prepared = true
		c.preparedVideo = true
		c.made.Copy = false
		c.made.Prepared = false
		c.made.Level = 41
		c.made.Width, c.made.Height = 1920, 1080
		c.made.VideoBitrate = 1920 * 1080 * spec.SDRBitsPerPixel
		c.made.LengthMs = 600_000
		return c
	}

	conv0 := makePrepVideo(0, "eac3", 6, true)
	sep0, reason0 := planSeparateAudio(dev, version, found, conv0, 0)
	if sep0 == nil || reason0 != "" {
		t.Fatalf("prepared video track 0 failed: %q", reason0)
	}
	if !sep0.videoSpec.Prepared || sep0.videoSpec.AudioIndex != -1 || sep0.videoSpec.AudioBitrate != 0 {
		t.Fatalf("unexpected prepared video spec: %+v", sep0.videoSpec)
	}

	conv1 := makePrepVideo(1, "eac3", 6, true)
	sep1, reason1 := planSeparateAudio(dev, version, found, conv1, 0)
	if sep1 == nil || reason1 != "" {
		t.Fatalf("prepared video track 1 failed: %q", reason1)
	}
	if sep0.videoSpec.Hash() != sep1.videoSpec.Hash() {
		t.Fatalf("prepared video hash changed across audio tracks: %s vs %s", sep0.videoSpec.Hash(), sep1.videoSpec.Hash())
	}

	// Misaligned audio on a prepared separate video-only rendition encodes
	// audio on the shared regular grid instead of abandoning the prepared video.
	convLate := makePrepVideo(2, "eac3", 6, true)
	sepLate, reasonLate := planSeparateAudio(dev, version, found, convLate, 0)
	if sepLate == nil || reasonLate != "" {
		t.Fatalf("prepared video misaligned track failed: %q", reasonLate)
	}
	if sepLate.videoSpec.Hash() != sep0.videoSpec.Hash() {
		t.Fatal("misaligned track changed prepared video hash")
	}
	convLate.separate = sepLate
	syncPreparedVideoSound(convLate)
	if convLate.sound.Sent != "converted" || convLate.sound.Codec != "eac3" || convLate.sound.Channels != 6 {
		t.Fatalf("syncPreparedVideoSound = %+v, want converted eac3 6ch", convLate.sound)
	}

	// Non-group audio copy codec (FLAC) is rejected so fidelity stays combined.
	flacV, flacF := separateTestFixture(0, []*int64{&zero}, nil)
	flacV.Tracks[0].Codec = "flac"
	flacF.Reading.Tracks[0].Codec = "flac"
	flacDev := Device{
		Delivery: []string{"hls"},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "flac", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}},
	}
	if _, ok := separatePreparedEligible(flacDev, flacV, flacF, trackPicks{}, 0); ok {
		t.Fatal("separatePreparedEligible accepted FLAC copy codec; expected false to keep combined")
	}

	// Uncapped DTS 5.1 prepared separate video-only playback with a stereo-AAC
	// combined fallback spec encodes surround at full bitrate (640 kbps E-AC-3,
	// 384 kbps AAC 5.1) and syncs how.sound/how.why truthfully, while capped
	// playback stays stereo AAC at 192 kbps.
	dtsV, dtsF := separateTestFixture(0, []*int64{&zero}, nil)
	dtsV.Tracks[0].Codec, dtsV.Tracks[0].Channels = "dts", 6
	dtsF.Reading.Tracks[0].Codec, dtsF.Reading.Tracks[0].Channels = "dts", 6
	dtsConv := testCopyConversion(dtsV, dtsF, 0, "aac", 2, false, 0)
	dtsConv.reencoded = true
	dtsConv.prepared = true
	dtsConv.preparedVideo = true
	dtsConv.made.Copy = false
	dtsConv.made.AudioCopy = ""
	dtsConv.made.AudioEncode = ""
	dtsConv.made.AudioBitrate = convertedAudioBitrate
	dtsConv.made.Level = 41
	dtsConv.made.Width, dtsConv.made.Height = 1920, 1080
	dtsConv.made.VideoBitrate = 1920 * 1080 * spec.SDRBitsPerPixel
	dtsConv.made.LengthMs = 600_000
	dtsConv.sound = SoundSent{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "dts", FilmChannels: 6}
	dtsConv.why = []string{"sound-not-played", "fewer-channels"}

	sepDTS, reasonDTS := planSeparateAudio(dev, dtsV, dtsF, dtsConv, 0)
	if sepDTS == nil || reasonDTS != "" {
		t.Fatalf("DTS separate plan failed: %q", reasonDTS)
	}
	primaryDTS := sepDTS.streams[sepDTS.selectedStream]
	if primaryDTS.Spec.AudioEncode != "eac3" || primaryDTS.Spec.AudioEncodeChannels != 6 || primaryDTS.Spec.AudioBitrate != surroundBitrate {
		t.Fatalf("DTS uncapped E-AC-3 = %s %dch %d bps, want eac3 6ch %d bps",
			primaryDTS.Spec.AudioEncode, primaryDTS.Spec.AudioEncodeChannels, primaryDTS.Spec.AudioBitrate, surroundBitrate)
	}
	syncedDTS := *dtsConv
	syncedDTS.why = append([]string(nil), dtsConv.why...)
	syncedDTS.separate = sepDTS
	syncPreparedVideoSound(&syncedDTS)
	if syncedDTS.sound.Codec != "eac3" || syncedDTS.sound.Channels != 6 || slices.Contains(syncedDTS.why, "fewer-channels") {
		t.Fatalf("synced DTS sound/why = %+v / %v, want eac3 6ch without fewer-channels", syncedDTS.sound, syncedDTS.why)
	}
	if !slices.Contains(dtsConv.why, "fewer-channels") || dtsConv.sound.Codec != "aac" {
		t.Fatalf("syncPreparedVideoSound mutated source conversion: %+v / %v", dtsConv.sound, dtsConv.why)
	}

	aac6Dev := Device{
		Delivery: []string{"hls"},
		HLS:      &HLSCapability{SeparateAudio: true, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 6}}},
	}
	sepAAC6, reasonAAC6 := planSeparateAudio(aac6Dev, dtsV, dtsF, dtsConv, 0)
	if sepAAC6 == nil || reasonAAC6 != "" {
		t.Fatalf("AAC 5.1 separate plan failed: %q", reasonAAC6)
	}
	primaryAAC6 := sepAAC6.streams[sepAAC6.selectedStream]
	if primaryAAC6.Spec.AudioEncode != "aac" || primaryAAC6.Spec.AudioEncodeChannels != 6 || primaryAAC6.Spec.AudioBitrate != aacSurroundBitrate {
		t.Fatalf("DTS uncapped AAC 5.1 = %s %dch %d bps, want aac 6ch %d bps",
			primaryAAC6.Spec.AudioEncode, primaryAAC6.Spec.AudioEncodeChannels, primaryAAC6.Spec.AudioBitrate, aacSurroundBitrate)
	}

	sepCapped, reasonCapped := planSeparateAudio(aac6Dev, dtsV, dtsF, dtsConv, 10_000_000)
	if sepCapped == nil || reasonCapped != "" {
		t.Fatalf("capped separate plan failed: %q", reasonCapped)
	}
	primaryCapped := sepCapped.streams[sepCapped.selectedStream]
	if primaryCapped.Spec.AudioEncode != "aac" || primaryCapped.Spec.AudioEncodeChannels != 2 || primaryCapped.Spec.AudioBitrate != convertedAudioBitrate {
		t.Fatalf("DTS capped AAC = %s %dch %d bps, want aac 2ch %d bps",
			primaryCapped.Spec.AudioEncode, primaryCapped.Spec.AudioEncodeChannels, primaryCapped.Spec.AudioBitrate, convertedAudioBitrate)
	}
}
