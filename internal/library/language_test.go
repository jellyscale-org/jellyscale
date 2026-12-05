package library_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func TestNormalizeLanguageGivesOneCanonicalFormForAllSynonyms(t *testing.T) {
	cases := map[string]string{
		// ISO 639-1 two-letter, ISO 639-2/B bibliographic, ISO 639-3, and casing.
		"en": "eng", "EN": "eng", "eng": "eng", "ENG": "eng", "English": "eng",
		"de": "deu", "DE": "deu", "ger": "deu", "GER": "deu", "deu": "deu",
		"fr": "fra", "FR": "fra", "fre": "fra", "FRE": "fra", "fra": "fra",
		"nl": "nld", "NL": "nld", "dut": "nld", "DUT": "nld", "nld": "nld",
		"alb": "sqi", "arm": "hye", "baq": "eus", "bur": "mya",
		"chi": "zho", "cze": "ces", "geo": "kat", "gre": "ell",
		"ice": "isl", "mac": "mkd", "mao": "mri", "may": "msa",
		"per": "fas", "rum": "ron", "slo": "slk", "tib": "bod",
		"wel": "cym", "scc": "srp", "scr": "hrv",
		"iw": "heb", "in": "ind", "ji": "yid", "tl": "fil", "fil": "fil",
		// Tags with script and region subtags.
		"pt-br": "por-BR", "pt-BR": "por-BR", "pt_BR": "por-BR", "por-br": "por-BR", "por-BR": "por-BR",
		"zh-tw": "zho-TW", "zh-TW": "zho-TW", "chi-TW": "zho-TW",
		"zh-hant": "zho-Hant", "zh-Hant": "zho-Hant", "chi-Hant": "zho-Hant",
		"zh-hans-cn": "zho-Hans-CN", "es-419": "spa-419", "fre-CA": "fra-CA", "ger-AT": "deu-AT",
		"sr-Latn": "srp-Latn", "sh": "srp-Latn", "mo": "ron-MD",
		// Special ISO 639-3 codes.
		"mis": "mis", "mul": "mul", "zxx": "zxx", "ZXX": "zxx",
		// Undetermined, private-use, and unrecognised values become empty (none).
		"": "", "   ": "", "und": "", "UND": "", "und-US": "", "root": "",
		"--": "", "qaa": "", "qtz": "", "zz": "", "xyz": "", "not-a-language": "",
	}
	for input, want := range cases {
		if got := library.NormalizeLanguage(input); got != want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestReadBesideNormalizesVobSubIndexLanguages(t *testing.T) {
	dir := t.TempDir()
	cue := testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20}
	idx, sub := testenv.VobSub(320, 180, cue)
	idx = append(idx, []byte(
		"\nid: de, index: 1\ntimestamp: 00:00:00:200, filepos: 000000000"+
			"\nid: fre, index: 2\ntimestamp: 00:00:00:200, filepos: 000000000"+
			"\nid: --, index: 3\ntimestamp: 00:00:00:200, filepos: 000000000"+
			"\nid: und, index: 4\ntimestamp: 00:00:00:200, filepos: 000000000\n")...)
	for name, data := range map[string][]byte{"film.idx": idx, "film.sub": sub} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	films := store.NewPosix(dir)
	idxObj, err := films.Stat(context.Background(), "film.idx")
	if err != nil {
		t.Fatal(err)
	}
	subObj, err := films.Stat(context.Background(), "film.sub")
	if err != nil {
		t.Fatal(err)
	}
	found, err := library.ReadBeside(context.Background(), films, "film.mkv", library.Beside{File: idxObj, Partner: subObj})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tr := range found.Tracks {
		got = append(got, tr.Language)
	}
	want := []string{"eng", "deu", "fra", "", ""}
	if !slices.Equal(got, want) {
		t.Errorf("VobSub languages = %q, want %q", got, want)
	}
}
