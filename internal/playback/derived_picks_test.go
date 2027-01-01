package playback

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/spec"
)

// derivedEntry is how an answer lists the text track read from a picture
// subtitle that the Play picked: as WebVTT, with no place in the file and no
// reason.
func derivedEntry(id string) TrackSent { return TrackSent{TrackID: id, Delivery: "webvtt"} }

// asked is the film of pictureFixture, with the subtitle track a Play picks.
func asked(pick string, shown ...string) (Request, collection.Version, collection.Copy) {
	request, version, copy := pictureFixture(shown...)
	request.SubtitleTrackID = &pick
	return request, version, copy
}

// The text track read from a picture subtitle is picked like any track. Whatever
// the player shows and says it can play, it is delivered as WebVTT from the
// stream of the picture subtitle, the film is played as it is, and the tracks
// of the film are listed as they are without the pick, the derived one after
// them.
func TestAPickedTextTrackReadFromAPictureSubtitleIsDeliveredAsWebVTTWhateverThePlayerShows(t *testing.T) {
	for _, test := range []struct {
		name   string
		shown  []string
		pick   string
		stream int // Of the picture subtitle the text is read from: not its place in the list, and not the pick's.
		listed []TrackSent
	}{
		{"a player of text subtitles", textOnly, "list.2.ocr", 3, picturesNotShown},
		{"a player of picture subtitles", pictures, "list.2.ocr", 3, picturesShown},
		{"a player that lists WebVTT", append(slices.Clone(textOnly), "webvtt"), "list.2.ocr", 3, picturesNotShown},
		{"a player that lists WebVTT and picture subtitles", append(slices.Clone(pictures), "webvtt"), "list.2.ocr", 3, picturesShown},
		{"a forced picture subtitle", textOnly, "list.3.ocr", 4, picturesNotShown},
		{"a picture subtitle for the hearing impaired", textOnly, "list.4.ocr", 5, picturesNotShown},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := asked(test.pick, test.shown...)
			each := assess(request, version, []collection.Copy{copy})
			if each.refusal != "" || each.webVTT == nil || *each.webVTT != test.stream {
				t.Fatalf("the pick is refused %q with WebVTT %v, want no refusal and the stream %d", each.refusal, each.webVTT, test.stream)
			}
			started := answer(request, each, nil, 0)
			if started.Delivery != "file" || started.SelectedSubtitleTrackID != test.pick {
				t.Errorf("the answer delivers %q and selects %q, want the file as it is and %q", started.Delivery, started.SelectedSubtitleTrackID, test.pick)
			}
			if want := append(slices.Clone(test.listed), derivedEntry(test.pick)); !reflect.DeepEqual(started.Subtitles, want) {
				t.Errorf("the answer's subtitles are %+v, want %+v", started.Subtitles, want)
			}
			plan := planOf(each, started)
			if plan.Revision != derivedPlanRevision || !plan.Derived || plan.CopyID != "copy" || plan.WebVTT == nil || *plan.WebVTT != test.stream {
				t.Errorf("the plan is of revision %d, derived %v, with WebVTT %v of copy %q, want revision %d, derived, with %d of copy",
					plan.Revision, plan.Derived, plan.WebVTT, plan.CopyID, derivedPlanRevision, test.stream)
			}
		})
	}
}

// The film, if converted, is sent over HLS with the same WebVTT and the same
// listing: a viewer who starts in the middle of it is sent the plan of the one
// who starts at the beginning, and the file's start the text is timed from.
func TestAPickedTextTrackReadFromAPictureSubtitleIsDeliveredAsWebVTTOverHLSAndFromTheMiddleOfTheFilm(t *testing.T) {
	const pick = "list.3.ocr"
	request, version, copy := asked(pick, textOnly...)
	copy.StartMs = 1_500
	each := assess(request, version, []collection.Copy{copy})
	// What a conversion does to a candidate that plays as it is: the delivery is
	// offered again, from the same stream.
	each.shown, each.webVTT = "", nil
	each.conversion = &conversion{sound: SoundSent{Sent: "as-it-is", Codec: "aac", Channels: 2}, soundID: "list.0", why: []string{}}
	each.offerWebVTT()
	if each.refusal != "" || each.webVTT == nil || *each.webVTT != 4 {
		t.Fatalf("the pick is refused %q with WebVTT %v, want no refusal and the stream 4", each.refusal, each.webVTT)
	}

	want := []TrackSent{
		{TrackID: "list.1", Delivery: "unavailable", Reason: "not-yet"},
		{TrackID: "list.2", Delivery: "unavailable", Reason: "player-cannot-show"},
		{TrackID: "list.3", Delivery: "unavailable", Reason: "player-cannot-show"},
		{TrackID: "list.4", Delivery: "unavailable", Reason: "player-cannot-show"},
		derivedEntry(pick),
	}
	var plans []Plan
	for _, start := range []int64{1_500, 5_400_000} {
		started := answer(request, each, nil, start)
		if started.Delivery != "hls" || started.SelectedSubtitleTrackID != pick || started.FileStartMs != 1_500 || started.StartMs != start {
			t.Errorf("the answer from %d delivers %q, selects %q and times the file from %d, want HLS, %q and 1500", start, started.Delivery, started.SelectedSubtitleTrackID, started.FileStartMs, pick)
		}
		if !reflect.DeepEqual(started.Subtitles, want) {
			t.Errorf("the answer's subtitles from %d are %+v, want %+v", start, started.Subtitles, want)
		}
		plans = append(plans, planOf(each, started))
	}
	for _, plan := range plans {
		if plan.Revision != derivedPlanRevision || !plan.Derived || plan.CopyID != "copy" || plan.WebVTT == nil || *plan.WebVTT != 4 {
			t.Errorf("the plan at %d is of revision %d, derived %v, with WebVTT %v of copy %q, want revision %d, derived, with 4 of copy",
				plan.StartMs, plan.Revision, plan.Derived, plan.WebVTT, plan.CopyID, derivedPlanRevision)
		}
	}
}

// A plan of a text track read from a picture subtitle is of a revision older
// builds wait on, with whatever the film's picture is converted to, and no plan
// of any other track is: the plans already stored read as they did.
func TestAPlanOfATextTrackReadFromAPictureSubtitleIsOfARevisionOlderBuildsWaitOn(t *testing.T) {
	version, found := ranged(spec.PQ, false, nil)
	number := 3
	inFile := candidate{version: version, copy: found, webVTT: &number}
	derived := inFile
	derived.picks.subtitle = collection.Track{ID: "list.2.ocr", Kind: "subtitle", Codec: "webvtt", Text: true, Derived: true, DerivedFrom: "list.2"}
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
		derived bool
	}{
		{"of a text track in the file", inFile, Started{Delivery: "file"}, 3, false},
		{"of a text file beside the film", beside, Started{Delivery: "file"}, 7, false},
		{"of a text track in the file, with a picture re-encoded in HDR above 1080p", reencoded(inFile, hdr4K), Started{Delivery: "hls"}, 5, false},
		{"of a text track read from a picture subtitle", derived, Started{Delivery: "file"}, 8, true},
		{"of one, with a picture copied", func() candidate { each := derived; each.conversion = &conversion{}; return each }(), Started{Delivery: "hls"}, 8, true},
		{"of one, with a picture re-encoded in HDR to 1080p", reencoded(derived, hdr1080), Started{Delivery: "hls"}, 8, true},
		{"of one, with a picture re-encoded in HDR above 1080p", reencoded(derived, hdr4K), Started{Delivery: "hls"}, 8, true},
		{"of one, with a picture prepared in HDR", reencoded(derived, preparedHDR4K), Started{Delivery: "hls"}, 8, true},
	} {
		plan := planOf(test.each, test.started)
		if plan.Revision != test.want || plan.Derived != test.derived || plan.WebVTT == nil || *plan.WebVTT != number {
			t.Errorf("the plan %s is of revision %d, derived %v, with WebVTT %v, want revision %d, derived %v, with %d",
				test.name, plan.Revision, plan.Derived, plan.WebVTT, test.want, test.derived, number)
		}
		// A plan of any other track is stored as it was: no field says what it is not.
		stored, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(stored, &fields); err != nil {
			t.Fatal(err)
		}
		if _, has := fields["derived"]; has != test.derived {
			t.Errorf("the stored plan %s has a derived field: %v, want %v", test.name, has, test.derived)
		}
	}
}

// An id that names no text track read from a picture subtitle of the version is
// found by no one: not a text subtitle's, a sound's, a place in no list, another
// list's, a picture subtitle that no text is read from (one of a language with
// no data pack, of none, of another kind, or beside the film), nor an id in any
// other form. Nothing is played in its place.
func TestAnIdThatNamesNoTextTrackReadFromAPictureSubtitleIsNotFound(t *testing.T) {
	for _, test := range []struct {
		name string
		pick string
		// A sound is picked by its own request field.
		audio bool
	}{
		{name: "a text subtitle", pick: "list.1.ocr"},
		{name: "a sound", pick: "list.0.ocr"},
		{name: "a place in no list", pick: "list.9.ocr"},
		{name: "a list of another film", pick: "other.2.ocr"},
		{name: "a picture subtitle of a language with no data pack", pick: "list.5.ocr"},
		{name: "a picture subtitle of no language", pick: "list.6.ocr"},
		{name: "a picture subtitle of another kind", pick: "list.7.ocr"},
		{name: "a picture subtitle beside the film", pick: "pair.0.ocr"},
		{name: "a derived track of a derived track", pick: "list.2.ocr.ocr"},
		{name: "a place written another way", pick: "list.02.ocr"},
		{name: "a suffix in capitals", pick: "list.2.OCR"},
		{name: "a suffix alone", pick: ".ocr"},
		{name: "a derived track as a sound", pick: "list.2.ocr", audio: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := pictureFixture(textOnly...)
			version.Tracks = append(version.Tracks,
				collection.Track{ID: "list.5", Kind: "subtitle", Codec: pictureCodec, Image: true, Language: "jpn"},
				collection.Track{ID: "list.6", Kind: "subtitle", Codec: pictureCodec, Image: true},
				collection.Track{ID: "list.7", Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Language: "eng"},
				collection.Track{ID: "pair.0", Kind: "subtitle", Codec: pictureCodec, Image: true, Beside: true, Language: "eng"})
			if test.audio {
				request.AudioTrackID = &test.pick
			} else {
				request.SubtitleTrackID = &test.pick
			}
			if each := assess(request, version, []collection.Copy{copy}); each.refusal != TrackNotFound || each.webVTT != nil {
				t.Errorf("the pick of %q is %q with WebVTT %v, want %q and none", test.pick, each.refusal, each.webVTT, TrackNotFound)
			}
		})
	}
}

// The text track of a picture subtitle is of the version that has the picture
// subtitle: another version's, whatever its place in its list, is not found.
func TestATextTrackReadFromAPictureSubtitleOfAnotherVersionIsNotFound(t *testing.T) {
	request, version, copy := asked("another.2.ocr", textOnly...)
	another, anotherCopy := version, copy
	another.ID, anotherCopy.ID, anotherCopy.VersionID, anotherCopy.TrackList = "another version", "another copy", "another version", "another"
	another.Tracks = slices.Clone(version.Tracks)
	for at := range another.Tracks {
		another.Tracks[at].ID = "another" + another.Tracks[at].ID[len("list"):]
	}
	request.Versions = []collection.Version{version, another}
	copies := []collection.Copy{copy, anotherCopy}

	if each := assess(request, version, copies); each.refusal != TrackNotFound || each.webVTT != nil {
		t.Errorf("the pick of another version's is %q with WebVTT %v in the version, want %q and none", each.refusal, each.webVTT, TrackNotFound)
	}
	if each := assess(request, another, copies); each.refusal != "" || each.webVTT == nil || *each.webVTT != 3 {
		t.Errorf("the pick is %q with WebVTT %v in its own version, want no refusal and the stream 3", each.refusal, each.webVTT)
	}
}

// A picture subtitle that could not be read when the film was read has no text
// to read from it: the pick is refused and no other track is played in its place,
// while the picture subtitle picked as itself is played as it was.
func TestAPickedTextTrackReadFromAnUnreadablePictureSubtitleIsRefusedAndTheSubtitleItselfIsPlayedAsItWas(t *testing.T) {
	request, version, copy := asked("list.2.ocr", pictures...)
	copy.Reading.Tracks[2].Unreadable = true
	each := assess(request, version, []collection.Copy{copy})
	if each.refusal != TrackUnavailable || each.webVTT != nil || each.picks.subtitle.ID != "list.2.ocr" {
		t.Errorf("the pick is refused %q with WebVTT %v and the track %q, want %q, none and the pick", each.refusal, each.webVTT, each.picks.subtitle.ID, TrackUnavailable)
	}

	itself := "list.2"
	request.SubtitleTrackID = &itself
	each = assess(request, version, []collection.Copy{copy})
	if each.refusal != "" || each.webVTT != nil {
		t.Fatalf("the picture subtitle is refused %q with WebVTT %v, want it played in the file", each.refusal, each.webVTT)
	}
	if started := answer(request, each, nil, 0); started.SelectedSubtitleTrackID != itself || !reflect.DeepEqual(started.Subtitles, picturesShown) {
		t.Errorf("the answer selects %q and lists %+v, want %q and %+v", started.SelectedSubtitleTrackID, started.Subtitles, itself, picturesShown)
	}
}

// Under a viewer's data cap, a copy of the film's picture is no loss to a viewer
// who picked a text track read from a picture subtitle, which is sent as WebVTT
// beside either delivery, as it is to one who picked the picture subtitle
// itself, which only the file has.
func TestACopyOfThePictureCarriesAPickedTextTrackReadFromAPictureSubtitle(t *testing.T) {
	for _, test := range []struct {
		name       string
		pick       string
		unreadable int // The place in the reading of the stream that could not be read, or 0.
		want       bool
	}{
		{"no subtitle", "", 0, true},
		{"a text subtitle", "list.1", 0, true},
		{"a text subtitle that can't be read", "list.1", 1, false},
		{"a picture subtitle", "list.2", 0, false},
		{"a text track read from a picture subtitle", "list.2.ocr", 0, true},
		{"a text track read from a picture subtitle that can't be read", "list.2.ocr", 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, version, copy := pictureFixture(textOnly...)
			if test.pick != "" {
				request.SubtitleTrackID = &test.pick
			}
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
