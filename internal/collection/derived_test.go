package collection

import (
	"testing"

	"jellyscale/internal/media"
)

// An identity is a list, a dot and a plain decimal place, with one ".ocr" after
// it for the text read from the track there. Anything else names no track, so no
// other spelling of a track is another track.
func TestParseTrackIDReadsOnlyTheIdentitiesItMakes(t *testing.T) {
	valid := []struct {
		id       string
		position int
		derived  bool
	}{
		{"list.3", 3, false},
		{"list.0", 0, false},
		{"list.12.ocr", 12, true},
		{"list.0.ocr", 0, true},
	}
	for _, each := range valid {
		list, position, derived, ok := ParseTrackID(each.id)
		if !ok || list != "list" || position != each.position || derived != each.derived {
			t.Errorf("%q: %q %d %v %v", each.id, list, position, derived, ok)
		}
	}
	for _, id := range []string{
		"", "list", ".3", "list.", "list.-1", "list.03", "list.+3", "list. 3", "list.3 ",
		"list.3.ocr.ocr", "list.3.OCR", "list.3.ocr1", "list.3ocr", "list.3.oc", "list.ocr", "list..ocr", "list.3.ocr ",
	} {
		if list, position, derived, ok := ParseTrackID(id); ok {
			t.Errorf("%q is read as %q %d %v", id, list, position, derived)
		}
	}
}

// The text track read from a picture subtitle is named by the picture subtitle,
// is forced as it is, is never the default, and is text.
func TestDerivedTrackIsTheTextReadFromAPGSTrack(t *testing.T) {
	source := Track{ID: "list.4", Kind: "subtitle", Codec: media.CodecPGS, Image: true, Language: "por-BR",
		Title: "Full", Default: true, Forced: true, HearingImpaired: true, Commentary: true}
	got, ok := DerivedTrack(source)
	want := Track{ID: "list.4.ocr", Kind: "subtitle", Codec: "webvtt", Text: true, Language: "por-BR", Forced: true,
		Derived: true, DerivedFrom: "list.4"}
	if !ok || got != want {
		t.Errorf("derived track: %+v, %v; want %+v", got, ok, want)
	}
	if list, position, derived, ok := ParseTrackID(got.ID); !ok || list != "list" || position != 4 || !derived {
		t.Errorf("the derived identity reads as %q %d %v %v", list, position, derived, ok)
	}
	source.Forced = false
	if got, _ := DerivedTrack(source); got.Forced || got.Default {
		t.Errorf("a track of a full subtitle is forced %v or default %v", got.Forced, got.Default)
	}
}

// Only a PGS subtitle of the film itself in a language with a pack has one.
func TestNoDerivedTrackFromWhatIsNotRead(t *testing.T) {
	for name, source := range map[string]Track{
		"a language with no pack":     {ID: "l.1", Kind: "subtitle", Codec: media.CodecPGS, Image: true, Language: "jpn"},
		"no language":                 {ID: "l.1", Kind: "subtitle", Codec: media.CodecPGS, Image: true},
		"a VobSub subtitle":           {ID: "l.1", Kind: "subtitle", Codec: "dvd_subtitle", Image: true, Language: "eng"},
		"a DVB subtitle":              {ID: "l.1", Kind: "subtitle", Codec: "dvb_subtitle", Image: true, Language: "eng"},
		"a text subtitle":             {ID: "l.1", Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		"a PGS file beside the film":  {ID: "l.1", Kind: "subtitle", Codec: media.CodecPGS, Image: true, Language: "eng", Beside: true},
		"a sound with a language":     {ID: "l.1", Kind: "audio", Codec: "aac", Language: "eng"},
		"a track of the derived kind": {ID: "l.1.ocr", Kind: "subtitle", Codec: "webvtt", Text: true, Language: "eng", Derived: true},
	} {
		if got, ok := DerivedTrack(source); ok {
			t.Errorf("%s has the derived track %+v", name, got)
		}
	}
}
