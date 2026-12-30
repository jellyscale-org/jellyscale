package playback

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/transcode"
)

func textLinksFixture() (collection.Version, collection.Copy) {
	version := collection.Version{
		ID:    "ver-1",
		State: "read",
		Tracks: []collection.Track{
			{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Default: true},
			{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{ID: "list.2", Kind: "subtitle", Codec: "ass", Text: true, Language: "deu"},
			{ID: "list.3", Kind: "subtitle", Codec: "subrip", Text: true, Language: "fra"},
			{ID: "list.4", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
			{ID: "list.5", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "jpn"},
			{ID: "side.0", Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Language: "spa"},
			{ID: "side.1", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Beside: true, Language: "eng"},
		},
	}
	copy := collection.Copy{
		ID:        "copy-1",
		VersionID: "ver-1",
		TrackList: "list",
		Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 1920, Height: 1080},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
				{Index: 3, Kind: "subtitle", Codec: "ass", Text: true, Language: "deu"},
				{Index: 4, Kind: "subtitle", Codec: "subrip", Text: true, Language: "fra", Unreadable: true},
				{Index: 5, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"},
				{Index: 6, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "jpn"},
			},
		},
		Besides: library.Besides{
			{
				Usable:    true,
				TrackList: "side",
				Numbers:   []int{1025},
				Reading: &media.Reading{
					Tracks: []media.Track{{Kind: "subtitle", Codec: "subrip", Text: true, Language: "spa"}},
				},
			},
		},
	}
	return version, copy
}

func TestOffersUnselectedWebVTTGating(t *testing.T) {
	for _, tc := range []struct {
		name string
		subs LinkedSubtitles
		want bool
	}{
		{"empty", LinkedSubtitles{}, false},
		{"webvtt only", LinkedSubtitles{ExternalText: []string{"webvtt"}}, false},
		{"unselectedText without webvtt", LinkedSubtitles{UnselectedText: true}, false},
		{"unselectedText with other text format", LinkedSubtitles{ExternalText: []string{"srt"}, UnselectedText: true}, false},
		{"webvtt and unselectedText", LinkedSubtitles{ExternalText: []string{"webvtt"}, UnselectedText: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := Device{Subtitles: tc.subs}
			if got := device.offersUnselectedWebVTT(); got != tc.want {
				t.Errorf("offersUnselectedWebVTT() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTextSubtitleTracksCollectsEmbeddedBesideAndEligibleDerived(t *testing.T) {
	version, copy := textLinksFixture()

	// Without opt-in, returns nil.
	if got := textSubtitleTracks(Device{Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}}}, version, copy); got != nil {
		t.Fatalf("without opt-in got %v, want nil", got)
	}

	// With opt-in, collects readable embedded text, usable beside text, and OCR-eligible PGS.
	// Skips unreadable text (list.3), non-OCR PGS (list.5), and beside image (side.1).
	device := Device{Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}, UnselectedText: true}}
	got := textSubtitleTracks(device, version, copy)
	want := map[string]TextSubtitle{
		"list.1":     {Index: 2},
		"list.2":     {Index: 3},
		"list.4.ocr": {Index: 5, Derived: true},
		"side.0":     {Index: 1025},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("textSubtitleTracks() = %+v, want %+v", got, want)
	}
}

func TestMarkAndDeliveredTextSubtitlesPreserveInFileAndBitmapCues(t *testing.T) {
	version, copy := textLinksFixture()
	device := Device{
		File: FileCapability{
			Containers:           []string{"mkv"},
			ChoosesAudio:         true,
			SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}},
		},
		Subtitles: LinkedSubtitles{
			ExternalText:   []string{"webvtt"},
			ExternalBitmap: []string{bitmapCuesPNG},
			UnselectedText: true,
		},
	}
	bitmap := bitmapTracks(device, version, copy)
	text := textSubtitleTracks(device, version, copy)
	_, subs := tracksSent(device, version, "mkv", trackPicks{}, false)
	markCues(subs, bitmap)
	subs = markTextSubtitles(subs, text, version)

	byID := make(map[string]TrackSent, len(subs))
	for _, s := range subs {
		byID[s.TrackID] = s
	}

	if got := byID["list.1"]; got.Delivery != "in-file" || got.FileOrder == nil || *got.FileOrder != 0 {
		t.Errorf("in-file subrip list.1 = %+v, want in-file fileOrder 0", got)
	}
	if got := byID["list.2"]; got.Delivery != "webvtt" || got.FileOrder != nil || got.Reason != "" {
		t.Errorf("unlisted ass list.2 = %+v, want webvtt", got)
	}
	if got := byID["list.3"]; got.Delivery != "in-file" {
		// Note: list.3 is subrip which the container lists in-file; it stays in-file.
		t.Errorf("in-file list.3 = %+v, want in-file", got)
	}
	if got := byID["list.4"]; got.Delivery != "bitmap-cues" {
		t.Errorf("pgs list.4 = %+v, want bitmap-cues", got)
	}
	if got := byID["list.5"]; got.Delivery != "bitmap-cues" {
		t.Errorf("jpn pgs list.5 = %+v, want bitmap-cues", got)
	}
	if got := byID["side.0"]; got.Delivery != "webvtt" || got.FileOrder != nil || got.Reason != "" {
		t.Errorf("beside text side.0 = %+v, want webvtt", got)
	}
	if got := byID["side.1"]; got.Delivery != "unavailable" || got.Reason != "not-yet" {
		t.Errorf("beside image side.1 = %+v, want unavailable not-yet", got)
	}
	if got := byID["list.4.ocr"]; got.Delivery != "webvtt" || got.FileOrder != nil || got.Reason != "" {
		t.Errorf("derived list.4.ocr = %+v, want webvtt", got)
	}
	if _, exists := byID["list.5.ocr"]; exists {
		t.Errorf("non-OCR jpn list.5.ocr should not be listed")
	}

	// deliveredTextTracks omits in-file list.1 so its per-track link is refused.
	delivered := deliveredTextTracks(subs, text)
	wantDelivered := map[string]TextSubtitle{
		"list.2":     {Index: 3},
		"list.4.ocr": {Index: 5, Derived: true},
		"side.0":     {Index: 1025},
	}
	if !reflect.DeepEqual(delivered, wantDelivered) {
		t.Fatalf("deliveredTextTracks() = %+v, want %+v", delivered, wantDelivered)
	}

	// Calling markTextSubtitles when list.4.ocr is already selected must not duplicate it.
	selectedOCR, _ := collection.DerivedTrack(version.Tracks[4])
	_, subsWithSelected := tracksInStream(version, trackPicks{subtitle: selectedOCR}, "list.0")
	markCues(subsWithSelected, bitmap)
	subsWithSelected = markTextSubtitles(subsWithSelected, text, version)
	count := 0
	for _, s := range subsWithSelected {
		if s.TrackID == "list.4.ocr" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("selected derived track list.4.ocr appeared %d times, want 1", count)
	}
}

func TestTextSubtitleTargetValidation(t *testing.T) {
	offered := map[string]TextSubtitle{
		"list.2":     {Index: 3},
		"list.4.ocr": {Index: 5, Derived: true},
		"side.0":     {Index: 1025},
	}
	listed := []string{"list.1", "list.2", "list.4", "side.0", "list.4.ocr"}
	for _, tc := range []struct {
		name     string
		trackID  string
		revision int
		making   *transcode.Jobs
		offered  bool
		wantErr  error
		want     TextSubtitle
	}{
		{"malformed id", "bad-track-id", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, TrackNotFound, TextSubtitle{}},
		{"plan before text subtitle links", "list.2", textSubtitleLinksPlanRevision - 1, &transcode.Jobs{}, false, NotOffered, TextSubtitle{}},
		{"future revision without opt-in", "list.2", textSubtitleLinksPlanRevision + 1, &transcode.Jobs{}, false, NotOffered, TextSubtitle{}},
		{"unlisted track", "list.99", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, TrackNotFound, TextSubtitle{}},
		{"listed but not offered", "list.1", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, TrackUnavailable, TextSubtitle{}},
		{"nil making", "list.2", textSubtitleLinksPlanRevision, nil, true, NotOffered, TextSubtitle{}},
		{"embedded text", "list.2", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, nil, TextSubtitle{Index: 3}},
		{"beside text", "side.0", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, nil, TextSubtitle{Index: 1025}},
		{"derived ocr", "list.4.ocr", textSubtitleLinksPlanRevision, &transcode.Jobs{}, true, nil, TextSubtitle{Index: 5, Derived: true}},
		{"future revision with opt-in", "list.2", textSubtitleLinksPlanRevision + 1, &transcode.Jobs{}, true, nil, TextSubtitle{Index: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{Making: tc.making}
			link := Link{
				TitleID: "title",
				Plan: Plan{
					Revision:             tc.revision,
					CopyID:               "copy",
					Token:                "token",
					SubtitleTracks:       listed,
					TextSubtitles:        offered,
					TextSubtitlesOffered: tc.offered,
				},
			}
			got, err := service.textSubtitleTarget(link, tc.trackID)
			if !errors.Is(err, tc.wantErr) || got != tc.want {
				t.Errorf("textSubtitleTarget(%q) = %+v, %v; want %+v, %v", tc.trackID, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestPlanOfRecordsTextSubtitlesAndRevisionOnlyWhenOptedIn(t *testing.T) {
	version, copy := textLinksFixture()

	// Without unselectedText, plan keeps avPlanRevision and omits textSubtitles.
	plainDevice := Device{
		Delivery:  []string{"file"},
		File:      FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
	plainCand := candidate{
		version:       version,
		copy:          copy,
		drawsWebVTT:   true,
		textSubtitles: textSubtitleTracks(plainDevice, version, copy),
	}
	plainStarted := answer(Request{Device: plainDevice}, plainCand, nil, 0)
	plainPlan := planOf(plainCand, plainStarted)
	if plainPlan.Revision != avPlanRevision || plainPlan.TextSubtitles != nil {
		t.Fatalf("plain plan = rev %d textSubtitles %+v, want rev %d and nil", plainPlan.Revision, plainPlan.TextSubtitles, avPlanRevision)
	}

	// With unselectedText, plan uses textSubtitleLinksPlanRevision, sets copyId, subtitleTracks, and textSubtitles.
	optInDevice := plainDevice
	optInDevice.Subtitles.UnselectedText = true
	optInCand := candidate{
		version:       version,
		copy:          copy,
		drawsWebVTT:   true,
		textSubtitles: textSubtitleTracks(optInDevice, version, copy),
	}
	optInStarted := answer(Request{Device: optInDevice}, optInCand, nil, 0)
	optInPlan := planOf(optInCand, optInStarted)
	if optInPlan.Revision != textSubtitleLinksPlanRevision || optInPlan.CopyID != copy.ID {
		t.Fatalf("opt-in plan = rev %d copy %q, want rev %d copy %q", optInPlan.Revision, optInPlan.CopyID, textSubtitleLinksPlanRevision, copy.ID)
	}
	if len(optInPlan.TextSubtitles) != 4 || len(optInPlan.SubtitleTracks) == 0 {
		t.Fatalf("opt-in plan textSubtitles = %+v subtitleTracks = %v", optInPlan.TextSubtitles, optInPlan.SubtitleTracks)
	}
	raw, err := json.Marshal(optInPlan)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["textSubtitles"]; !ok {
		t.Errorf("marshaled plan missing textSubtitles: %s", raw)
	}
}

func TestStreamMoveCompatibleChecksTextSubtitles(t *testing.T) {
	version, copy := textLinksFixture()
	conv := &conversion{soundID: "list.0", streamStartMs: 0, lengthMs: 60000}
	stream := PlanStream{StreamStartMs: 0, LengthMs: 60000}
	device := Device{Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}, UnselectedText: true}}
	text := textSubtitleTracks(device, version, copy)

	cand := candidate{version: version, copy: copy, conversion: conv, textSubtitles: text}
	_, subs := tracksInStream(version, trackPicks{}, conv.soundID)
	subs = markTextSubtitles(subs, text, version)
	subIDs := make([]string, len(subs))
	for i, s := range subs {
		subIDs[i] = s.TrackID
	}
	matching := Plan{SubtitleTracks: subIDs, TextSubtitles: deliveredTextTracks(subs, text)}
	if !streamMoveCompatible(matching, stream, 60000, streamLanguages{}, cand) {
		t.Errorf("expected identical TextSubtitles to be compatible")
	}

	diff := Plan{
		SubtitleTracks: subIDs,
		TextSubtitles:  map[string]TextSubtitle{"list.1": {Index: 99}},
	}
	if streamMoveCompatible(diff, stream, 60000, streamLanguages{}, cand) {
		t.Errorf("expected differing TextSubtitles to be incompatible")
	}
}

func TestBitmapAndTextOffersAreIndependentOfRevision(t *testing.T) {
	service := &Service{Making: &transcode.Jobs{}}
	listed := []string{"list.1", "list.2"}
	for _, tc := range []struct {
		name       string
		plan       Plan
		wantBitmap error
		wantText   error
	}{
		{
			name: "unselectedText only on rev 12",
			plan: Plan{
				Revision:             textSubtitleLinksPlanRevision,
				SubtitleTracks:       listed,
				TextSubtitles:        map[string]TextSubtitle{"list.1": {Index: 2}},
				TextSubtitlesOffered: true,
			},
			wantBitmap: NotOffered,
			wantText:   nil,
		},
		{
			name: "bitmap only on rev 9",
			plan: Plan{
				Revision:       bitmapPlanRevision,
				SubtitleTracks: listed,
				Bitmap:         map[string]int{"list.2": 3},
				BitmapOffered:  true,
			},
			wantBitmap: nil,
			wantText:   NotOffered,
		},
		{
			name: "stored rev 9 text-only bitmap plan omitted empty map",
			plan: Plan{
				Revision:       bitmapPlanRevision,
				SubtitleTracks: []string{"list.1"},
			},
			wantBitmap: TrackUnavailable,
			wantText:   NotOffered,
		},
		{
			name: "stored rev 11 plan without bitmap",
			plan: Plan{
				Revision: separateAudioPlanRevision,
			},
			wantBitmap: NotOffered,
			wantText:   NotOffered,
		},
		{
			name: "future rev 13 with both offers",
			plan: Plan{
				Revision:             textSubtitleLinksPlanRevision + 1,
				SubtitleTracks:       listed,
				Bitmap:               map[string]int{"list.2": 3},
				BitmapOffered:        true,
				TextSubtitles:        map[string]TextSubtitle{"list.1": {Index: 2}},
				TextSubtitlesOffered: true,
			},
			wantBitmap: nil,
			wantText:   nil,
		},
		{
			name: "future rev 13 with neither offer",
			plan: Plan{
				Revision:       textSubtitleLinksPlanRevision + 1,
				SubtitleTracks: listed,
			},
			wantBitmap: NotOffered,
			wantText:   NotOffered,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := Link{TitleID: "title", Plan: tc.plan}
			track := "list.2"
			if tc.name == "stored rev 9 text-only bitmap plan omitted empty map" {
				track = "list.1"
			}
			if _, err := service.bitmapStream(link, track); !errors.Is(err, tc.wantBitmap) {
				t.Errorf("bitmapStream(%q) err = %v, want %v", track, err, tc.wantBitmap)
			}
			if _, err := service.textSubtitleTarget(link, "list.1"); !errors.Is(err, tc.wantText) {
				t.Errorf("textSubtitleTarget(list.1) err = %v, want %v", err, tc.wantText)
			}
		})
	}
}
