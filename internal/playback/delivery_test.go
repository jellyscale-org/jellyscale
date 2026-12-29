package playback

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func copyFallbackStream(source media.Picture, recodeCodec, toneMap string, audioCopy, audioEncode string, audioEncodeChannels int) PlanStream {
	copySpec := spec.Spec{
		Copy:                true,
		Width:               source.Width,
		Height:              source.Height,
		SourceCodec:         source.Codec,
		AudioCopy:           audioCopy,
		AudioEncode:         audioEncode,
		AudioEncodeChannels: audioEncodeChannels,
	}
	if audioEncode != "" {
		copySpec.AudioCopy = ""
	}
	fallback := copySpec.Recoded(recodeCodec, toneMap)
	return PlanStream{
		ReadingID: "00000000-0000-0000-0000-000000000001",
		Spec:      copySpec,
		Hash:      copySpec.Hash(),
		Fallback: &PlanFallback{
			Spec:   fallback,
			Hash:   fallback.Hash(),
			Source: &source,
		},
	}
}

func TestFallbackDetailsReportAccurateRangeResolutionAndLosses(t *testing.T) {
	uhd := func(transfer string, hdr10Plus bool, dv *media.DolbyVision) media.Picture {
		return media.Picture{
			Codec:       "hevc",
			Profile:     "Main 10",
			Level:       153,
			Width:       3840,
			Height:      2160,
			BitDepth:    10,
			Transfer:    transfer,
			HDR10Plus:   hdr10Plus,
			DolbyVision: dv,
		}
	}

	cases := []struct {
		name             string
		source           media.Picture
		recodeCodec      string
		toneMap          string
		planned          How
		wantWidth        int
		wantHeight       int
		wantHDR          string
		wantShown        string
		wantPreservation string
		wantLost         []string
		wantWhyContains  []string
		wantWhyAbsent    []string
	}{
		{
			name:        "UHD HDR10+ copy falls back to 1080p HDR10",
			source:      uhd(spec.PQ, true, nil),
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "hdr10-plus", Shown: "hdr10-plus", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "eac3", Channels: 6, FilmCodec: "eac3", FilmChannels: 6},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "hdr10-plus", wantShown: "hdr10",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"hdr10-plus", "resolution"},
			wantWhyContains:  []string{"container-not-played", "fallback-re-encoded", "fewer-lines"},
			wantWhyAbsent:    []string{"standard-range"},
		},
		{
			name:        "UHD Dolby Vision 8.1 copy falls back to 1080p HDR10",
			source:      uhd(spec.PQ, false, &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}),
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "dolby-vision", Shown: "dolby-vision", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "dolby-vision", wantShown: "hdr10",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"dolby-vision-rpu", "resolution"},
			wantWhyContains:  []string{"fallback-re-encoded", "fewer-lines"},
			wantWhyAbsent:    []string{"standard-range"},
		},
		{
			name:        "UHD Dolby Vision 7 copy falls back to 1080p HDR10 discarding EL and RPU",
			source:      uhd(spec.PQ, false, &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6}),
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "dolby-vision", Shown: "dolby-vision", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "dolby-vision", wantShown: "hdr10",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"dolby-vision-el", "dolby-vision-rpu", "resolution"},
			wantWhyContains:  []string{"fallback-re-encoded", "fewer-lines"},
			wantWhyAbsent:    []string{"standard-range"},
		},
		{
			name:        "stripped Dolby Vision 7 copy stays base-layer-preservation and reports EL and RPU lost",
			source:      uhd(spec.PQ, false, &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6}),
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "hdr10", Shown: "hdr10", RangePreservation: "base-layer-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "dolby-vision", wantShown: "hdr10",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"dolby-vision-el", "dolby-vision-rpu", "resolution"},
			wantWhyContains:  []string{"fallback-re-encoded", "fewer-lines"},
			wantWhyAbsent:    []string{"standard-range"},
		},
		{
			name:        "UHD static HDR10 copy falls back to 1080p HDR10 keeping full-preservation",
			source:      uhd(spec.PQ, false, nil),
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "hdr10", Shown: "hdr10", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "eac3", Channels: 6, FilmCodec: "eac3", FilmChannels: 6},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "hdr10", wantShown: "hdr10",
			wantPreservation: "full-preservation",
			wantLost:         []string{"resolution"},
			wantWhyContains:  []string{"fallback-re-encoded", "fewer-lines"},
			wantWhyAbsent:    []string{"standard-range"},
		},
		{
			name:        "HDR10 tone-mapped H.264 fallback becomes SDR range-conversion",
			source:      uhd(spec.PQ, false, nil),
			recodeCodec: "h264",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
					HDR: "hdr10", Shown: "hdr10", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "hdr10", wantShown: "sdr",
			wantPreservation: "range-conversion",
			wantLost:         []string{"hdr", "resolution"},
			wantWhyContains:  []string{"fallback-re-encoded", "fewer-lines", "standard-range"},
		},
		{
			name: "1080p HDR10+ copy does not report resolution lost",
			source: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 120, Width: 1920, Height: 1080,
				BitDepth: 10, Transfer: spec.PQ, HDR10Plus: true,
			},
			recodeCodec: "hevc",
			toneMap:     spec.PQ,
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 1920, Height: 1080,
					HDR: "hdr10-plus", Shown: "hdr10-plus", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "hdr10-plus", wantShown: "hdr10",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"hdr10-plus"},
			wantWhyContains:  []string{"fallback-re-encoded"},
			wantWhyAbsent:    []string{"fewer-lines", "standard-range"},
		},
		{
			name: "Dolby Vision 8.2 copy keeps SDR base layer preservation",
			source: media.Picture{
				Codec: "hevc", Profile: "Main 10", Level: 120, Width: 1920, Height: 1080,
				BitDepth: 10, Transfer: "bt709",
				DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 2},
			},
			recodeCodec: "hevc",
			toneMap:     "",
			planned: How{
				As: "converted",
				Picture: HowPicture{
					Sent: "as-it-is", Codec: "hevc", Width: 1920, Height: 1080,
					HDR: "dolby-vision", Shown: "dolby-vision", RangePreservation: "full-preservation",
				},
				Sound: HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
				Why:   []string{"container-not-played"},
			},
			wantWidth: 1920, wantHeight: 1080,
			wantHDR: "dolby-vision", wantShown: "sdr",
			wantPreservation: "base-layer-preservation",
			wantLost:         []string{"dolby-vision-rpu"},
			wantWhyContains:  []string{"fallback-re-encoded"},
			wantWhyAbsent:    []string{"standard-range", "fewer-lines"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := copyFallbackStream(tc.source, tc.recodeCodec, tc.toneMap, tc.planned.Sound.Codec, "", 0)
			info := fallbackDetails(stream, &tc.planned)
			pic := info.how.Picture
			if pic.Sent != "re-encoded" || pic.Codec != tc.recodeCodec {
				t.Errorf("picture sent=%q codec=%q, want re-encoded %q", pic.Sent, pic.Codec, tc.recodeCodec)
			}
			if pic.Width != tc.wantWidth || pic.Height != tc.wantHeight {
				t.Errorf("picture size=%dx%d, want %dx%d", pic.Width, pic.Height, tc.wantWidth, tc.wantHeight)
			}
			if pic.HDR != tc.wantHDR || pic.Shown != tc.wantShown {
				t.Errorf("picture hdr=%q shown=%q, want %q/%q", pic.HDR, pic.Shown, tc.wantHDR, tc.wantShown)
			}
			if pic.RangePreservation != tc.wantPreservation {
				t.Errorf("rangePreservation=%q, want %q", pic.RangePreservation, tc.wantPreservation)
			}
			if pic.FilmCodec != tc.source.Codec || pic.FilmWidth != tc.source.Width || pic.FilmHeight != tc.source.Height {
				t.Errorf("film source=%s %dx%d, want %s %dx%d",
					pic.FilmCodec, pic.FilmWidth, pic.FilmHeight, tc.source.Codec, tc.source.Width, tc.source.Height)
			}
			if !reflect.DeepEqual(info.lost, tc.wantLost) {
				t.Errorf("lost=%v, want %v", info.lost, tc.wantLost)
			}
			for _, want := range tc.wantWhyContains {
				if !slices.Contains(info.how.Why, want) {
					t.Errorf("why=%v missing %q", info.how.Why, want)
				}
			}
			for _, absent := range tc.wantWhyAbsent {
				if slices.Contains(info.how.Why, absent) {
					t.Errorf("why=%v unexpectedly contains %q", info.how.Why, absent)
				}
			}
		})
	}
}

func TestFallbackDetailsUpdatesAudioWhenEncoded(t *testing.T) {
	source := media.Picture{Codec: "hevc", Width: 1920, Height: 1080, Transfer: spec.PQ}
	stream := copyFallbackStream(source, "hevc", spec.PQ, "", "aac", 2)
	planned := How{
		As: "converted",
		Picture: HowPicture{
			Sent: "as-it-is", Codec: "hevc", Width: 1920, Height: 1080,
			HDR: "hdr10", Shown: "hdr10", RangePreservation: "full-preservation",
		},
		Sound: HowSound{Sent: "as-it-is", Codec: "dts", Channels: 6},
		Why:   []string{"container-not-played"},
	}
	info := fallbackDetails(stream, &planned)
	wantSound := HowSound{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "dts", FilmChannels: 6}
	if info.how.Sound != wantSound {
		t.Errorf("sound=%+v, want %+v", info.how.Sound, wantSound)
	}
}

func TestFallbackDetailsReportsUnknownWithoutSource(t *testing.T) {
	copySpec := spec.Spec{Copy: true, Width: 3840, Height: 2160, SourceCodec: "hevc"}
	fb := copySpec.Recoded("hevc", spec.PQ)
	stream := PlanStream{
		Spec:     copySpec,
		Fallback: &PlanFallback{Spec: fb, Hash: fb.Hash()}, // No Source recorded (older replica plan).
	}
	planned := How{
		As: "converted",
		Picture: HowPicture{
			Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
			HDR: "hdr10", Shown: "hdr10", RangePreservation: "base-layer-preservation",
		},
		Why: []string{"container-not-played"},
	}
	info := fallbackDetails(stream, &planned)
	if info.how.Picture.RangePreservation != "unknown" {
		t.Errorf("rangePreservation=%q, want unknown", info.how.Picture.RangePreservation)
	}
}

func TestPlannedHowFromOlderRecordUsesUnknownPreservationAndNormalizesStrippedDV7(t *testing.T) {
	raw, err := json.Marshal(recordedPlan{
		Plan: Plan{Delivery: "hls"},
		Explain: Explanation{
			Delivery: &Delivery{
				Way:     "remux",
				Why:     []string{"container-not-played"},
				Picture: DeliveredPicture{Sent: "dolby-vision-removed", Codec: "hevc", Width: 3840, Height: 2160, Shown: "hdr10"},
				Sound:   DeliveredSound{Sent: "as-it-is", Codec: "aac", Channels: 2},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := plannedHowFromRecorded(raw)
	if !ok {
		t.Fatal("plannedHowFromRecorded returned ok=false")
	}
	if got.Picture.Sent != "as-it-is" {
		t.Errorf("sent=%q, want as-it-is", got.Picture.Sent)
	}
	if got.Picture.RangePreservation != "unknown" {
		t.Errorf("rangePreservation=%q, want unknown", got.Picture.RangePreservation)
	}
	if got.As != "converted" {
		t.Errorf("as=%q, want converted", got.As)
	}
}

func TestFallbackPictureMatchesPlayReencodePicture(t *testing.T) {
	cases := []struct {
		name        string
		picture     media.Picture
		recodeCodec string
		toneMap     string
		shown       string
	}{
		{
			name: "HDR10+ to HDR10",
			picture: media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, Transfer: spec.PQ, HDR10Plus: true},
			recodeCodec: "hevc", toneMap: spec.PQ, shown: "hdr10",
		},
		{
			name: "Dolby Vision 8.1 to HDR10",
			picture: media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}},
			recodeCodec: "hevc", toneMap: spec.PQ, shown: "hdr10",
		},
		{
			name: "Dolby Vision 7 to HDR10",
			picture: media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6}},
			recodeCodec: "hevc", toneMap: spec.PQ, shown: "hdr10",
		},
		{
			name: "static HDR10 to 1080p HDR10",
			picture: media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, Transfer: spec.PQ},
			recodeCodec: "hevc", toneMap: spec.PQ, shown: "hdr10",
		},
		{
			name: "HDR10 tone-mapped to SDR",
			picture: media.Picture{Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
				BitDepth: 10, Transfer: spec.PQ},
			recodeCodec: "h264", toneMap: spec.PQ, shown: "sdr",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			version, found := ranged(tc.picture.Transfer, tc.picture.HDR10Plus, tc.picture.DolbyVision)
			found.Reading.Picture = &tc.picture
			chosen := candidate{version: version, copy: found, conversion: &conversion{
				reencoded: true,
				picture: PictureSent{
					Codec: tc.recodeCodec, Width: 1920, Height: 1080,
					HDR: tc.picture.HDR(), Shown: tc.shown,
					FilmCodec: tc.picture.Codec, FilmWidth: tc.picture.Width, FilmHeight: tc.picture.Height,
				},
			}}
			playHow := HowOf(answer(Request{TitleID: "title", Device: renditionDevice()}, chosen, nil, 0))
			planned := How{
				As:      "converted",
				Picture: HowPicture{Sent: "as-it-is", Codec: tc.picture.Codec, Width: tc.picture.Width, Height: tc.picture.Height, HDR: tc.picture.HDR(), Shown: tc.picture.HDR(), RangePreservation: "full-preservation"},
				Sound:   HowSound{Sent: "as-it-is", Codec: "aac", Channels: 2},
				Why:     []string{"container-not-played"},
			}
			fbHow := fallbackDetails(copyFallbackStream(tc.picture, tc.recodeCodec, tc.toneMap, "aac", "", 0), &planned).how
			if !reflect.DeepEqual(fbHow.Picture, playHow.Picture) {
				t.Errorf("fallback how.picture=%+v != Play re-encode how.picture=%+v", fbHow.Picture, playHow.Picture)
			}
		})
	}
}

func TestFallbackDetailsPlacesPictureReasonsBeforeSoundReasons(t *testing.T) {
	source := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, HDR10Plus: true}
	planned := How{
		As: "converted",
		Picture: HowPicture{
			Sent: "as-it-is", Codec: "hevc", Width: 3840, Height: 2160,
			HDR: "hdr10-plus", Shown: "hdr10-plus", RangePreservation: "full-preservation",
		},
		Sound: HowSound{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "dts", FilmChannels: 6},
		Why:   []string{"container-not-played", "sound-did-not-start", "sound-not-played", "fewer-channels"},
	}
	got := fallbackDetails(copyFallbackStream(source, "h264", spec.PQ, "", "aac", 2), &planned).how.Why
	want := []string{"container-not-played", "fallback-re-encoded", "fewer-lines", "standard-range", "sound-did-not-start", "sound-not-played", "fewer-channels"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("why=%v, want %v", got, want)
	}

	streamPlanned := planned
	streamPlanned.Why = []string{"container-not-played", "stream-cannot-carry-sound", "fewer-channels"}
	streamGot := fallbackDetails(copyFallbackStream(source, "h264", spec.PQ, "", "aac", 2), &streamPlanned).how.Why
	streamWant := []string{"container-not-played", "fallback-re-encoded", "fewer-lines", "standard-range", "stream-cannot-carry-sound", "fewer-channels"}
	if !reflect.DeepEqual(streamGot, streamWant) {
		t.Errorf("stream why=%v, want %v", streamGot, streamWant)
	}
}

func TestPlaybackDeliverySelectedSubtitleTrackJSONAndPlan(t *testing.T) {
	t.Run("marshals null when unset and string when set", func(t *testing.T) {
		unset, err := json.Marshal(PlaybackDelivery{Revision: 0, VersionID: "ver-1"})
		if err != nil {
			t.Fatal(err)
		}
		var unsetMap map[string]any
		if err := json.Unmarshal(unset, &unsetMap); err != nil {
			t.Fatal(err)
		}
		val, exists := unsetMap["selectedSubtitleTrackId"]
		if !exists || val != nil {
			t.Fatalf("unset selectedSubtitleTrackId = %#v (exists=%v), want present null", val, exists)
		}

		subID := "list.2"
		set, err := json.Marshal(PlaybackDelivery{Revision: 1, VersionID: "ver-2", SelectedSubtitleTrackID: &subID})
		if err != nil {
			t.Fatal(err)
		}
		var setMap map[string]any
		if err := json.Unmarshal(set, &setMap); err != nil {
			t.Fatal(err)
		}
		if setMap["selectedSubtitleTrackId"] != subID {
			t.Fatalf("set selectedSubtitleTrackId = %#v, want %q", setMap["selectedSubtitleTrackId"], subID)
		}
	})

	t.Run("planOf and selectedSubtitleTrackFromPlan preserve subtitle track id", func(t *testing.T) {
		subIdx := 2
		for _, tc := range []struct {
			name     string
			selected string
			webVTT   *int
			bitmap   map[string]int
			derived  bool
		}{
			{name: "no subtitle", selected: ""},
			{name: "in-file subtitle", selected: "list.2"},
			{name: "embedded webvtt", selected: "list.2", webVTT: &subIdx},
			{name: "derived webvtt", selected: "list.2.text", webVTT: &subIdx, derived: true},
			{name: "bitmap cues", selected: "list.3", bitmap: map[string]int{"list.3": 3}},
			{name: "unselected bitmap cues offered", selected: "", bitmap: map[string]int{"list.3": 3}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				plan := planOf(candidate{
					webVTT: tc.webVTT,
					bitmap: tc.bitmap,
					picks:  trackPicks{subtitle: collection.Track{ID: tc.selected, Derived: tc.derived}},
				}, Started{
					Delivery:                "hls",
					SelectedSubtitleTrackID: tc.selected,
				})
				raw, err := json.Marshal(plan)
				if err != nil {
					t.Fatal(err)
				}
				got, ok := selectedSubtitleTrackFromPlan(raw)
				if tc.selected == "" {
					if ok || got != "" {
						t.Fatalf("selectedSubtitleTrackFromPlan = (%q, %v), want (\"\", false)", got, ok)
					}
					return
				}
				if !ok || got != tc.selected {
					t.Fatalf("selectedSubtitleTrackFromPlan = (%q, %v), want (%q, true)", got, ok, tc.selected)
				}
			})
		}

		// Pre-upgrade plan JSON without selectedSubtitleTrackId returns false.
		if got, ok := selectedSubtitleTrackFromPlan([]byte(`{"delivery":"hls","webVtt":2}`)); ok || got != "" {
			t.Fatalf("pre-upgrade plan = (%q, %v), want (\"\", false)", got, ok)
		}
	})
}
