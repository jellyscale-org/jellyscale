package playback

import (
	"maps"
	"testing"

	"jellyscale/internal/collection"
)

// An unavailable subtitle says what a new Play could do with it, however this
// one is delivered.
func TestAnUnavailableSubtitleSaysWhatANewPlayCouldDo(t *testing.T) {
	styled := textSubtitle("fra")
	styled.Codec = "ass"
	version, found := wishVersion("v", 1080, soundTrack("eng", true), textSubtitle("eng"), styled, pictureSubtitle("eng"))
	linked, unlinked := wishDevice(), wishDevice()
	unlinked.Subtitles.ExternalText = nil
	cases := []struct {
		name      string
		device    Device
		converted bool
		cannot    string
		want      map[string]string
	}{
		{name: "over HLS", device: linked, converted: true,
			want: map[string]string{"v.1": "not-yet", "v.2": "not-yet", "v.3": "player-cannot-show"}},
		{name: "over HLS with no WebVTT", device: unlinked, converted: true,
			want: map[string]string{"v.1": "not-yet", "v.2": "player-cannot-show", "v.3": "player-cannot-show"}},
		{name: "in the file", device: linked,
			want: map[string]string{"v.1": "", "v.2": "not-yet", "v.3": "player-cannot-show"}},
		{name: "named in cannotPlay", device: linked, converted: true, cannot: "v.2",
			want: map[string]string{"v.1": "not-yet", "v.2": "cannot-play", "v.3": "player-cannot-show"}},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			device := item.device
			if item.cannot != "" {
				device.CannotPlay = []CannotPlay{{VersionID: "v", TrackID: &item.cannot}}
			}
			chosen := candidate{version: version, copy: found}
			if item.converted {
				chosen.conversion = &conversion{soundID: "v.0"}
			}
			got := map[string]string{}
			for _, sent := range answer(Request{Device: device}, chosen, nil, 0).Subtitles {
				got[sent.TrackID] = sent.Reason
			}
			if !maps.Equal(got, item.want) {
				t.Errorf("reasons %v, want %v", got, item.want)
			}
		})
	}
}

// A file beside another copy of the version is one a new Play could still show,
// so a text one is not-yet on an answer that plays a copy without it.
func TestASubtitleFileBesideAnotherCopyIsNotYet(t *testing.T) {
	request, version, copy := besideFixture()
	chosen := assess(request, version, []collection.Copy{withoutFiles(copy), copy})

	for _, sent := range answer(request, chosen, nil, 0).Subtitles {
		if sent.TrackID == "text.0" && (sent.Delivery != "unavailable" || sent.Reason != "not-yet") {
			t.Errorf("the file beside the other copy is %q, %q, want unavailable, not-yet", sent.Delivery, sent.Reason)
		}
	}
}
