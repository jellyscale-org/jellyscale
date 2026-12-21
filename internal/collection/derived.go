package collection

import (
	"strconv"
	"strings"

	"jellyscale/internal/media"
)

// derivedSuffix ends the identity of the text track read from a picture
// subtitle: the picture subtitle's own identity, then this. The identity is
// worked out and never stored, so a track list needs no place for it.
const derivedSuffix = ".ocr"

// ParseTrackID reads a track identity, which is a track list's id, a dot and a
// place in the list as a plain decimal, with ".ocr" after it for the text track
// read from the picture subtitle there. ok is false for anything else.
func ParseTrackID(id string) (list string, position int, derived, ok bool) {
	source, derived := strings.CutSuffix(id, derivedSuffix)
	list, at, found := strings.Cut(source, ".")
	position, err := strconv.Atoi(at)
	if list == "" || !found || err != nil || position < 0 || strconv.Itoa(position) != at {
		return "", 0, false, false
	}
	return list, position, derived, true
}

// DerivedTrack is the text track read from a picture subtitle, which only a
// PGS subtitle of the film itself in a language with a data pack has. It is
// forced as its source is and never the default.
func DerivedTrack(source Track) (Track, bool) {
	if _, ok := media.OCRPack(source.Codec, source.Language, source.Beside); !ok {
		return Track{}, false
	}
	return Track{ID: source.ID + derivedSuffix, Kind: "subtitle", Codec: "webvtt", Text: true, Language: source.Language,
		Forced: source.Forced, Derived: true, DerivedFrom: source.ID}, true
}
