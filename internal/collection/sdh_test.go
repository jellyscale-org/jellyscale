package collection

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/media"
)

func TestReadVersionDerivesSDHFromSubtitleTitle(t *testing.T) {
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

func TestSameTrackListNormalizesSDHTitle(t *testing.T) {
	before := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)", HearingImpaired: false},
	}}
	after := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English (SDH)", HearingImpaired: true},
	}}
	if !sameTrackList(before, after) {
		t.Errorf("sameTrackList returned false when only the SDH title's stored HearingImpaired flag was filled in")
	}

	titleChanged := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English", HearingImpaired: false},
	}}
	if sameTrackList(titleChanged, after) {
		t.Errorf("sameTrackList returned true when track title changed from plain to SDH")
	}

	nonSDHFlagChanged := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng", Title: "English", HearingImpaired: true},
	}}
	if sameTrackList(titleChanged, nonSDHFlagChanged) {
		t.Errorf("sameTrackList returned true when a non-SDH subtitle's HearingImpaired flag changed")
	}

	audioBefore := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "audio", Codec: "aac", Language: "eng", Title: "SDH", HearingImpaired: false},
	}}
	audioAfter := media.Reading{Tracks: []media.Track{
		{Index: 1, Kind: "audio", Codec: "aac", Language: "eng", Title: "SDH", HearingImpaired: true},
	}}
	if sameTrackList(audioBefore, audioAfter) {
		t.Errorf("sameTrackList returned true when an audio track's HearingImpaired flag changed")
	}
}
