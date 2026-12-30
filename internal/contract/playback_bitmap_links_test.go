package contract

import (
	"reflect"
	"strings"
	"testing"

	"jellyscale/internal/playback"
)

// A Play writes each subtitle's link as the answer files give it: a manifest for
// a track delivered as bitmap cues, the selected WebVTT for the one picked, and
// none for any other.
func TestAPlayLinksATrackDeliveredAsBitmapCuesToItsManifest(t *testing.T) {
	for _, c := range subtitleCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			var want playAnswer
			readFixture(t, c.Answer, &want)
			_, afterPlaybacks, _ := strings.Cut(want.Link, "/playbacks/")
			secret, _, _ := strings.Cut(afterPlaybacks, "/")
			started := playback.Started{Secret: secret, SelectedSubtitleTrackID: want.SelectedSubtitleTrackID}
			for _, track := range want.Subtitles {
				sent := playback.TrackSent{TrackID: track.TrackID, Delivery: track.Delivery, FileOrder: track.FileOrder}
				if track.Reason != nil {
					sent.Reason = *track.Reason
				}
				started.Subtitles = append(started.Subtitles, sent)
			}
			got := playAnswerOf(started, "v1", &playback.Service{}).Subtitles
			if !reflect.DeepEqual(got, want.Subtitles) {
				t.Errorf("the subtitles of the answer are %+v, want %+v", got, want.Subtitles)
			}
		})
	}
}
