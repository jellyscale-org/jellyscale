package playback

import (
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// besideFixture is a film that plays as it is, with a French subtitle in its
// file, and the files beside it as a title lists them: a Dutch text subtitle, a
// pair of picture subtitles, a sound, and a text subtitle that can't be read.
// The numbers are those the engine knows the files by.
func besideFixture() (Request, collection.Version, collection.Copy) {
	version := collection.Version{ID: "version", State: "read", Tracks: []collection.Track{
		{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
		{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "fra"},
		{ID: "text.0", Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Language: "nld"},
		{ID: "pair.0", Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true, Language: "eng"},
		{ID: "pair.1", Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true, Language: "deu"},
		{ID: "sound.0", Kind: "audio", Codec: "ac3", Channels: 6, Beside: true, Language: "ita"},
		{ID: "bad.0", Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Language: "spa"},
	}}
	read := func(tracks ...media.Track) *media.Reading { return &media.Reading{Tracks: tracks} }
	copy := collection.Copy{ID: "copy", VersionID: version.ID, TrackList: "list", Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 320, Height: 180, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 0, Kind: "audio", Codec: "aac", Channels: 2, Default: true},
				{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true},
			},
		},
		Besides: library.Besides{
			{Usable: true, TrackList: "text", Numbers: []int{1025},
				Reading: read(media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Key: "film.nl.srt"})},
			{Usable: true, TrackList: "pair", Numbers: []int{1026, 1027},
				Reading: read(media.Track{Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true, Key: "film.idx"},
					media.Track{Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true, Key: "film.idx", PairPosition: 1})},
			{Usable: true, TrackList: "sound", Numbers: []int{1028},
				Reading: read(media.Track{Kind: "audio", Codec: "ac3", Channels: 6, Beside: true, Key: "film.it.ac3"})},
			{Usable: true, TrackList: "bad", Numbers: []int{1029},
				Reading: read(media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Key: "film.es.srt", Unreadable: true})},
		}}
	device := Device{
		Delivery:  []string{"file"},
		File:      FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}}},
		Video:     []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
	return Request{TitleID: "title", Versions: []collection.Version{version}, Device: device}, version, copy
}

// withoutFiles is the same film as the copy, kept somewhere else, with no file
// beside it.
func withoutFiles(copy collection.Copy) collection.Copy {
	copy.ID, copy.Besides = "elsewhere", nil
	return copy
}

// A text subtitle file beside the film is picked like any track: it is
// delivered as WebVTT, from the copy it is beside, whichever copy of the film
// comes first, and the film is left as it is.
func TestAPickedTextSubtitleFileBesideTheFilmIsDeliveredAsWebVTTFromTheCopyThatHasIt(t *testing.T) {
	request, version, copy := besideFixture()
	pick := "text.0"
	request.SubtitleTrackID = &pick

	each := assess(request, version, []collection.Copy{withoutFiles(copy), copy})
	if each.refusal != "" || each.copy.ID != "copy" || each.webVTT == nil || *each.webVTT != 1025 {
		t.Fatalf("the pick is %q from copy %q with WebVTT %v, want no refusal, copy and the file's number 1025", each.refusal, each.copy.ID, each.webVTT)
	}
	started := answer(request, each, nil, 0)
	if started.Delivery != "file" || started.SelectedSubtitleTrackID != pick {
		t.Errorf("the answer delivers %q and selects %q, want the file as it is and %q", started.Delivery, started.SelectedSubtitleTrackID, pick)
	}
	want := []TrackSent{
		{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)},
		{TrackID: "text.0", Delivery: "webvtt"},
		{TrackID: "pair.0", Delivery: "unavailable", Reason: "player-cannot-show"},
		{TrackID: "pair.1", Delivery: "unavailable", Reason: "player-cannot-show"},
		{TrackID: "bad.0", Delivery: "unavailable", Reason: "player-cannot-show"},
	}
	if !reflect.DeepEqual(started.Subtitles, want) {
		t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, want)
	}
	plan := planOf(each, started)
	if plan.CopyID != "copy" || plan.WebVTT == nil || *plan.WebVTT != 1025 {
		t.Errorf("the plan serves WebVTT %v of copy %q, want 1025 of copy", plan.WebVTT, plan.CopyID)
	}
}

// The copy a version is played from is one of its own: the search for the copy
// that has a picked file beside the film never reaches the copy of another
// version, whether or not a track is picked.
func TestAVersionIsNeverPlayedFromACopyOfAnotherVersion(t *testing.T) {
	request, version, copy := besideFixture()
	another := withoutFiles(copy)
	another.ID, another.VersionID = "another", "another version"
	for _, test := range []struct {
		name string
		pick *string
	}{
		{"no track picked", nil},
		{"a subtitle in the film picked", media.Ptr("list.1")},
	} {
		t.Run(test.name, func(t *testing.T) {
			request.SubtitleTrackID = test.pick
			if each := assess(request, version, []collection.Copy{another, copy}); each.refusal != "" || each.copy.ID != "copy" {
				t.Errorf("the film is refused as %q and played from copy %q, want no refusal and copy", each.refusal, each.copy.ID)
			}
		})
	}
}

// Only a text subtitle file that was read can be picked from beside the film:
// of the rest, nothing is played in its place.
func TestAPickOfAnyOtherTrackBesideTheFilmIsRefusedAndNothingIsPlayedInItsPlace(t *testing.T) {
	for _, test := range []struct {
		name   string
		pick   string
		audio  bool
		copies func(copy collection.Copy) []collection.Copy // The copies of the film, as Play lists them; just the copy by default.
	}{
		{name: "the first picture of a pair", pick: "pair.0"},
		{name: "a later picture of a pair", pick: "pair.1"},
		{name: "a sound file", pick: "sound.0", audio: true},
		{name: "a subtitle file that can't be read", pick: "bad.0"},
		{name: "a subtitle file that is not checked", pick: "text.0", copies: func(copy collection.Copy) []collection.Copy {
			copy.Besides = slices.Clone(copy.Besides)
			copy.Besides[0].Usable = false
			return []collection.Copy{copy}
		}},
		{name: "a subtitle file of a copy that is gone", pick: "text.0", copies: func(copy collection.Copy) []collection.Copy {
			elsewhere := withoutFiles(copy)
			copy.Held = true
			return []collection.Copy{elsewhere, copy}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := besideFixture()
			copies := []collection.Copy{copy}
			if test.copies != nil {
				copies = test.copies(copy)
			}
			if test.audio {
				request.AudioTrackID = &test.pick
			} else {
				request.SubtitleTrackID = &test.pick
			}
			if each := assess(request, version, copies); each.refusal != TrackUnavailable || each.webVTT != nil {
				t.Errorf("the pick of %q is %q with WebVTT %v, want %q and none", test.pick, each.refusal, each.webVTT, TrackUnavailable)
			}
		})
	}
}

// A subtitle file beside the film is listed as unavailable until something picks
// it, and a wish for its language picks it as an exact pick does.
func TestASubtitleHintChoosesATextSubtitleFileBesideTheFilm(t *testing.T) {
	request, version, copy := besideFixture()
	request.PreferredSubtitleLanguage = "nld"
	each := assess(request, version, []collection.Copy{copy})
	softPicks(request, &each)
	if each.refusal != "" || each.picks.subtitle.ID != "text.0" || each.webVTT == nil || *each.webVTT != 1025 {
		t.Errorf("the hint chose %q with WebVTT %v (refused %q), want the file", each.picks.subtitle.ID, each.webVTT, each.refusal)
	}
}

// A plan of a subtitle file beside the film is read as the number of a file
// beside the copy, not of a track in it, so a replica that doesn't know the
// file waits for one that does: a later revision than the in-file WebVTT plans
// and the HDR ones it may be kept with.
func TestAPlanOfATextSubtitleFileBesideTheFilmIsOfARevisionOlderBuildsWaitOn(t *testing.T) {
	version, found := ranged(spec.PQ, false, nil)
	number := 1025
	inFile := candidate{version: version, copy: found, webVTT: &number}
	beside := inFile
	beside.picks.subtitle = collection.Track{ID: "text.0", Kind: "subtitle", Beside: true}
	hdr1080 := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(1920, 1080, 120, "hevc", "hevc", spec.PQ)
	hdr4K := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(3840, 2160, 13, "hevc", "av1", spec.PQ)
	preparedHDR4K := hdr4K
	preparedHDR4K.Prepared = true
	reencoded := func(each candidate, made spec.Spec) candidate {
		each.conversion = &conversion{made: made, reencoded: true}
		return each
	}

	for _, test := range []struct {
		name    string
		each    candidate
		started Started
		want    int
	}{
		{"in the file", inFile, Started{Delivery: "file"}, 3},
		{"beside the film", beside, Started{Delivery: "file"}, 7},
		{"beside the film, with a picture re-encoded in HDR to 1080p", reencoded(beside, hdr1080), Started{Delivery: "hls"}, 7},
		{"beside the film, with a picture re-encoded in HDR above 1080p", reencoded(beside, hdr4K), Started{Delivery: "hls"}, 7},
		{"beside the film, with a picture prepared in HDR", reencoded(beside, preparedHDR4K), Started{Delivery: "hls"}, 7},
		{"in the file, with a picture re-encoded in HDR above 1080p", reencoded(inFile, hdr4K), Started{Delivery: "hls"}, 5},
	} {
		if got := planOf(test.each, test.started).Revision; got != test.want {
			t.Errorf("the plan %s is of revision %d, want %d", test.name, got, test.want)
		}
	}
}
