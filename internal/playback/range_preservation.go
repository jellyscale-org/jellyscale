package playback

import (
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// What a delivery keeps of the film's own range: the published rangePreservation
// of how.picture and of each rendition's picture. It is separate from how the
// picture is sent (as it is or re-encoded) and from the range the player shows
// it in, and it says what the server delivers, never what the screen rendered.
const (
	// fullPreservation: the range, its HDR metadata and the layers above the
	// base all arrive. An SDR film sent as SDR is this, re-encoded or not.
	fullPreservation = "full-preservation"
	// baseLayerPreservation: the film's own base layer arrives, without the HDR
	// extras above it that the screen does not take.
	baseLayerPreservation = "base-layer-preservation"
	// rangeConversion: HDR was mapped to another range on the way.
	rangeConversion = "range-conversion"
	// unknownPreservation: the facts do not settle it, and nothing is claimed.
	unknownPreservation = "unknown"
)

// rangePreservation says what sending the film's picture keeps of its own
// range, given the range the player shows it in (an encode's is SDR) and
// whether it was re-encoded. It reads the film's own picture, not the range a
// stripped Dolby Vision file is named in, which is only its base layer.
func rangePreservation(picture media.Picture, shown string, reencoded bool) string {
	switch {
	case reencoded && (spec.Source{Streams: []spec.Stream{picture.Stream()}}).ToneMap() != "":
		return rangeConversion
	case shown == "":
		return unknownPreservation
	case shown == picture.HDR():
		return fullPreservation
	case shown == baseLayerRange(picture):
		return baseLayerPreservation
	}
	return unknownPreservation
}

// baseLayerRange is the range of the layer beneath a picture's HDR extras:
// HDR10 under HDR10+, and under Dolby Vision the one its compatibility id
// names. It is "" for a picture with no such layer, as Dolby Vision profile 5
// and profile 10.0 have none. It is not baseRange, the range a device is shown
// in the picture's place, which only some profiles have; an encode reads the
// layer whatever the profile.
func baseLayerRange(picture media.Picture) string {
	if picture.DolbyVision == nil {
		if picture.HDR() == "hdr10-plus" {
			return "hdr10"
		}
		return ""
	}
	return map[int]string{1: "hdr10", 2: "sdr", 4: "hlg", 6: "hdr10"}[picture.DolbyVision.Compatibility]
}
