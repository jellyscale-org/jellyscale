package playback

import (
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

const pictureCodec = "hdmv_pgs_subtitle"

// pictureFixture is a film that plays as it is, with an English text subtitle and
// three picture subtitles of its own file, the kind text can be read from. The
// player shows the subtitle codecs it is given. The film's own picture is its
// first stream, so every track's place in the list is one short of its stream.
func pictureFixture(shown ...string) (Request, collection.Version, collection.Copy) {
	return pictureFixtureOf(pictureCodec, shown...)
}

// pictureFixtureOf is that film with picture subtitles of another codec.
func pictureFixtureOf(codec string, shown ...string) (Request, collection.Version, collection.Copy) {
	version := collection.Version{ID: "version", State: "read", Tracks: []collection.Track{
		{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
		{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		{ID: "list.2", Kind: "subtitle", Codec: codec, Image: true, Language: "eng"},
		{ID: "list.3", Kind: "subtitle", Codec: codec, Image: true, Language: "spa", Forced: true},
		{ID: "list.4", Kind: "subtitle", Codec: codec, Image: true, Language: "fra", HearingImpaired: true},
	}}
	copy := collection.Copy{ID: "copy", VersionID: version.ID, TrackList: "list", Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "h264", Width: 320, Height: 180, FrameRate: 24},
			Tracks: []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Default: true},
				{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true},
				{Index: 3, Kind: "subtitle", Codec: codec, Image: true},
				{Index: 4, Kind: "subtitle", Codec: codec, Image: true},
				{Index: 5, Kind: "subtitle", Codec: codec, Image: true},
			},
		}}
	device := Device{
		Delivery:  []string{"file"},
		File:      FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mkv": shown}},
		Video:     []VideoCapability{{Codec: "h264", MaxLevel: 52, MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
	return Request{TitleID: "title", Versions: []collection.Version{version}, Device: device}, version, copy
}

// The subtitles of pictureFixture as a player that shows only text, and one that
// shows the pictures too, is told them.
var (
	textOnly = []string{"subrip"}
	pictures = []string{"subrip", pictureCodec}

	picturesNotShown = []TrackSent{
		{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)},
		{TrackID: "list.2", Delivery: "unavailable", FileOrder: media.Ptr(1), Reason: "player-cannot-show"},
		{TrackID: "list.3", Delivery: "unavailable", FileOrder: media.Ptr(2), Reason: "player-cannot-show"},
		{TrackID: "list.4", Delivery: "unavailable", FileOrder: media.Ptr(3), Reason: "player-cannot-show"},
	}
	picturesShown = []TrackSent{
		{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)},
		{TrackID: "list.2", Delivery: "in-file", FileOrder: media.Ptr(1)},
		{TrackID: "list.3", Delivery: "in-file", FileOrder: media.Ptr(2)},
		{TrackID: "list.4", Delivery: "in-file", FileOrder: media.Ptr(3)},
	}
)

// A Play without a subtitle pick is answered as it was before a picture subtitle
// could have text read from it: no hint, no default flag and no forced or
// hearing-impaired flag on a picture subtitle changes what is chosen, listed or
// planned, which is all of the answer the film of another kind of picture
// subtitle, with no text to read from it, is answered with.
func TestAPlayWithoutASubtitlePickIsAnsweredAsItWasWhateverThePictureSubtitlesSay(t *testing.T) {
	for _, item := range []struct {
		name       string
		shown      []string
		hint       string
		pgsDefault bool
		selected   string
		want       []TrackSent
	}{
		{"no hint, pictures not shown", textOnly, "", false, "", picturesNotShown},
		{"a hint of a language a text and a picture subtitle share, pictures not shown", textOnly, "eng", false, "list.1", picturesNotShown},
		{"a hint of a language only a picture subtitle has, pictures not shown", textOnly, "spa", false, "", picturesNotShown},
		{"a picture subtitle marked default, pictures not shown", textOnly, "eng", true, "list.1", picturesNotShown},
		{"no hint, pictures shown", pictures, "", false, "", picturesShown},
		{"a hint of a language only a picture subtitle has, pictures shown", pictures, "spa", false, "list.3", picturesShown},
		{"a picture subtitle marked default, pictures shown", pictures, "eng", true, "list.1", picturesShown},
	} {
		t.Run(item.name, func(t *testing.T) {
			play := func(codec string) (candidate, Started) {
				shown := slices.Clone(item.shown)
				for at := range shown {
					if shown[at] == pictureCodec {
						shown[at] = codec
					}
				}
				request, version, copy := pictureFixtureOf(codec, shown...)
				request.PreferredSubtitleLanguage = item.hint
				version.Tracks[2].Default = item.pgsDefault
				each := assess(request, version, []collection.Copy{copy})
				softPicks(request, &each)
				return each, answer(request, each, nil, 0)
			}
			each, started := play(pictureCodec)
			if each.refusal != "" || each.webVTT != nil {
				t.Fatalf("the film is refused %q with WebVTT %v, want it played as it is", each.refusal, each.webVTT)
			}
			if started.Delivery != "file" || started.SelectedSubtitleTrackID != item.selected {
				t.Errorf("the answer delivers %q and selects %q, want the file as it is and %q", started.Delivery, started.SelectedSubtitleTrackID, item.selected)
			}
			if !reflect.DeepEqual(started.Subtitles, item.want) {
				t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, item.want)
			}
			plan := planOf(each, started)
			if plan.Revision != avPlanRevision || plan.WebVTT != nil {
				t.Errorf("the plan is of revision %d with WebVTT %v, want revision %d with none", plan.Revision, plan.WebVTT, avPlanRevision)
			}
			other, otherStarted := play("dvd_subtitle")
			if otherPlan := planOf(other, otherStarted); !reflect.DeepEqual(started, otherStarted) || !reflect.DeepEqual(plan, otherPlan) {
				t.Errorf("the answer is %+v with the plan %+v, want those of the film with no text to read: %+v, %+v", started, plan, otherStarted, otherPlan)
			}
		})
	}
}

// A picture subtitle picked as itself is played as it always was: in the file
// for a player that shows it, and refused for one that does not, never as the
// text read from it nor as another track.
func TestAPictureSubtitlePickedAsItselfIsPlayedInTheFileOrRefused(t *testing.T) {
	pick := "list.2"

	request, version, copy := pictureFixture(pictures...)
	request.SubtitleTrackID = &pick
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != "" || each.webVTT != nil {
		t.Fatalf("the pick is refused %q with WebVTT %v, want it played in the file", each.refusal, each.webVTT)
	}
	started := answer(request, each, nil, 0)
	if started.SelectedSubtitleTrackID != pick || !reflect.DeepEqual(started.Subtitles, picturesShown) {
		t.Errorf("the answer selects %q and lists %+v, want %q and %+v", started.SelectedSubtitleTrackID, started.Subtitles, pick, picturesShown)
	}

	request, version, copy = pictureFixture(textOnly...)
	request.SubtitleTrackID = &pick
	if each := assess(request, version, []collection.Copy{copy}); each.refusal != TrackUnavailable || each.webVTT != nil {
		t.Errorf("the pick is refused %q with WebVTT %v, want %q and no WebVTT", each.refusal, each.webVTT, TrackUnavailable)
	}
}
