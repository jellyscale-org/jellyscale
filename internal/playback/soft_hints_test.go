package playback

import (
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

// softFixture is a version that plays as it is: a default English sound, a
// French sound, a forced English subtitle, a full English one, a French one the
// player can't show, and tracks that must never be chosen silently.
func softFixture() (Request, candidate) {
	version := collection.Version{ID: "version", State: "read", Tracks: []collection.Track{
		{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
		{ID: "list.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		{ID: "list.2", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Forced: true},
		{ID: "list.3", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		{ID: "list.4", Kind: "subtitle", Codec: "ass", Text: true, Language: "fra"},
		{ID: "list.5", Kind: "audio", Codec: "aac", Channels: 2, Language: "deu", Commentary: true},
		{ID: "list.6", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", HearingImpaired: true},
		{ID: "list.7", Kind: "audio", Codec: "aac", Channels: 2, Language: "por-BR"},
		{ID: "list.8", Kind: "audio", Codec: "aac", Channels: 2, Language: "por"},
		{ID: "list.9", Kind: "audio", Codec: "aac", Channels: 2, Language: "spa", AudioDescription: true},
		{ID: "list.10", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
	}}
	copy := collection.Copy{ID: "copy", VersionID: version.ID, TrackList: "list", Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 320, Height: 180, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 0, Kind: "audio", Codec: "aac", Channels: 2, Default: true},
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true},
				{Index: 3, Kind: "subtitle", Codec: "subrip", Text: true},
				{Index: 4, Kind: "subtitle", Codec: "ass", Text: true},
				{Index: 5, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 6, Kind: "subtitle", Codec: "subrip", Text: true},
				{Index: 7, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 8, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 9, Kind: "audio", Codec: "aac", Channels: 2},
				{Index: 10, Kind: "subtitle", Codec: "subrip", Text: true},
			},
		}}
	device := Device{
		Delivery:  []string{"file"},
		File:      FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
	request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device}
	each := assess(request, version, []collection.Copy{copy})
	return request, each
}

func applyHints(t *testing.T, request Request, each *candidate) {
	t.Helper()
	softPicks(request, each)
}

// A soft hint names only a declared track the device can have, and the Play
// answer reports the honored track. Ties go to the first declared full track.
func TestSoftHintsHonorOnlyDeclaredPlayableTracks(t *testing.T) {
	request, each := softFixture()
	if each.refusal != "" {
		t.Fatalf("the fixture does not play as it is: %s", each.refusal)
	}
	request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = "fra", "eng"
	applyHints(t, request, &each)
	if each.picks.audio.ID != "list.1" || each.picks.subtitle.ID != "list.3" {
		t.Fatalf("the honored tracks are %q and %q, want list.1 and list.3", each.picks.audio.ID, each.picks.subtitle.ID)
	}
	started := answer(request, each, nil, 0)
	if started.SelectedAudioTrackID != "list.1" || started.SelectedSubtitleTrackID != "list.3" {
		t.Errorf("the Play answer reports %q and %q, want the honored tracks", started.SelectedAudioTrackID, started.SelectedSubtitleTrackID)
	}
	if !slices.ContainsFunc(started.Subtitles, func(track TrackSent) bool {
		return track.TrackID == "list.3" && track.Delivery == "in-file" && track.FileOrder != nil
	}) {
		t.Errorf("the answer's subtitles are %+v, want list.3 in-file at its fileOrder", started.Subtitles)
	}
}

func TestSoftHintsChangeNothingWhenUnmet(t *testing.T) {
	for _, item := range []struct {
		name, audio, subtitle string
	}{
		{"no declared audio of that language", "zho", ""},
		{"a commentary track named in its title", "fra", ""},
		{"a commentary track by flag", "deu", ""},
		{"an audio-description track by flag", "spa", ""},
		{"an audio codec the device cannot play", "fra", ""},
		{"a subtitle that is not text", "", "fra"},
		{"no language", "", ""},
	} {
		t.Run(item.name, func(t *testing.T) {
			request, each := softFixture()
			switch item.name {
			case "a commentary track named in its title":
				each.version.Tracks[1].Title = "Director Commentary"
			case "an audio codec the device cannot play":
				each.version.Tracks[1].Codec = "eac3"
			case "a subtitle that is not text":
				each.version.Tracks[4].Text = false
			}
			request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = item.audio, item.subtitle
			applyHints(t, request, &each)
			if each.picks.audio.ID != "" || each.picks.subtitle.ID != "" {
				t.Errorf("an unmet hint picked %q and %q", each.picks.audio.ID, each.picks.subtitle.ID)
			}
			started := answer(request, each, nil, 0)
			if started.SelectedAudioTrackID != "" || started.SelectedSubtitleTrackID != "" {
				t.Errorf("the Play answer reports %q and %q, want no honored tracks", started.SelectedAudioTrackID, started.SelectedSubtitleTrackID)
			}
		})
	}
}

// An exact language wins over one that shares only its base, and a base match
// is used when no exact track is declared.
func TestHintLanguageMatchesExactlyThenByBase(t *testing.T) {
	for _, item := range []struct {
		name, hint, want string
		dropExact        bool
	}{
		{"exact region", "por-BR", "list.7", false},
		{"exact base beats a region", "por", "list.8", false},
		{"base match with no exact", "por", "list.7", true},
	} {
		t.Run(item.name, func(t *testing.T) {
			request, each := softFixture()
			request.PreferredAudioLanguage = item.hint
			if item.dropExact {
				each.version.Tracks = slices.DeleteFunc(slices.Clone(each.version.Tracks), func(track collection.Track) bool {
					return track.ID == "list.8"
				})
			}
			applyHints(t, request, &each)
			if each.picks.audio.ID != item.want {
				t.Errorf("hint %q picked %q, want %q", item.hint, each.picks.audio.ID, item.want)
			}
		})
	}
}

// One hint that cannot bind to the checked copy leaves the other hint's
// honored track in place.
func TestEachHintIsCheckedOnItsOwn(t *testing.T) {
	request, each := softFixture()
	each.copy.Reading.Tracks = each.copy.Reading.Tracks[:4]
	request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = "fra", "fra"
	applyHints(t, request, &each)
	if each.picks.audio.ID != "list.1" || each.picks.subtitle.ID != "" {
		t.Fatalf("the picks are %q and %q, want list.1 and none", each.picks.audio.ID, each.picks.subtitle.ID)
	}
	if each.webVTT != nil || each.hintWebVTT {
		t.Errorf("an unbindable subtitle hint still offered WebVTT: %+v", each)
	}
}

// Exact language outranks delivery: an exact-language WebVTT subtitle beats a
// base-language in-file one, as preferredSubtitleLanguage publishes.
func TestAnExactWebVTTSubtitleBeatsABaseLanguageInFileOne(t *testing.T) {
	request, each := softFixture()
	each.version.Tracks = append(each.version.Tracks, collection.Track{
		ID: "list.11", Kind: "subtitle", Codec: "ass", Text: true, Language: "eng-BR",
	})
	each.copy.Reading.Tracks = append(each.copy.Reading.Tracks, media.Track{
		Index: 11, Kind: "subtitle", Codec: "ass", Text: true,
	})
	request.PreferredSubtitleLanguage = "eng-BR"
	applyHints(t, request, &each)
	if each.picks.subtitle.ID != "list.11" || !each.hintWebVTT || each.webVTT == nil || *each.webVTT != 11 {
		t.Fatalf("the exact-language hint picked %q with webVTT %v (hint %v), want list.11 through WebVTT",
			each.picks.subtitle.ID, each.webVTT, each.hintWebVTT)
	}
}

// Exact language outranks the full-subtitle flag, and a forced-only match is
// still honored rather than leaving every subtitle out.
func TestHintSubtitleOrderPrefersExactLanguageOverFullFlag(t *testing.T) {
	t.Run("exact forced beats a base-language full one", func(t *testing.T) {
		request, each := softFixture()
		each.version.Tracks[2].Language = "eng-BR"
		request.PreferredSubtitleLanguage = "eng-BR"
		applyHints(t, request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("hint eng-BR picked %q, want the exact forced list.2", each.picks.subtitle.ID)
		}
	})
	t.Run("a forced track is chosen when no full one matches", func(t *testing.T) {
		request, each := softFixture()
		each.version.Tracks = slices.DeleteFunc(slices.Clone(each.version.Tracks), func(track collection.Track) bool {
			return track.ID == "list.3" || track.ID == "list.6" || track.ID == "list.10"
		})
		request.PreferredSubtitleLanguage = "eng"
		applyHints(t, request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("hint eng picked %q, want the forced list.2", each.picks.subtitle.ID)
		}
	})
}

// One kind's explicit pick leaves the other kind's hint free, and the strict
// pick itself is never replaced.
func TestAnExplicitPickOfOneKindKeepsTheOtherHint(t *testing.T) {
	for _, item := range []struct {
		name, strictAudio, strictSubtitle, audioHint, subtitleHint string
		wantAudio, wantSubtitle                                    string
	}{
		{"audio pick plus subtitle hint", "list.0", "", "", "eng", "list.0", "list.3"},
		{"subtitle pick plus audio hint", "", "list.3", "fra", "", "list.1", "list.3"},
	} {
		t.Run(item.name, func(t *testing.T) {
			request, base := softFixture()
			if item.strictAudio != "" {
				request.AudioTrackID = &item.strictAudio
			}
			if item.strictSubtitle != "" {
				request.SubtitleTrackID = &item.strictSubtitle
			}
			request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = item.audioHint, item.subtitleHint
			each := assess(request, request.Versions[0], []collection.Copy{base.copy})
			if each.refusal != "" {
				t.Fatalf("the explicit pick was refused: %s", each.refusal)
			}
			applyHints(t, request, &each)
			if each.picks.audio.ID != item.wantAudio || each.picks.subtitle.ID != item.wantSubtitle {
				t.Errorf("the picks are %q and %q, want %q and %q", each.picks.audio.ID, each.picks.subtitle.ID, item.wantAudio, item.wantSubtitle)
			}
		})
	}
}

func TestASoftHintNeverNamesATrackTheCheckedCopyLacks(t *testing.T) {
	request, each := softFixture()
	each.copy.Reading.Tracks = each.copy.Reading.Tracks[:4]
	request.PreferredSubtitleLanguage = "fra"
	applyHints(t, request, &each)
	if each.picks.subtitle.ID != "" {
		t.Errorf("a track the checked copy lacks was honored: %q", each.picks.subtitle.ID)
	}
}

// Hints are ignored on a refused candidate, and honored on both converted and
// capped candidates without refusing Play.
func TestASoftHintNeverStartsAConversion(t *testing.T) {
	for _, item := range []struct {
		name      string
		refuse    Refusal
		cap       int64
		converted bool
		wantAudio string
		wantSub   string
	}{
		{"a refused candidate", DeviceCannotPlay, 0, false, "", ""},
		{"a converted candidate", "", 0, true, "list.1", "list.3"},
		{"a capped Play", "", 1000000, false, "list.1", "list.3"},
	} {
		t.Run(item.name, func(t *testing.T) {
			request, each := softFixture()
			request.PreferredAudioLanguage, request.PreferredSubtitleLanguage = "fra", "eng"
			request.MaxBitrate = item.cap
			each.refusal = item.refuse
			if item.converted {
				each.conversion = &conversion{}
			}
			applyHints(t, request, &each)
			if each.picks.audio.ID != item.wantAudio || each.picks.subtitle.ID != item.wantSub {
				t.Errorf("the hint picked %q and %q, want %q and %q", each.picks.audio.ID, each.picks.subtitle.ID, item.wantAudio, item.wantSub)
			}
		})
	}
}

// A player that chooses only its default audio ignores the audio hint; a text
// subtitle it cannot show can still be offered through WebVTT as a pick is.
func TestHintsOnADefaultAudioOnlyPlayer(t *testing.T) {
	request, each := softFixture()
	request.Device.File.ChoosesAudio, request.Device.File.SubtitlesByContainer = false, nil
	request.PreferredAudioLanguage = "fra"
	applyHints(t, request, &each)
	if each.picks.audio.ID != "" {
		t.Errorf("a default-only player's audio hint picked %q", each.picks.audio.ID)
	}
	played, _ := defaultAudio(each.version)
	track, webVTT, ok := preferredSubtitle(request.Device, each.version, each.copy, each.bitmap, played.ID, "fra", true)
	if !ok || !webVTT || track.ID != "list.4" {
		t.Fatalf("the WebVTT candidate is %+v (webVTT %v, ok %v), want list.4", track, webVTT, ok)
	}
	trial := each
	trial.picks.subtitle = track
	if !trial.picks.bind(trial.copy) {
		t.Fatal("the WebVTT candidate did not bind to the checked copy")
	}
	trial.offerWebVTT()
	if trial.refusal != "" || trial.webVTT == nil || *trial.webVTT != 4 {
		t.Fatalf("the WebVTT offer is %+v, want the subtitle's stream index", trial)
	}
}

// A bitmap-only app that refuses WebVTT skips a text track the player cannot
// show and picks the playable track of its preferred language.
func TestHintSubtitleSkipsUnplayableTextWhenAppRefusesWebVTT(t *testing.T) {
	request, version, copy := pictureFixture()
	version.Tracks[1] = collection.Track{ID: "list.1", Kind: "subtitle", Codec: "ass", Text: true, Language: "eng"}
	copy.Reading.Tracks[1] = media.Track{Index: 2, Kind: "subtitle", Codec: "ass", Text: true}
	version.Tracks = append(version.Tracks, collection.Track{ID: "list.5", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"})
	copy.Reading.Tracks = append(copy.Reading.Tracks, media.Track{Index: 6, Kind: "subtitle", Codec: "subrip", Text: true})
	request.Device.File.SubtitlesByContainer = map[string][]string{"mkv": {"subrip"}}
	request.Device.Subtitles = LinkedSubtitles{ExternalBitmap: []string{bitmapCuesPNG}}
	request.PreferredSubtitleLanguage = "eng"
	each := assess(request, version, []collection.Copy{copy})
	softPicks(request, &each)
	if each.picks.subtitle.ID != "list.5" || each.hintWebVTT || each.webVTT != nil {
		t.Fatalf("the hint picked %q with webVTT %v (hint %v), want list.5 without WebVTT",
			each.picks.subtitle.ID, each.webVTT, each.hintWebVTT)
	}
	if started := answer(request, each, nil, 0); started.SelectedSubtitleTrackID != "list.5" {
		t.Errorf("the Play answer selected %q, want list.5", started.SelectedSubtitleTrackID)
	}
}

// On a converted candidate, soft hints skip commentary audio and derived
// subtitles and never override an explicit audio pick.
func TestConvertedSoftHintsSkipSpecialAndDerivedAndRespectExplicitPicks(t *testing.T) {
	request, each := softFixture()
	each.conversion = &conversion{reencoded: true}
	imageSource := collection.Track{ID: "list.11", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "deu"}
	derivedTrack, ok := collection.DerivedTrack(imageSource)
	if !ok {
		t.Fatal("DerivedTrack returned false for eligible German PGS subtitle")
	}
	if !(&trackPicks{subtitle: derivedTrack}).bind(collection.Copy{
		TrackList: "list",
		Reading:   media.Reading{Tracks: append(slices.Clone(each.copy.Reading.Tracks), media.Track{Index: 11, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true})},
	}) {
		t.Fatal("derived track fixture did not bind cleanly to copy")
	}
	each.version.Tracks = append(each.version.Tracks, imageSource, derivedTrack)
	each.copy.Reading.Tracks = append(each.copy.Reading.Tracks, media.Track{Index: 11, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true})
	request.PreferredAudioLanguage = "deu"    // only matches commentary list.5
	request.PreferredSubtitleLanguage = "deu" // only matches image list.11 and derived track
	softPicks(request, &each)
	if each.picks.audio.ID != "" || each.hintAudio {
		t.Errorf("converted audio hint picked commentary track %q (hintAudio=%v)", each.picks.audio.ID, each.hintAudio)
	}
	if each.picks.subtitle.ID != "" || each.hintSubtitle {
		t.Errorf("converted subtitle hint picked derived track %q (hintSubtitle=%v)", each.picks.subtitle.ID, each.hintSubtitle)
	}

	explicit := "list.0"
	request.AudioTrackID = &explicit
	request.PreferredAudioLanguage = "fra"
	request.PreferredSubtitleLanguage = ""
	each.picks.audio = each.version.Tracks[0]
	each.hintAudio = false
	softPicks(request, &each)
	if each.picks.audio.ID != "list.0" || each.hintAudio {
		t.Errorf("converted audio hint overrode explicit pick: got %q (hintAudio=%v)", each.picks.audio.ID, each.hintAudio)
	}
}

func TestHintSubtitleRanking(t *testing.T) {
	newSubFixture := func(subs []collection.Track) (Request, candidate) {
		request, each := softFixture()
		tracks := []collection.Track{each.version.Tracks[0]}
		raw := []media.Track{each.copy.Reading.Tracks[0]}
		for i, sub := range subs {
			id := "list." + string(rune('1'+i))
			sub.ID = id
			if sub.Kind == "" {
				sub.Kind = "subtitle"
			}
			if sub.Codec == "" {
				sub.Codec = "subrip"
			}
			sub.Text = true
			if sub.Language == "" {
				sub.Language = "eng"
			}
			tracks = append(tracks, sub)
			raw = append(raw, media.Track{Index: i + 1, Kind: "subtitle", Codec: sub.Codec, Text: true, Title: sub.Title})
		}
		each.version.Tracks = tracks
		each.copy.Reading.Tracks = raw
		request.PreferredSubtitleLanguage = "eng"
		return request, each
	}

	t.Run("plain full beats earlier hearing-impaired full", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Title: "English (SDH)", HearingImpaired: true},
			{Title: "English"},
		})
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want plain full list.2 over SDH full list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("hearing-impaired full beats earlier forced track", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Title: "Forced", Forced: true},
			{Title: "English (SDH)", HearingImpaired: true},
		})
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want SDH full list.2 over forced list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("hearing-impaired full beats earlier forced-and-SDH track", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Title: "Forced SDH", Forced: true, HearingImpaired: true},
			{Title: "English (SDH)", HearingImpaired: true},
		})
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want SDH full list.2 over forced+SDH list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("exact forced beats base-language plain full", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Language: "eng", Title: "English"},
			{Language: "eng-US", Title: "Forced", Forced: true},
		})
		request.PreferredSubtitleLanguage = "eng-US"
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want exact forced list.2 over base plain list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("converted playback ranks plain full before SDH full before forced", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Title: "Forced", Forced: true},
			{Title: "English (SDH)", HearingImpaired: true},
		})
		each.conversion = &conversion{reencoded: true}
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("converted playback picked %q, want SDH full list.2 over forced list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("base-language SDH full beats earlier base-language forced", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Language: "eng", Title: "Forced", Forced: true},
			{Language: "eng", Title: "English (SDH)", HearingImpaired: true},
		})
		request.PreferredSubtitleLanguage = "eng-GB"
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want base SDH full list.2 over base forced list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("derived non-SDH track beats earlier SDH track", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Title: "English (SDH)", HearingImpaired: media.IsSDHTitle("English (SDH)")},
			{Title: "English (non-SDH)", HearingImpaired: media.IsSDHTitle("English (non-SDH)")},
		})
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want non-SDH track list.2 over earlier SDH track list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("SDH full beats unflagged forced and signs tracks", func(t *testing.T) {
		for _, secondTitle := range []string{"English (Forced)", "Signs & Songs", "Signs/Songs", "Signs only", "Songs & Signs", "Signs", "Songs", "Forced / Signs"} {
			request, each := newSubFixture([]collection.Track{
				{Title: "English (SDH)", HearingImpaired: true},
				{Title: secondTitle},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.1" {
				t.Errorf("%q: picked %q, want SDH full list.1", secondTitle, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("unflagged signs-and-songs listed first loses to full dialogue", func(t *testing.T) {
		for _, firstTitle := range []string{"Signs & Songs", "Signs/Songs", "Signs only", "Songs & Signs", "Signs", "Songs", "Forced / Signs"} {
			request, each := newSubFixture([]collection.Track{
				{Title: firstTitle},
				{Title: "English"},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" {
				t.Errorf("%q: picked %q, want full list.2", firstTitle, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("compound and negated full titles are treated as plain full", func(t *testing.T) {
		for _, title := range []string{"Dialogue & Signs", "Full + Signs", "Full (with Signs)", "English (Non-Forced)"} {
			request, each := newSubFixture([]collection.Track{
				{Title: title},
				{Title: "English"},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.1" {
				t.Errorf("%q: picked %q, want first plain full list.1", title, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("title-word forced and signs-and-songs beat disposition-flagged forced", func(t *testing.T) {
		for _, secondTitle := range []string{"English (Forced)", "Signs & Songs"} {
			request, each := newSubFixture([]collection.Track{
				{Title: "English", Forced: true},
				{Title: secondTitle},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" {
				t.Errorf("%q: picked %q, want title-word track list.2 over disposition-flagged forced list.1", secondTitle, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("exact forced picture beats base-language plain full text", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{
			{Language: "eng", Title: "English"},
			{Language: "eng-US", Title: "Forced", Forced: true},
		})
		each.version.Tracks[2].Codec = "hdmv_pgs_subtitle"
		each.version.Tracks[2].Text = false
		each.version.Tracks[2].Image = true
		each.copy.Reading.Tracks[2].Codec = "hdmv_pgs_subtitle"
		each.copy.Reading.Tracks[2].Text = false
		each.copy.Reading.Tracks[2].Image = true
		request.Device.File.SubtitlesByContainer["mkv"] = append(request.Device.File.SubtitlesByContainer["mkv"], "hdmv_pgs_subtitle")
		request.PreferredSubtitleLanguage = "eng-US"
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want exact forced picture list.2 over base plain full text list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("text beats picture within the same language and kind in both orders", func(t *testing.T) {
		for _, converted := range []bool{false, true} {
			for _, picFirst := range []bool{true, false} {
				request, each := softFixture()
				text := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English"}
				pic := collection.Track{ID: "list.2", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng", Title: "English"}
				rawText := media.Track{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Title: "English"}
				rawPic := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Title: "English"}
				if picFirst {
					pic.ID, text.ID = "list.1", "list.2"
					rawPic.Index, rawText.Index = 1, 2
					each.version.Tracks = []collection.Track{each.version.Tracks[0], pic, text}
					each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawPic, rawText}
					each.bitmap = map[string]int{"list.1": 1}
				} else {
					each.version.Tracks = []collection.Track{each.version.Tracks[0], text, pic}
					each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawText, rawPic}
					each.bitmap = map[string]int{"list.2": 2}
				}
				request.Device.File.SubtitlesByContainer = map[string][]string{"mkv": {"subrip", "hdmv_pgs_subtitle"}}
				request.Device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}}
				request.PreferredSubtitleLanguage = "eng"
				if converted {
					each.conversion = &conversion{reencoded: true}
				}
				softPicks(request, &each)
				if each.picks.subtitle.ID != text.ID {
					t.Errorf("converted=%v picFirst=%v: picked %q, want text %q", converted, picFirst, each.picks.subtitle.ID, text.ID)
				}
			}
		}
	})

	t.Run("commentary subtitles are never selected automatically", func(t *testing.T) {
		for _, converted := range []bool{false, true} {
			for _, tc := range []struct {
				name string
				sub  collection.Track
			}{
				{"flagged commentary", collection.Track{Title: "English", Commentary: true}},
				{"title commentary", collection.Track{Title: "Director Commentary"}},
			} {
				request, each := newSubFixture([]collection.Track{tc.sub})
				if converted {
					each.conversion = &conversion{reencoded: true}
				}
				softPicks(request, &each)
				if each.picks.subtitle.ID != "" {
					t.Errorf("converted=%v %s: picked commentary subtitle %q, want none", converted, tc.name, each.picks.subtitle.ID)
				}
				request2, each2 := newSubFixture([]collection.Track{
					tc.sub,
					{Title: "English"},
				})
				if converted {
					each2.conversion = &conversion{reencoded: true}
				}
				softPicks(request2, &each2)
				if each2.picks.subtitle.ID != "list.2" {
					t.Errorf("converted=%v %s with full: picked %q, want full list.2", converted, tc.name, each2.picks.subtitle.ID)
				}
			}
		}
	})

	t.Run("plain full picture beats text SDH on direct and converted playback", func(t *testing.T) {
		for _, converted := range []bool{false, true} {
			request, each := softFixture()
			sdhText := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)", HearingImpaired: true}
			fullPic := collection.Track{ID: "list.2", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng", Title: "English"}
			rawSDH := media.Track{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Title: "English (SDH)", HearingImpaired: true}
			rawPic := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Title: "English"}
			each.version.Tracks = []collection.Track{each.version.Tracks[0], sdhText, fullPic}
			each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawSDH, rawPic}
			each.bitmap = map[string]int{"list.2": 2}
			request.Device.File.SubtitlesByContainer = map[string][]string{"mkv": {"subrip", "hdmv_pgs_subtitle"}}
			request.Device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}}
			request.PreferredSubtitleLanguage = "eng"
			if converted {
				each.conversion = &conversion{reencoded: true}
			}
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" {
				t.Errorf("converted=%v: picked %q, want plain full picture list.2 ahead of text SDH list.1", converted, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("unreadable WebVTT text falls back to deliverable picture subtitle", func(t *testing.T) {
		for _, converted := range []bool{false, true} {
			request, each := softFixture()
			pic := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
			unreadableText := collection.Track{ID: "list.2", Kind: "subtitle", Codec: "ass", Text: true, Language: "eng"}
			rawPic := media.Track{Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true}
			rawText := media.Track{Index: 2, Kind: "subtitle", Codec: "ass", Text: true, Unreadable: true}
			each.version.Tracks = []collection.Track{each.version.Tracks[0], pic, unreadableText}
			each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawPic, rawText}
			each.bitmap = map[string]int{"list.1": 1}
			request.Device.File.SubtitlesByContainer = map[string][]string{}
			request.Device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}}
			request.PreferredSubtitleLanguage = "eng"
			if converted {
				each.conversion = &conversion{reencoded: true}
			}
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.1" || each.hintWebVTT {
				t.Errorf("converted=%v: picked %q (hintWebVTT=%v), want picture list.1 via bitmap cues", converted, each.picks.subtitle.ID, each.hintWebVTT)
			}
		}
	})

	t.Run("fallbackHintSubtitleWithoutWebVTT picks deliverable picture subtitle", func(t *testing.T) {
		for _, converted := range []bool{false, true} {
			request, each := softFixture()
			pic := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
			text := collection.Track{ID: "list.2", Kind: "subtitle", Codec: "ass", Text: true, Language: "eng"}
			rawPic := media.Track{Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true}
			rawText := media.Track{Index: 2, Kind: "subtitle", Codec: "ass", Text: true}
			each.version.Tracks = []collection.Track{each.version.Tracks[0], pic, text}
			each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawPic, rawText}
			each.bitmap = map[string]int{"list.1": 1}
			request.Device.File.SubtitlesByContainer = map[string][]string{}
			request.Device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}}
			request.PreferredSubtitleLanguage = "eng"
			if converted {
				each.conversion = &conversion{reencoded: true}
			}
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" || !each.hintWebVTT {
				t.Fatalf("converted=%v: initial pick = %q (hintWebVTT=%v), want readable text list.2", converted, each.picks.subtitle.ID, each.hintWebVTT)
			}
			each.fallbackHintSubtitleWithoutWebVTT(request)
			if each.picks.subtitle.ID != "list.1" || each.hintWebVTT || each.webVTT != nil || !each.hintSubtitle {
				t.Errorf("converted=%v: fallback pick = %q (hintSubtitle=%v hintWebVTT=%v webVTT=%v), want picture list.1",
					converted, each.picks.subtitle.ID, each.hintSubtitle, each.hintWebVTT, each.webVTT)
			}
		}
	})

	t.Run("preferredSubtitle skips derived tracks", func(t *testing.T) {
		request, each := softFixture()
		imageSource := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "deu"}
		derivedTrack, ok := collection.DerivedTrack(imageSource)
		if !ok {
			t.Fatal("DerivedTrack returned false for eligible German PGS subtitle")
		}
		each.version.Tracks = []collection.Track{each.version.Tracks[0], derivedTrack}
		each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], {Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true}}
		request.Device.File.SubtitlesByContainer = map[string][]string{"mkv": {"subrip"}}
		request.Device.Subtitles = LinkedSubtitles{ExternalText: []string{"webvtt"}}
		played, _ := defaultAudio(each.version)
		if track, webVTT, found := preferredSubtitle(request.Device, each.version, each.copy, nil, played.ID, "deu", true); found {
			t.Fatalf("preferredSubtitle picked derived track %+v (webVTT=%v), want none", track, webVTT)
		}
	})

	t.Run("unreadable SRT falls back to working PGS when player supports both", func(t *testing.T) {
		request, each := softFixture()
		unreadableSRT := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}
		pgs := collection.Track{ID: "list.2", Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "eng"}
		rawSRT := media.Track{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Unreadable: true}
		rawPGS := media.Track{Index: 2, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true}
		each.version.Tracks = []collection.Track{each.version.Tracks[0], unreadableSRT, pgs}
		each.copy.Reading.Tracks = []media.Track{each.copy.Reading.Tracks[0], rawSRT, rawPGS}
		request.Device.File.SubtitlesByContainer = map[string][]string{"mkv": {"subrip", "hdmv_pgs_subtitle"}}
		request.PreferredSubtitleLanguage = "eng"
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.2" {
			t.Errorf("picked %q, want working PGS list.2 over unreadable SRT list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("commentary subtitles including joined names are skipped", func(t *testing.T) {
		for _, title := range []string{"Commentary1", "AudioCommentary"} {
			request, each := newSubFixture([]collection.Track{
				{Title: title},
				{Title: "English"},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" {
				t.Errorf("%q: picked %q, want English list.2", title, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("negated commentary title is not excluded", func(t *testing.T) {
		request, each := newSubFixture([]collection.Track{{Title: "English (No Commentary)"}})
		softPicks(request, &each)
		if each.picks.subtitle.ID != "list.1" {
			t.Errorf("picked %q, want English (No Commentary) list.1", each.picks.subtitle.ID)
		}
	})

	t.Run("compound full and SDH titles are not demoted as signs", func(t *testing.T) {
		for _, title := range []string{"SDH + Songs", "English SDH, Signs & Songs", "Dialogues & Signs", "Subtitles + Signs", "Subs + Signs", "English (all text, Signs)", "English + Signs", "English w/ Signs", "Signs included", "English plus Signs", "English (w/ Signs & Songs)"} {
			request, each := newSubFixture([]collection.Track{
				{Title: title, HearingImpaired: media.IsSDHTitle(title)},
				{Title: "Signs & Songs"},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.1" {
				t.Errorf("%q: picked %q, want %q ahead of Signs & Songs", title, each.picks.subtitle.ID, "list.1")
			}
		}
	})

	t.Run("signs-only titles mentioning full or dialogue stay demoted below plain full", func(t *testing.T) {
		for _, title := range []string{"Signs only (no full dialogue)", "Signs & Songs (without full dialogue)", "Signs & Songs (English Dialogue)", "Signs & Songs (for dubbed dialogue)", "Signs (Dialogue-free)", "Songs & Signs - Complete", "Full Signs & Songs", "Complete Signs/Songs", "Signs & Songs [Full]"} {
			request, each := newSubFixture([]collection.Track{
				{Title: title},
				{Title: "English"},
			})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.2" {
				t.Errorf("%q: picked %q, want full list.2", title, each.picks.subtitle.ID)
			}
		}
	})

	t.Run("explicit subtitle pick still wins for signs forced commentary and picture", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sub  collection.Track
		}{
			{"signs and songs", collection.Track{Title: "Signs & Songs"}},
			{"forced", collection.Track{Title: "Forced", Forced: true}},
			{"commentary", collection.Track{Title: "Director Commentary", Commentary: true}},
			{"picture", collection.Track{Codec: "hdmv_pgs_subtitle", Text: false, Image: true}},
		} {
			request, each := newSubFixture([]collection.Track{tc.sub, {Title: "English"}})
			if tc.sub.Image {
				each.version.Tracks[1].Text = false
				each.copy.Reading.Tracks[1].Codec = tc.sub.Codec
				each.copy.Reading.Tracks[1].Text = false
				each.copy.Reading.Tracks[1].Image = true
				request.Device.File.SubtitlesByContainer["mkv"] = append(request.Device.File.SubtitlesByContainer["mkv"], tc.sub.Codec)
			}
			pick := "list.1"
			request.SubtitleTrackID = &pick
			each = assess(request, each.version, []collection.Copy{each.copy})
			softPicks(request, &each)
			if each.picks.subtitle.ID != "list.1" {
				t.Errorf("%s: explicit pick got %q, want list.1", tc.name, each.picks.subtitle.ID)
			}
		}
	})
}

// Every honored audio hint names selectedAudioTrackId, including when the
// matched track is the container's default (for both choosesAudio true and
// false), while special default tracks (commentary / audio description) are
// never hinted.
func TestHonoredDefaultAudioHintReportsSelectedTrackID(t *testing.T) {
	for _, choosesAudio := range []bool{true, false} {
		name := "choosesAudio=true"
		if !choosesAudio {
			name = "choosesAudio=false"
		}
		t.Run(name, func(t *testing.T) {
			request, each := softFixture()
			request.Device.File.ChoosesAudio = choosesAudio
			request.PreferredAudioLanguage = "eng"
			softPicks(request, &each)
			if !each.hintAudio {
				t.Fatalf("expected hintAudio=true when default eng track matches")
			}
			started := answer(request, each, nil, 0)
			if started.SelectedAudioTrackID != "list.0" {
				t.Errorf("SelectedAudioTrackID = %q, want default list.0", started.SelectedAudioTrackID)
			}
		})
	}
	t.Run("commentary default is not hinted on choosesAudio=false", func(t *testing.T) {
		request, each := softFixture()
		request.Device.File.ChoosesAudio = false
		each.version.Tracks[0].Commentary = true
		request.PreferredAudioLanguage = "eng"
		softPicks(request, &each)
		if each.hintAudio {
			t.Fatalf("expected hintAudio=false for commentary default track")
		}
		if started := answer(request, each, nil, 0); started.SelectedAudioTrackID != "" {
			t.Errorf("SelectedAudioTrackID = %q, want empty for commentary default", started.SelectedAudioTrackID)
		}
	})
}

// Under a data cap, softPicksConverted honors preferredAudioLanguage (even when
// it matches the default track or beats a marked original) and
// preferredSubtitleLanguage, while explicit picks win.
func TestCappedSoftHintsAndOriginalPrecedence(t *testing.T) {
	t.Run("capped default match reports SelectedAudioTrackID", func(t *testing.T) {
		request, version, found := originalFixture()
		request.MaxBitrate = 4_000_000
		request.PreferredAudioLanguage = "eng"
		request.Device.File.ChoosesAudio = false
		each := assess(request, version, []collection.Copy{found})
		if !each.picks.skipOriginal {
			t.Fatalf("expected skipOriginal=true when preferredAudioLanguage matches eng")
		}
		softPicks(request, &each)
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "list.0" {
			t.Errorf("capped default-only SelectedAudioTrackID = %q, want list.0", started.SelectedAudioTrackID)
		}
	})

	t.Run("capped converted honors non-default audio and skips marked original", func(t *testing.T) {
		request, version, found := originalFixture()
		isDub := false
		version.Tracks = append(version.Tracks, collection.Track{
			ID: "list.3", Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub,
		})
		found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
			Index: 4, Kind: "audio", Codec: "aac", Channels: 2, Language: "fra", Original: &isDub,
		})
		request.MaxBitrate = 4_000_000
		request.PreferredAudioLanguage = "fra"
		each := assess(request, version, []collection.Copy{found})
		each.conversion = &conversion{reencoded: true, soundID: "list.3"}
		softPicks(request, &each)
		if each.picks.audio.ID != "list.3" || !each.hintAudio {
			t.Fatalf("got audio=%q hintAudio=%v, want list.3 (true)", each.picks.audio.ID, each.hintAudio)
		}
		started := answer(request, each, nil, 0)
		if started.SelectedAudioTrackID != "list.3" {
			t.Errorf("SelectedAudioTrackID = %q, want fra list.3 over original jpn", started.SelectedAudioTrackID)
		}
	})

	t.Run("explicit pick wins over hint under a cap", func(t *testing.T) {
		request, version, found := originalFixture()
		explicit := "list.0"
		request.AudioTrackID = &explicit
		request.MaxBitrate = 4_000_000
		request.PreferredAudioLanguage = "jpn"
		each := assess(request, version, []collection.Copy{found})
		softPicks(request, &each)
		if each.picks.audio.ID != "list.0" || each.hintAudio {
			t.Fatalf("got audio=%q hintAudio=%v, want explicit list.0 (false)", each.picks.audio.ID, each.hintAudio)
		}
	})
}

// Under a cap, a hinted unrated track steps down to stereo AAC when allowed,
// and otherwise returns nil so keeps() falls back to the unhinted track rather
// than forcing a re-encode.
func TestKeepsFallsBackWhenHintedAudioExceedsCap(t *testing.T) {
	eng := collection.Track{ID: "t.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}
	fra := collection.Track{ID: "t.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "fra"}
	version, found, source := soundFixture(eng, fra)
	found.Container = "mkv"
	found.Keyframes = source.Keyframes
	found.VideoEndTicks = source.VideoEnd
	// Exact peak where video (8 Mbps) + stereo AAC (192 kbps) * 1.25 = 10,240,000 fits,
	// while unrated fra copied as-is falls back to peak.Bps (20 Mbps).
	found.Peak = media.Peak{Bps: 20_000_000, VideoBps: 8_000_000, Exact: true, InitBytes: 100}
	source.Streams[1].BitRate = 192_000
	source.Streams[2].BitRate = 0
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})
	device.File = FileCapability{Containers: []string{"mkv"}}
	cut := cutOf(t, source)
	ask := capAsk{maxBitrate: 10_240_000, capWidth: 1280, peak: found.Peak}
	hintedPick := trackPicks{audio: fra, audioIndex: 2}
	if got, err := cut.under(device, version, found, hintedPick, ask); err != nil || got == nil || got.sound.Sent != "converted" || got.soundID != "t.1" {
		t.Fatalf("expected hinted fra to step down to stereo AAC under cap, got %+v err=%v", got, err)
	}
	noAAC := soundDevice(AudioCapability{"eac3", 6})
	if got, err := cut.under(noAAC, version, found, hintedPick, ask); err != nil || got != nil {
		t.Fatalf("expected unrated fra without AAC step-down to return nil, got %+v err=%v", got, err)
	}
}

// softPicksConverted still offers WebVTT for a matching subtitle hint when the
// direct-play candidate carried DeviceCannotPlay (as capped HLS copy and
// capped re-encode do for incompatible containers).
func TestSoftPicksConvertedOffersWebVTTDespiteDirectPlayRefusal(t *testing.T) {
	request, each := softFixture()
	each.refusal = DeviceCannotPlay
	request.PreferredSubtitleLanguage = "fra"
	softPicksConverted(request, &each)
	if each.picks.subtitle.ID != "list.4" || !each.hintSubtitle || !each.hintWebVTT || each.webVTT == nil || *each.webVTT != 4 {
		t.Fatalf("got subtitle=%q hintSub=%v hintWebVTT=%v webVTT=%v, want list.4 offered via WebVTT",
			each.picks.subtitle.ID, each.hintSubtitle, each.hintWebVTT, each.webVTT)
	}
}
