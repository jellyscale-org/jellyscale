package media

import (
	"maps"
	"testing"
)

// The data pack of a language is the one Tesseract names by its code, and a
// Norwegian subtitle of either written form is read by the one Norwegian pack.
func TestOCRPackNamesThePackOfEachInstalledLanguage(t *testing.T) {
	for language, want := range map[string]string{
		"eng": "eng", "spa": "spa", "deu": "deu", "fra": "fra", "swe": "swe", "fin": "fin",
		"dan": "dan", "nor": "nor", "nld": "nld", "ita": "ita", "por": "por", "nob": "nor", "nno": "nor",
		"por-BR": "por", "eng-Latn": "eng",
	} {
		if got, ok := OCRPack(CodecPGS, language, false); !ok || got != want {
			t.Errorf("pack of %q: %q, %v; want %q", language, got, ok, want)
		}
	}
}

// Nothing is read but a PGS subtitle of the film itself in a language that has
// a pack, and a language no file declares is never guessed.
func TestOCRPackIsNotForWhatIsNotRead(t *testing.T) {
	cases := []struct {
		name, codec, language string
		beside                bool
	}{
		{"a language with no pack", CodecPGS, "jpn", false},
		{"a language with a script of its own", CodecPGS, "rus", false},
		{"an undeclared language", CodecPGS, "", false},
		{"a code that only starts like a pack's", CodecPGS, "engl", false},
		{"a language named in words", CodecPGS, "english", false},
		{"a VobSub subtitle", "dvd_subtitle", "eng", false},
		{"a DVB subtitle", "dvb_subtitle", "eng", false},
		{"a VobSub stream", "DVDSUB", "eng", false},
		{"a DVB stream", "DVBSUB", "eng", false},
		{"no codec", "", "eng", false},
		{"a text subtitle", "subrip", "eng", false},
		{"a PGS file beside the film", CodecPGS, "eng", true},
	}
	for _, each := range cases {
		if pack, ok := OCRPack(each.codec, each.language, each.beside); ok || pack != "" {
			t.Errorf("%s: pack %q, %v", each.name, pack, ok)
		}
	}
}

// The stream the engine reads names a stored PGS track's codec differently from
// the track, and both are the one picture subtitle that is read: no other
// picture subtitle is, in either form.
func TestOCRPackOfTheStreamsOfAReading(t *testing.T) {
	reading := Reading{Tracks: []Track{
		{Index: 1, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng", Image: true},
		{Index: 2, Kind: "subtitle", Codec: "dvd_subtitle", Language: "eng", Image: true},
		{Index: 3, Kind: "subtitle", Codec: "dvb_subtitle", Language: "eng", Image: true},
		{Index: 4, Kind: "subtitle", Codec: "subrip", Language: "eng", Text: true},
		{Index: 5, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "eng", Image: true, Beside: true},
		{Index: 6, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "jpn", Image: true},
	}}
	read := map[int]bool{}
	for _, stream := range reading.Streams() {
		if stream.Type == "Subtitle" {
			_, ok := OCRPack(stream.Codec, stream.Language, stream.IsExternal || stream.IsBeside)
			read[stream.Index] = ok
		}
	}
	if want := (map[int]bool{1: true, 2: false, 3: false, 4: false, 5: false, 6: false}); !maps.Equal(read, want) {
		t.Errorf("streams read: %v; want %v", read, want)
	}
}
