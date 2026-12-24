package collection

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/media"
)

func TestReadVersionDerivesSDHFromSubtitleTitleAndNameFlag(t *testing.T) {
	cases := []struct {
		name  string
		track media.Track
		want  bool
	}{
		{"plain subtitle", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English"}, false},
		{"bare SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "SDH"}, true},
		{"parenthesized SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)"}, true},
		{"bracketed SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English [SDH]"}, true},
		{"hyphenated SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English - SDH"}, true},
		{"leading SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "SDH English"}, true},
		{"lowercase underscore SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "english_sdh"}, true},
		{"name-derived flag without title", media.Track{Kind: "subtitle", Codec: "mov_text", Text: true, Language: "eng", HearingImpairedFromTitle: true}, true},
		{"negated non-SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (non-SDH)"}, false},
		{"negated no SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "no SDH"}, false},
		{"negated without SDH", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "without SDH"}, false},
		{"substring false positive", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "asdh"}, false},
		{"flagged non-SDH title", media.Track{Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English", HearingImpaired: true}, true},
		{"audio track titled SDH", media.Track{Kind: "audio", Codec: "aac", Language: "eng", Title: "SDH"}, false},
	}

	tracks := make([]media.Track, len(cases))
	for i, tc := range cases {
		tracks[i] = tc.track
	}
	raw, err := json.Marshal(media.Reading{Tracks: tracks})
	if err != nil {
		t.Fatal(err)
	}
	version := readVersion("version", "list", nil, raw, nil)
	if len(version.Tracks) != len(cases) {
		t.Fatalf("got %d tracks, want %d", len(version.Tracks), len(cases))
	}
	for i, tc := range cases {
		if got := version.Tracks[i].HearingImpaired; got != tc.want {
			t.Errorf("%s (%q): HearingImpaired = %v, want %v", tc.name, tc.track.Title, got, tc.want)
		}
	}
}

func TestSameTrackListIgnoresHearingImpairedFromTitle(t *testing.T) {
	before := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "mov_text", Text: true, Language: "eng", Title: "", HearingImpaired: false, HearingImpairedFromTitle: false},
	}}
	after := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "mov_text", Text: true, Language: "eng", Title: "", HearingImpaired: false, HearingImpairedFromTitle: true},
	}}
	if !sameTrackList(before, after) {
		t.Errorf("sameTrackList returned false when only HearingImpairedFromTitle changed")
	}

	containerFlagChanged := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "mov_text", Text: true, Language: "eng", Title: "", HearingImpaired: true, HearingImpairedFromTitle: true},
	}}
	if sameTrackList(before, containerFlagChanged) {
		t.Errorf("sameTrackList returned true when the container HearingImpaired disposition flag changed")
	}

	titleChanged := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)", HearingImpaired: false},
	}}
	plain := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English", HearingImpaired: false},
	}}
	if sameTrackList(plain, titleChanged) {
		t.Errorf("sameTrackList returned true when track title changed from plain to SDH")
	}
}
