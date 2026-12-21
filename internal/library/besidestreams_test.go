package library

import (
	"testing"

	"jellyscale/internal/media"
)

// What a pick of a track beside a film binds to is a text subtitle, under the
// number the engine knows it by, and only one that may be used now. A sound file
// and a picture subtitle are listed but not delivered, so they bind to nothing.
func TestAPickOfATrackBesideTheFilmBindsOnlyToAUsableTextSubtitle(t *testing.T) {
	text := media.Track{Index: 0, Kind: "subtitle", Codec: "subrip", Text: true, Beside: true, Language: "eng"}
	picture := media.Track{Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Beside: true}
	files := Besides{
		{Usable: true, TrackList: "sound", Numbers: []int{2_000}, Reading: &media.Reading{Tracks: []media.Track{{Kind: "audio", Beside: true}}}},
		{Usable: true, TrackList: "pair", Numbers: []int{2_001, 2_002}, Reading: &media.Reading{Tracks: []media.Track{picture, picture}}},
		{Usable: true, TrackList: "text", Numbers: []int{2_003}, Reading: &media.Reading{Tracks: []media.Track{text}}},
		{Usable: true, TrackList: "hidden", Numbers: []int{2_004}, Reading: &media.Reading{Tracks: []media.Track{{Kind: "subtitle", Text: true, Beside: true, Unreadable: true}}}},
		{Usable: false, TrackList: "unchecked", Numbers: []int{2_005}, Reading: &media.Reading{Tracks: []media.Track{text}}},
		{Usable: true, TrackList: "unread", Numbers: []int{2_006}},
		{Usable: true, TrackList: "unnumbered", Reading: &media.Reading{Tracks: []media.Track{text}}},
	}
	for _, test := range []struct {
		id     string
		number int // 0 when the pick binds to nothing.
	}{
		{"text.0", 2_003}, {"hidden.0", 2_004},
		{"text.1", 0}, {"text.-1", 0}, {"text.x", 0}, {"text", 0}, {"", 0}, {".0", 0}, {"other.0", 0},
		{"sound.0", 0}, {"pair.0", 0}, {"pair.1", 0},
		{"unchecked.0", 0}, {"unread.0", 0}, {"unnumbered.0", 0},
	} {
		track, found := files.TextTrack(test.id)
		if found != (test.number != 0) || track.Index != test.number {
			t.Errorf("%q binds to %+v, %v; want the track numbered %d", test.id, track, found, test.number)
		}
	}
	if track, _ := files.TextTrack("hidden.0"); !track.Unreadable {
		t.Error("a subtitle file that can't be read is not marked so, and would be delivered")
	}
}
