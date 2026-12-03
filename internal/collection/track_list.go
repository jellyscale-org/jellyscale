package collection

import (
	"slices"

	"jellyscale/internal/media"
)

// listedTrack is what makes a track the one an identity names.
type listedTrack struct {
	kind, codec, language, title       string
	index                              int
	isDefault, forced, hearingImpaired bool
	audioDescription, commentary       bool
	beside                             bool
	pairPosition                       int
}

func listedTracks(reading media.Reading) []listedTrack {
	var listed []listedTrack
	for _, track := range reading.Tracks {
		listed = append(listed, listedTrack{
			kind: track.Kind, codec: track.Codec, language: track.Language, title: track.Title, index: track.Index,
			isDefault: track.Default, forced: track.Forced, hearingImpaired: track.HearingImpaired,
			audioDescription: track.AudioDescription, commentary: track.Commentary,
			beside: track.Beside, pairPosition: track.PairPosition,
		})
	}
	return listed
}

// sameTrackList says whether a reread lists exactly the tracks it listed
// before, each in its place. Only then do their identities stay.
func sameTrackList(before, after media.Reading) bool {
	return slices.Equal(listedTracks(before), listedTracks(after))
}
