package playback

import (
	"encoding/json"
	"reflect"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// cuesAndText is what an app that draws both kinds of subtitle from links lists.
var cuesAndText = LinkedSubtitles{ExternalText: []string{"webvtt"}, ExternalBitmap: []string{bitmapCuesPNG}}

// drawing is the film of pictureFixture played by an app that lists what it
// draws from links, with the subtitle track it picks, if any.
func drawing(listed LinkedSubtitles, pick string, shown ...string) (Request, collection.Version, collection.Copy) {
	request, version, copy := pictureFixture(shown...)
	request.Device.Subtitles = listed
	if pick != "" {
		request.SubtitleTrackID = &pick
	}
	return request, version, copy
}

// cueStreams is where each picture subtitle of pictureFixture is in its copy:
// not its place in the list, which is one short.
var cueStreams = map[string]int{"list.2": 3, "list.3": 4, "list.4": 5}

// cued is the subtitles of pictureFixture listed for an app that draws bitmap
// cues: its text subtitle as given, then each picture subtitle as cues, with no
// place in the file and no reason.
func cued(text TrackSent) []TrackSent {
	return []TrackSent{text,
		{TrackID: "list.2", Delivery: "bitmap-cues"},
		{TrackID: "list.3", Delivery: "bitmap-cues"},
		{TrackID: "list.4", Delivery: "bitmap-cues"}}
}

// A picture subtitle picked by an app that lists bitmap cues is delivered as
// cues on file delivery when the player does not list its format in
// device.file.subtitlesByContainer, and stays in-file with its file order when it does:
// no worker reads anything for the Play either way, and plan.Bitmap lists only
// tracks actually delivered as cues.
func TestAPictureSubtitlePickedByAnAppThatListedBitmapCuesIsDeliveredAsCues(t *testing.T) {
	inFile := TrackSent{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)}
	for _, test := range []struct {
		name     string
		shown    []string
		wantSubs []TrackSent
		wantCues map[string]int
	}{
		{"a player of text subtitles", textOnly, cued(inFile), cueStreams},
		{"a player of picture subtitles", pictures, picturesShown, map[string]int{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := drawing(cuesAndText, "list.3", test.shown...)
			each := assess(request, version, []collection.Copy{copy})
			if each.refusal != "" || each.webVTT != nil {
				t.Fatalf("the pick is refused %q with WebVTT %v, want it played with no worker", each.refusal, each.webVTT)
			}
			started := answer(request, each, nil, 0)
			if started.Delivery != "file" || started.SelectedSubtitleTrackID != "list.3" {
				t.Errorf("the answer delivers %q and selects %q, want the file as it is and %q", started.Delivery, started.SelectedSubtitleTrackID, "list.3")
			}
			if !reflect.DeepEqual(started.Subtitles, test.wantSubs) {
				t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, test.wantSubs)
			}
			plan := planOf(each, started)
			if plan.Revision != bitmapPlanRevision || plan.CopyID != "copy" || plan.WebVTT != nil || !reflect.DeepEqual(plan.Bitmap, test.wantCues) {
				t.Errorf("the plan is of revision %d for copy %q with WebVTT %v and cues %v, want revision %d for copy, no WebVTT and %v",
					plan.Revision, plan.CopyID, plan.WebVTT, plan.Bitmap, bitmapPlanRevision, test.wantCues)
			}
		})
	}
}

// On file delivery, only picture subtitles whose format is not listed in
// device.file.subtitlesByContainer are turned into bitmap-cues: a natively drawn format
// stays in-file with its file order and is omitted from plan.Bitmap.
func TestMixedPictureFormatsOnFileDelivery(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "list.2", pictures...)
	version.Tracks[3].Codec = "dvd_subtitle" // list.3 is not in device.file.subtitlesByContainer.
	copy.Reading.Tracks[3].Codec = "dvd_subtitle"
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != "" || each.webVTT != nil {
		t.Fatalf("the pick is refused %q with WebVTT %v, want it played with no worker", each.refusal, each.webVTT)
	}
	started := answer(request, each, nil, 0)
	wantSubs := []TrackSent{
		{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)},
		{TrackID: "list.2", Delivery: "in-file", FileOrder: media.Ptr(1)},
		{TrackID: "list.3", Delivery: "bitmap-cues"},
		{TrackID: "list.4", Delivery: "in-file", FileOrder: media.Ptr(3)},
	}
	if !reflect.DeepEqual(started.Subtitles, wantSubs) {
		t.Errorf("subtitles = %+v, want %+v", started.Subtitles, wantSubs)
	}
	plan := planOf(each, started)
	wantCues := map[string]int{"list.3": 4}
	if plan.Revision != bitmapPlanRevision || !reflect.DeepEqual(plan.Bitmap, wantCues) {
		t.Errorf("plan revision=%d bitmap=%v, want revision=%d bitmap=%v", plan.Revision, plan.Bitmap, bitmapPlanRevision, wantCues)
	}
	expl := explanationOf(t.Context(), request, []candidate{each}, &each, started, "")
	if expl.Delivery == nil || expl.Delivery.Subtitle != "" {
		t.Errorf("explain delivery.Subtitle = %+v, want empty for in-file picture pick", expl.Delivery)
	}
	// Picking the non-native picture format delivers it as bitmap-cues in both answer and explanation.
	dvd := "list.3"
	request.SubtitleTrackID = &dvd
	each = assess(request, version, []collection.Copy{copy})
	started = answer(request, each, nil, 0)
	expl = explanationOf(t.Context(), request, []candidate{each}, &each, started, "")
	if expl.Delivery == nil || expl.Delivery.Subtitle != "bitmap-cues" {
		t.Errorf("explain delivery.Subtitle = %+v, want bitmap-cues for non-native picture pick", expl.Delivery)
	}
}

// Over HLS, listing a picture subtitle format in device.file.subtitlesByContainer does not
// keep it in-file: it is delivered as bitmap-cues as today.
func TestPictureSubtitleListedInFileSubtitlesStaysBitmapCuesOverHLS(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "list.3", pictures...)
	each := assess(request, version, []collection.Copy{copy})
	each.shown, each.webVTT = "", nil
	each.conversion = &conversion{streamStartMs: 42, sound: SoundSent{Sent: "as-it-is", Codec: "aac", Channels: 2}, soundID: "list.0", why: []string{}}
	each.offerWebVTT()
	started := answer(request, each, nil, 0)
	want := cued(TrackSent{TrackID: "list.1", Delivery: "unavailable", Reason: "not-yet"})
	if started.Delivery != "hls" || !reflect.DeepEqual(started.Subtitles, want) {
		t.Errorf("delivery=%q subtitles=%+v, want hls and %+v", started.Delivery, started.Subtitles, want)
	}
	if plan := planOf(each, started); !reflect.DeepEqual(plan.Bitmap, cueStreams) {
		t.Errorf("plan.Bitmap = %v, want %v", plan.Bitmap, cueStreams)
	}
	expl := explanationOf(t.Context(), request, []candidate{each}, &each, started, "")
	if expl.Delivery == nil || expl.Delivery.Subtitle != "bitmap-cues" {
		t.Errorf("explain delivery.Subtitle = %+v, want bitmap-cues over hls", expl.Delivery)
	}
}

// A picture subtitle whose format is listed in device.file.subtitlesByContainer but whose
// track id is named in cannotPlay still falls back to bitmap-cues on file
// delivery while unaffected tracks stay in-file.
func TestPictureSubtitleInFileSubtitlesNamedInCannotPlayFallsBackToBitmapCues(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "list.3", pictures...)
	trackID := "list.3"
	request.Device.CannotPlay = []CannotPlay{{VersionID: version.ID, TrackID: &trackID}}
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != "" {
		t.Fatalf("unexpected refusal %q", each.refusal)
	}
	started := answer(request, each, nil, 0)
	wantSubs := []TrackSent{
		{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)},
		{TrackID: "list.2", Delivery: "in-file", FileOrder: media.Ptr(1)},
		{TrackID: "list.3", Delivery: "bitmap-cues"},
		{TrackID: "list.4", Delivery: "in-file", FileOrder: media.Ptr(3)},
	}
	if !reflect.DeepEqual(started.Subtitles, wantSubs) {
		t.Errorf("subtitles = %+v, want %+v", started.Subtitles, wantSubs)
	}
	if plan := planOf(each, started); !reflect.DeepEqual(plan.Bitmap, map[string]int{"list.3": 4}) {
		t.Errorf("plan.Bitmap = %v, want map[list.3:4]", plan.Bitmap)
	}
	expl := explanationOf(t.Context(), request, []candidate{each}, &each, started, "")
	if expl.Delivery == nil || expl.Delivery.Subtitle != "bitmap-cues" {
		t.Errorf("explain delivery.Subtitle = %+v, want bitmap-cues when cannotPlay forces fallback", expl.Delivery)
	}
}

// device.file.subtitlesByContainer decides in-file support per container using
// device.file.containers vocabulary (mkv covers webm, mp4 covers mov; an exact
// key wins when both are present) and applies to both text (falling back to WebVTT)
// and picture (falling back to bitmap-cues) subtitles.
func TestSubtitlesByContainerOnFileDelivery(t *testing.T) {
	byContainer := map[string][]string{
		"mkv": {"subrip", "hdmv_pgs_subtitle"},
		"mp4": {"hdmv_pgs_subtitle"},
		"ts":  {"dvb_subtitle"},
	}
	for _, tc := range []struct {
		name         string
		container    string
		pick         string
		perContainer map[string][]string
		wantPick     string
		wantOrder    *int
		wantWebVTT   bool
		wantInPlan   bool
		wantExplain  string
	}{
		{"mkv picture stays in-file", "mkv", "list.3", byContainer, "in-file", media.Ptr(2), false, false, ""},
		{"ts picture falls back to bitmap-cues", "ts", "list.3", byContainer, "bitmap-cues", nil, false, true, "bitmap-cues"},
		{"webm inherits mkv picture support", "webm", "list.3", byContainer, "in-file", media.Ptr(2), false, false, ""},
		{"webm exact empty key overrides mkv", "webm", "list.3", map[string][]string{"mkv": {"hdmv_pgs_subtitle"}, "webm": {}}, "bitmap-cues", nil, false, true, "bitmap-cues"},
		{"mov inherits mp4 picture support", "mov", "list.3", byContainer, "in-file", media.Ptr(2), false, false, ""},
		{"mov exact empty key overrides mp4", "mov", "list.3", map[string][]string{"mp4": {"hdmv_pgs_subtitle"}, "mov": {}}, "bitmap-cues", nil, false, true, "bitmap-cues"},
		{"ts text falls back to webvtt", "ts", "list.1", byContainer, "webvtt", nil, true, false, "webvtt"},
		{"mkv text stays in-file", "mkv", "list.1", byContainer, "in-file", media.Ptr(0), false, false, ""},
		{"empty map declares no embedded subtitles", "mkv", "list.3", map[string][]string{}, "bitmap-cues", nil, false, true, "bitmap-cues"},
		{"nil map declares no embedded subtitles", "ts", "list.3", nil, "bitmap-cues", nil, false, true, "bitmap-cues"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, version, copy := drawing(cuesAndText, tc.pick)
			copy.Container = tc.container
			request.Device.File.Containers = []string{"mkv", "webm", "mp4", "mov", "ts"}
			request.Device.File.SubtitlesByContainer = tc.perContainer
			each := assess(request, version, []collection.Copy{copy})
			if each.refusal != "" {
				t.Fatalf("unexpected refusal %q", each.refusal)
			}
			if (each.webVTT != nil) != tc.wantWebVTT {
				t.Fatalf("webVTT = %v, wantWebVTT=%v", each.webVTT, tc.wantWebVTT)
			}
			started := answer(request, each, nil, 0)
			var got TrackSent
			for _, sub := range started.Subtitles {
				if sub.TrackID == tc.pick {
					got = sub
				}
			}
			if got.Delivery != tc.wantPick || !reflect.DeepEqual(got.FileOrder, tc.wantOrder) {
				t.Errorf("track %s = %+v, want delivery=%q fileOrder=%v", tc.pick, got, tc.wantPick, tc.wantOrder)
			}
			plan := planOf(each, started)
			if _, inPlan := plan.Bitmap[tc.pick]; inPlan != tc.wantInPlan {
				t.Errorf("plan.Bitmap[%s] present=%v, want %v (bitmap=%v)", tc.pick, inPlan, tc.wantInPlan, plan.Bitmap)
			}
			expl := explanationOf(t.Context(), request, []candidate{each}, &each, started, "")
			if expl.Delivery == nil || expl.Delivery.Subtitle != tc.wantExplain {
				t.Errorf("explain delivery.Subtitle = %+v, want %q", expl.Delivery, tc.wantExplain)
			}
		})
	}
}

// Nothing picked is nothing selected: the picture subtitles are offered as
// cues, a text subtitle is never linked, and no track is chosen for the viewer.
func TestAnAppThatListedBitmapCuesIsOfferedPictureSubtitlesAndNothingIsSelected(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "")
	each := assess(request, version, []collection.Copy{copy})
	started := answer(request, each, nil, 0)
	text := TrackSent{TrackID: "list.1", Delivery: "unavailable", FileOrder: media.Ptr(0), Reason: "player-cannot-show"}
	if started.SelectedSubtitleTrackID != "" || !reflect.DeepEqual(started.Subtitles, cued(text)) {
		t.Errorf("the answer selects %q and lists %+v, want no track and %+v", started.SelectedSubtitleTrackID, started.Subtitles, cued(text))
	}
	if plan := planOf(each, started); plan.WebVTT != nil || !reflect.DeepEqual(plan.Bitmap, cueStreams) {
		t.Errorf("the plan has WebVTT %v and cues %v, want none and %v", plan.WebVTT, plan.Bitmap, cueStreams)
	}
}

// A text subtitle picked by such an app is delivered as it was, as WebVTT where
// the player can't show it, and the picture subtitles are offered beside it.
func TestATextSubtitlePickedByAnAppThatListedBitmapCuesIsDeliveredAsWebVTTWithCuesOffered(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "list.1")
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != "" || each.webVTT == nil || *each.webVTT != 2 {
		t.Fatalf("the pick is refused %q with WebVTT %v, want no refusal and the stream 2", each.refusal, each.webVTT)
	}
	started := answer(request, each, nil, 0)
	text := TrackSent{TrackID: "list.1", Delivery: "webvtt"}
	if started.SelectedSubtitleTrackID != "list.1" || !reflect.DeepEqual(started.Subtitles, cued(text)) {
		t.Errorf("the answer selects %q and lists %+v, want %q and %+v", started.SelectedSubtitleTrackID, started.Subtitles, "list.1", cued(text))
	}
	plan := planOf(each, started)
	if plan.Revision != bitmapPlanRevision || plan.WebVTT == nil || *plan.WebVTT != 2 || !reflect.DeepEqual(plan.Bitmap, cueStreams) {
		t.Errorf("the plan is of revision %d with WebVTT %v and cues %v, want revision %d, 2 and %v", plan.Revision, plan.WebVTT, plan.Bitmap, bitmapPlanRevision, cueStreams)
	}
}

// Only an app that lists bitmap-cues-png is given cues. One that lists nothing,
// lists text alone, or lists a format the server doesn't know is answered as it
// was: a picture subtitle is in the file for a player that shows it, and refused
// for one that doesn't.
func TestAnAppThatDidNotListBitmapCuesIsAnsweredAsItWas(t *testing.T) {
	for _, test := range []struct {
		name   string
		listed LinkedSubtitles
	}{
		{"nothing", LinkedSubtitles{}},
		{"text alone", LinkedSubtitles{ExternalText: []string{"webvtt"}}},
		{"a picture format the server does not know", LinkedSubtitles{ExternalBitmap: []string{"bitmap-cues-webp"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := drawing(test.listed, "list.3", textOnly...)
			if each := assess(request, version, []collection.Copy{copy}); each.refusal != TrackUnavailable || each.bitmap != nil {
				t.Errorf("a picture subtitle is refused %q with cues %v, want %q and none", each.refusal, each.bitmap, TrackUnavailable)
			}
			request, version, copy = drawing(test.listed, "", pictures...)
			each := assess(request, version, []collection.Copy{copy})
			started := answer(request, each, nil, 0)
			if !reflect.DeepEqual(started.Subtitles, picturesShown) {
				t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, picturesShown)
			}
			if plan := planOf(each, started); plan.Revision != avPlanRevision || plan.Bitmap != nil {
				t.Errorf("the plan is of revision %d with cues %v, want revision %d with none", plan.Revision, plan.Bitmap, avPlanRevision)
			}
		})
	}
}

// A format the app does not list is never delivered to it: one that lists
// bitmap cues alone is not sent WebVTT, which a text subtitle its player can't
// show needs, and is refused that pick as a player of no WebVTT would be.
func TestAnAppThatListedBitmapCuesAloneIsNeverSentWebVTT(t *testing.T) {
	cuesOnly := LinkedSubtitles{ExternalBitmap: []string{bitmapCuesPNG}}
	request, version, copy := drawing(cuesOnly, "list.1", pictures...)
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != "" || each.webVTT != nil {
		t.Fatalf("a text subtitle the player shows is refused %q with WebVTT %v, want it played in the file", each.refusal, each.webVTT)
	}
	if each.copyCarries(request.Device, &conversion{}) {
		t.Error("a copy of the picture carries the text subtitle, which only WebVTT could send over HLS")
	}
	each.conversion = &conversion{soundID: "list.0"}
	each.offerWebVTT()
	if each.refusal != TrackUnavailable || each.webVTT != nil {
		t.Errorf("a text subtitle over HLS is refused %q with WebVTT %v, want %q and none", each.refusal, each.webVTT, TrackUnavailable)
	}

	request, version, copy = drawing(cuesOnly, "list.1")
	if each := assess(request, version, []collection.Copy{copy}); each.refusal != TrackUnavailable || each.webVTT != nil {
		t.Errorf("a text subtitle the player can't show is refused %q with WebVTT %v, want %q and none", each.refusal, each.webVTT, TrackUnavailable)
	}
	request, version, copy = drawing(cuesOnly, "list.2")
	if each := assess(request, version, []collection.Copy{copy}); each.refusal != "" || each.bitmap["list.2"] != 3 {
		t.Errorf("a picture subtitle is refused %q with cues %v, want cues", each.refusal, each.bitmap)
	}
}

// Over HLS, with the picture copied or not, the picked picture subtitle is cues
// beside the stream, not a WebVTT track: no worker is needed to start the film,
// the file's own start is what the cues count from, and a text subtitle is not
// in the stream.
func TestAPictureSubtitleIsDeliveredAsBitmapCuesOverHLS(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "list.3")
	copy.StartMs = 1_500
	each := assess(request, version, []collection.Copy{copy})
	// What a conversion does to a candidate that plays as it is: the delivery is
	// offered again.
	each.shown, each.webVTT = "", nil
	each.conversion = &conversion{streamStartMs: 1_542, sound: SoundSent{Sent: "as-it-is", Codec: "aac", Channels: 2}, soundID: "list.0", why: []string{}}
	each.offerWebVTT()
	if each.refusal != "" || each.webVTT != nil {
		t.Fatalf("the pick is refused %q with WebVTT %v, want cues with no worker", each.refusal, each.webVTT)
	}
	started := answer(request, each, nil, 1_500)
	want := cued(TrackSent{TrackID: "list.1", Delivery: "unavailable", Reason: "not-yet"})
	if started.Delivery != "hls" || started.SelectedSubtitleTrackID != "list.3" || started.FileStartMs != 1_500 || started.StreamStartMs == nil || *started.StreamStartMs != 1_542 {
		t.Errorf("the answer delivers %q, selects %q and times the file from %d with the stream from %v, want HLS, %q, 1500 and 1542",
			started.Delivery, started.SelectedSubtitleTrackID, started.FileStartMs, started.StreamStartMs, "list.3")
	}
	if !reflect.DeepEqual(started.Subtitles, want) {
		t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, want)
	}
	plan := planOf(each, started)
	if plan.Revision != bitmapPlanRevision || plan.CopyID != "copy" || plan.WebVTT != nil || !reflect.DeepEqual(plan.Bitmap, cueStreams) {
		t.Errorf("the plan is of revision %d for copy %q with WebVTT %v and cues %v, want revision %d for copy, no WebVTT and %v",
			plan.Revision, plan.CopyID, plan.WebVTT, plan.Bitmap, bitmapPlanRevision, cueStreams)
	}
}

// Under a viewer's data cap, or with a sound to convert, a copy of the picture
// carries a picked picture subtitle as cues, so the subtitle alone is no reason
// to send the file or to re-encode the picture. An unreadable picture subtitle
// is not cues, so is carried no better than before.
func TestACopyOfThePictureCarriesAPickedPictureSubtitleAsBitmapCues(t *testing.T) {
	for _, test := range []struct {
		name       string
		listed     LinkedSubtitles
		pick       string
		unreadable int // The place in the reading of the stream that could not be read, or 0.
		want       bool
	}{
		{"a picture subtitle, cues listed", cuesAndText, "list.2", 0, true},
		{"a picture subtitle, cues not listed", LinkedSubtitles{}, "list.2", 0, false},
		{"a picture subtitle that can't be read, cues listed", cuesAndText, "list.2", 2, false},
		{"a text subtitle, cues listed", cuesAndText, "list.1", 0, true},
		{"no subtitle, cues listed", cuesAndText, "", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := drawing(test.listed, test.pick, textOnly...)
			if test.unreadable > 0 {
				copy.Reading.Tracks[test.unreadable].Unreadable = true
			}
			each := assess(request, version, []collection.Copy{copy})
			if got := each.copyCarries(request.Device, &conversion{}); got != test.want {
				t.Errorf("a copy of the picture carries the pick %q: %v, want %v", test.pick, got, test.want)
			}
		})
	}
}

// Only a picture subtitle of the film's own file that was read is cues: one that
// could not be read, or one in a file beside the film, is answered as it was.
func TestOnlyAReadablePictureSubtitleOfTheFilmsOwnFileIsDeliveredAsCues(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "")
	copy.Reading.Tracks[2].Unreadable = true // list.2
	version.Tracks = append(version.Tracks, collection.Track{ID: "pair.0", Kind: "subtitle", Codec: pictureCodec, Image: true, Beside: true, Language: "eng"})
	each := assess(request, version, []collection.Copy{copy})
	started := answer(request, each, nil, 0)
	want := []TrackSent{
		{TrackID: "list.1", Delivery: "unavailable", FileOrder: media.Ptr(0), Reason: "player-cannot-show"},
		{TrackID: "list.2", Delivery: "unavailable", FileOrder: media.Ptr(1), Reason: "player-cannot-show"},
		{TrackID: "list.3", Delivery: "bitmap-cues"},
		{TrackID: "list.4", Delivery: "bitmap-cues"},
		{TrackID: "pair.0", Delivery: "unavailable", Reason: "not-yet"},
	}
	if !reflect.DeepEqual(started.Subtitles, want) {
		t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, want)
	}
	if want := map[string]int{"list.3": 4, "list.4": 5}; !reflect.DeepEqual(each.bitmap, want) {
		t.Errorf("the cues are %v, want %v", each.bitmap, want)
	}
	picked := "list.2"
	request.SubtitleTrackID = &picked
	if each := assess(request, version, []collection.Copy{copy}); each.refusal != TrackUnavailable {
		t.Errorf("the unreadable picture subtitle is refused %q, want %q", each.refusal, TrackUnavailable)
	}
}

// A plan of cues is of a revision older builds wait on, with whatever the film's
// picture is converted to, and no plan of any other kind is: the plans already
// stored read as they did, without a field for what they hold none of.
func TestAPlanOfBitmapCuesIsOfARevisionOlderBuildsWaitOn(t *testing.T) {
	version, found := ranged(spec.PQ, false, nil)
	found.ID = "found"
	number := 3
	cues := candidate{version: version, copy: found, bitmap: map[string]int{"list.2": number}}
	hdr4K := spec.Spec{SourceHeight: 2160, AudioBitrate: 192_000}.FramedHDR(3840, 2160, 13, "hevc", "av1", spec.PQ)
	reencoded := cues
	reencoded.conversion = &conversion{made: hdr4K, reencoded: true}
	copied := cues
	copied.conversion = &conversion{}
	text := candidate{version: version, copy: found, webVTT: &number}

	for _, test := range []struct {
		name    string
		each    candidate
		started Started
		want    int
		hasCues bool
	}{
		{"of cues beside the file", cues, Started{Delivery: "file", Subtitles: []TrackSent{{TrackID: "list.2", Delivery: "bitmap-cues"}}}, bitmapPlanRevision, true},
		{"of cues, with a picture copied", copied, Started{Delivery: "hls", Subtitles: []TrackSent{{TrackID: "list.2", Delivery: "bitmap-cues"}}}, bitmapPlanRevision, true},
		{"of cues, with a picture re-encoded in HDR above 1080p", reencoded, Started{Delivery: "hls", Subtitles: []TrackSent{{TrackID: "list.2", Delivery: "bitmap-cues"}}}, bitmapPlanRevision, true},
		{"of a text track in the file", text, Started{Delivery: "file"}, webVTTPlanRevision, false},
		{"of no track", candidate{version: version, copy: found}, Started{Delivery: "file"}, avPlanRevision, false},
	} {
		plan := planOf(test.each, test.started)
		if plan.Revision != test.want || (plan.Bitmap != nil) != test.hasCues || (test.hasCues && plan.CopyID != "found") {
			t.Errorf("the plan %s is of revision %d with cues %v of copy %q, want revision %d, cues %v", test.name, plan.Revision, plan.Bitmap, plan.CopyID, test.want, test.hasCues)
		}
		stored, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(stored, &fields); err != nil {
			t.Fatal(err)
		}
		if _, has := fields["bitmap"]; has != test.hasCues {
			t.Errorf("the stored plan %s has a bitmap field: %v, want %v", test.name, has, test.hasCues)
		}
	}
}

// A language the viewer prefers chooses a drawable picture subtitle wherever an
// explicit bitmap-cue pick works (including Direct Play on a text-only player
// that declares bitmap-cues-png), and never when the app did not declare
// bitmap-cue support and the player cannot show the picture subtitle in-file.
func TestALanguageHintChoosesADrawablePictureSubtitle(t *testing.T) {
	inFileText := TrackSent{TrackID: "list.1", Delivery: "in-file", FileOrder: media.Ptr(0)}
	for _, test := range []struct {
		name     string
		listed   LinkedSubtitles
		shown    []string
		selected string
		wantSubs []TrackSent
	}{
		{"cues declared, player of text subtitles", cuesAndText, textOnly, "list.3", cued(inFileText)},
		{"cues declared, player of picture subtitles", cuesAndText, pictures, "list.3", picturesShown},
		{"cues not declared, player of text subtitles", LinkedSubtitles{}, textOnly, "", []TrackSent{
			inFileText,
			{TrackID: "list.2", Delivery: "unavailable", FileOrder: media.Ptr(1), Reason: "player-cannot-show"},
			{TrackID: "list.3", Delivery: "unavailable", FileOrder: media.Ptr(2), Reason: "player-cannot-show"},
			{TrackID: "list.4", Delivery: "unavailable", FileOrder: media.Ptr(3), Reason: "player-cannot-show"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := drawing(test.listed, "", test.shown...)
			request.PreferredSubtitleLanguage = "spa"
			each := assess(request, version, []collection.Copy{copy})
			softPicks(request, &each)
			started := answer(request, each, nil, 0)
			if each.refusal != "" || each.webVTT != nil || started.SelectedSubtitleTrackID != test.selected {
				t.Errorf("the hint is refused %q with WebVTT %v and selects %q, want %q", each.refusal, each.webVTT, started.SelectedSubtitleTrackID, test.selected)
			}
			if !reflect.DeepEqual(started.Subtitles, test.wantSubs) {
				t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, test.wantSubs)
			}
		})
	}
}

// On both Direct Play and converted playback for an app that declares
// bitmap-cues-png, a text subtitle beats a picture subtitle of the same
// language and kind regardless of track order.
func TestBitmapCueHintPrefersTextOverPictureInBothOrders(t *testing.T) {
	for _, converted := range []bool{false, true} {
		for _, pictureFirst := range []bool{false, true} {
			name := "direct"
			if converted {
				name = "converted"
			}
			if pictureFirst {
				name += "_picture_first"
			} else {
				name += "_text_first"
			}
			t.Run(name, func(t *testing.T) {
				request, version, copy := drawing(cuesAndText, "", textOnly...)
				text := collection.Track{ID: "list.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}
				pic := collection.Track{ID: "list.2", Kind: "subtitle", Codec: pictureCodec, Image: true, Language: "eng"}
				rawText := media.Track{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true}
				rawPic := media.Track{Index: 3, Kind: "subtitle", Codec: pictureCodec, Image: true}
				if pictureFirst {
					text.ID, pic.ID = "list.2", "list.1"
					rawText.Index, rawPic.Index = 3, 2
					version.Tracks = []collection.Track{version.Tracks[0], pic, text}
					copy.Reading.Tracks = []media.Track{copy.Reading.Tracks[0], rawPic, rawText}
				} else {
					version.Tracks = []collection.Track{version.Tracks[0], text, pic}
					copy.Reading.Tracks = []media.Track{copy.Reading.Tracks[0], rawText, rawPic}
				}
				request.PreferredSubtitleLanguage = "eng"
				each := assess(request, version, []collection.Copy{copy})
				if converted {
					each.conversion = &conversion{reencoded: true}
				}
				softPicks(request, &each)
				started := answer(request, each, nil, 0)
				if started.SelectedSubtitleTrackID != text.ID {
					t.Errorf("picked %q, want text track %q over picture track %q", started.SelectedSubtitleTrackID, text.ID, pic.ID)
				}
			})
		}
	}
}

// Omitting device.subtitles means the player draws no external subtitles: an
// explicit text subtitle pick needing WebVTT is refused TrackUnavailable, and a
// language hint delivers no WebVTT link.
func TestOmittedDeviceSubtitlesDrawsNoWebVTT(t *testing.T) {
	t.Run("explicit text pick needing WebVTT is refused", func(t *testing.T) {
		request, version, copy := drawing(LinkedSubtitles{}, "list.1")
		request.Device.File.SubtitlesByContainer = nil
		each := assess(request, version, []collection.Copy{copy})
		if each.refusal != TrackUnavailable || each.webVTT != nil {
			t.Fatalf("refusal=%q webVTT=%v, want %q and nil webVTT when device.subtitles is omitted", each.refusal, each.webVTT, TrackUnavailable)
		}
	})
	t.Run("preferred subtitle hint delivers no WebVTT link", func(t *testing.T) {
		request, version, copy := drawing(LinkedSubtitles{}, "")
		request.Device.File.SubtitlesByContainer = nil
		request.PreferredSubtitleLanguage = "eng"
		version.Tracks[1].Language = "eng"
		each := assess(request, version, []collection.Copy{copy})
		softPicks(request, &each)
		if each.webVTT != nil || each.picks.subtitle.ID != "" {
			t.Fatalf("hint selected subtitle %q with webVTT %v when device.subtitles is omitted, want none", each.picks.subtitle.ID, each.webVTT)
		}
		started := answer(request, each, nil, 0)
		for _, sub := range started.Subtitles {
			if sub.Delivery == "webvtt" {
				t.Errorf("unexpected external subtitle delivery %+v when device.subtitles is omitted", sub)
			}
		}
	})
}
