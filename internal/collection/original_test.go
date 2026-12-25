package collection

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"jellyscale/internal/media"
)

// said is what a version tells of a track's original language, and who says so.
func said(track Track) string {
	if track.Original == nil {
		return fmt.Sprintf("unknown (source %q)", track.OriginalSource)
	}
	return fmt.Sprintf("original %v (source %q)", *track.Original, track.OriginalSource)
}

// A film's own marks are what a version says of its sound tracks. A track the
// file marks original is, and one it marks a dub is not. Once the file marks a
// sound track original, the sound tracks it leaves unmarked are not original
// either; a file that marks nothing, or only a dub, leaves them unknown. A
// subtitle track is never either.
func TestAVersionSaysWhichSoundTracksAreOriginalFromTheFilesMarks(t *testing.T) {
	original, dub := true, false
	sound := func(mark *bool) media.Track { return media.Track{Kind: "audio", Codec: "aac", Original: mark} }
	subtitle := media.Track{Kind: "subtitle", Codec: "subrip", Text: true}
	const (
		unknown       = `unknown (source "")`
		isOriginal    = `original true (source "file")`
		isNotOriginal = `original false (source "file")`
	)

	for _, test := range []struct {
		name   string
		tracks []media.Track
		want   []string
	}{
		{"nothing is marked", []media.Track{sound(nil), sound(nil), subtitle}, []string{unknown, unknown, unknown}},
		{"one sound track is marked original", []media.Track{sound(&original), sound(nil), sound(nil), subtitle},
			[]string{isOriginal, isNotOriginal, isNotOriginal, unknown}},
		{"the original is not the first", []media.Track{sound(nil), sound(&original)}, []string{isNotOriginal, isOriginal}},
		{"two sound tracks are marked original", []media.Track{sound(&original), sound(nil), sound(&original)},
			[]string{isOriginal, isNotOriginal, isOriginal}},
		{"only a dub is marked", []media.Track{sound(&dub), sound(nil), sound(nil), subtitle}, []string{isNotOriginal, unknown, unknown, unknown}},
		{"an original and a dub are marked", []media.Track{sound(&dub), sound(&original), sound(nil)},
			[]string{isNotOriginal, isOriginal, isNotOriginal}},
		{"a film with no sound", []media.Track{subtitle}, []string{unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stored, err := json.Marshal(media.Reading{Tracks: test.tracks})
			if err != nil {
				t.Fatal(err)
			}
			version := readVersion("version", "list", nil, stored, nil)
			var got []string
			for _, track := range version.Tracks {
				got = append(got, said(track))
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("the tracks say %q, want %q", got, test.want)
			}
		})
	}
}

// When the file leaves its audio tracks unmarked, a valid provider original
// language fills in single-language audio tracks inside the film, matching base
// languages across nor/nob/nno and zho/cmn. File marks always win, and missing
// enrichment, ambiguous provider codes, untagged tracks, beside tracks and
// subtitles remain unknown.
func TestAVersionFallsBackToProviderOriginalLanguageWhenTheFileIsSilent(t *testing.T) {
	original, dub := true, false
	audio := func(language string, mark *bool) media.Track {
		return media.Track{Kind: "audio", Codec: "aac", Language: language, Original: mark}
	}
	commentary := media.Track{Kind: "audio", Codec: "aac", Language: "eng", Commentary: true}
	audioDesc := media.Track{Kind: "audio", Codec: "aac", Language: "eng", AudioDescription: true}
	beside := media.Track{Kind: "audio", Codec: "aac", Language: "eng", Beside: true}
	subtitle := media.Track{Kind: "subtitle", Codec: "subrip", Language: "eng", Text: true}
	const (
		unknown      = `unknown (source "")`
		fileTrue     = `original true (source "file")`
		fileFalse    = `original false (source "file")`
		providerTrue = `original true (source "provider")`
		providerNo   = `original false (source "provider")`
	)

	for _, test := range []struct {
		name     string
		provider string
		tracks   []media.Track
		want     []string
	}{
		{"silent file matches base language and skips untagged, commentary, AD, beside and subtitle", "eng",
			[]media.Track{audio("eng", nil), audio("eng-GB", nil), audio("fra", nil), audio("", nil), audio("und", nil), commentary, audioDesc, beside, subtitle},
			[]string{providerTrue, providerTrue, providerNo, unknown, unknown, unknown, unknown, unknown, unknown}},
		{"commentary and audio description in provider language stay unknown", "eng",
			[]media.Track{commentary, audioDesc, media.Track{Kind: "audio", Codec: "aac", Language: "fra", Commentary: true}},
			[]string{unknown, unknown, unknown}},
		{"special track languages remain unknown", "eng",
			[]media.Track{audio("eng", nil), audio("mul", nil), audio("mis", nil), audio("zxx", nil)},
			[]string{providerTrue, unknown, unknown, unknown}},
		{"file original contradicting provider always wins", "eng",
			[]media.Track{audio("fra", &original), audio("eng", nil)},
			[]string{fileTrue, fileFalse}},
		{"file dub contradicting provider stays file false while unmarked match uses provider", "eng",
			[]media.Track{audio("eng", &dub), audio("fra", nil)},
			[]string{fileFalse, providerNo}},
		{"file dub on another track leaves unmarked matching track to provider", "eng",
			[]media.Track{audio("fra", &dub), audio("eng", nil)},
			[]string{fileFalse, providerTrue}},
		{"norwegian codes match across nor nob and nno", "nob",
			[]media.Track{audio("nor", nil), audio("nob", nil), audio("nno", nil), audio("nno-NO", nil), audio("swe", nil)},
			[]string{providerTrue, providerTrue, providerTrue, providerTrue, providerNo}},
		{"provider nor matches nob and nno", "no",
			[]media.Track{audio("nob", nil), audio("nno", nil)},
			[]string{providerTrue, providerTrue}},
		{"chinese codes match zho and cmn but not cantonese yue", "zho",
			[]media.Track{audio("zho", nil), audio("cmn", nil), audio("zho-Hans-CN", nil), audio("cmn-Hans", nil), audio("yue", nil), audio("eng", nil)},
			[]string{providerTrue, providerTrue, providerTrue, providerTrue, providerNo, providerNo}},
		{"provider cmn matches zho", "cmn",
			[]media.Track{audio("zho", nil), audio("zho-Hant", nil)},
			[]string{providerTrue, providerTrue}},
		{"provider pt matches por-BR", "pt",
			[]media.Track{audio("por-BR", nil), audio("spa", nil)},
			[]string{providerTrue, providerNo}},
		{"no matching track marks tagged tracks false", "jpn",
			[]media.Track{audio("eng", nil), audio("fra", nil), audio("", nil)},
			[]string{providerNo, providerNo, unknown}},
		{"empty provider leaves silent file unknown", "",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
		{"provider xx gives unknown", "xx",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
		{"provider cn gives unknown", "cn",
			[]media.Track{audio("yue", nil), audio("zho", nil)}, []string{unknown, unknown}},
		{"provider sh gives unknown", "sh",
			[]media.Track{audio("srp", nil), audio("hrv", nil), audio("bos", nil)}, []string{unknown, unknown, unknown}},
		{"provider sh-Latn gives unknown", "sh-Latn",
			[]media.Track{audio("srp-Latn", nil), audio("hrv", nil)}, []string{unknown, unknown}},
		{"provider hbs gives unknown", "hbs",
			[]media.Track{audio("srp", nil), audio("hrv", nil), audio("bos", nil)}, []string{unknown, unknown, unknown}},
		{"provider und mul mis zxx give unknown", "mul",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
		{"provider mis gives unknown", "mis",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
		{"provider zxx gives unknown", "zxx",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
		{"provider invalid gives unknown", "not-a-lang",
			[]media.Track{audio("eng", nil)}, []string{unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stored, err := json.Marshal(media.Reading{Tracks: test.tracks})
			if err != nil {
				t.Fatal(err)
			}
			version := readVersionWithOriginal("version", "list", nil, stored, nil, test.provider)
			var got []string
			for _, track := range version.Tracks {
				got = append(got, said(track))
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("the tracks say %q, want %q", got, test.want)
			}
		})
	}
}
