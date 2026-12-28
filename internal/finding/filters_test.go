package finding

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

func boolPtr(v bool) *bool { return &v }

func TestCleanFiltersCanonicalizesAndFingerprintsDeterministically(t *testing.T) {
	empty, hash, err := cleanFilters(Filters{})
	if err != nil || !empty.empty() || hash != "" {
		t.Fatalf("empty filters got (%+v, %q, %v), want empty hash and nil err", empty, hash, err)
	}

	first, hash1, err := cleanFilters(Filters{
		Genres:            []string{" Drama ", "action", "DRAMA"},
		Watched:           boolPtr(true),
		AudioLanguages:    []string{"en-US", "fr", "eng"},
		SubtitleLanguages: []string{"pt-BR", "por-PT"},
	})
	if err != nil {
		t.Fatalf("valid filters refused: %v", err)
	}
	if !slices.Equal(first.Genres, []string{"action", "drama"}) {
		t.Errorf("genres = %v, want [action drama]", first.Genres)
	}
	if !slices.Equal(first.AudioLanguages, []string{"eng", "fra"}) {
		t.Errorf("audio = %v, want [eng fra]", first.AudioLanguages)
	}
	if !slices.Equal(first.SubtitleLanguages, []string{"por"}) {
		t.Errorf("subs = %v, want [por]", first.SubtitleLanguages)
	}

	second, hash2, err := cleanFilters(Filters{
		Genres:            []string{"Action", "Drama"},
		Watched:           boolPtr(true),
		AudioLanguages:    []string{"fra", "eng"},
		SubtitleLanguages: []string{"por"},
	})
	if err != nil {
		t.Fatalf("equivalent filters refused: %v", err)
	}
	if hash1 == "" || hash1 != hash2 || !slices.Equal(first.Genres, second.Genres) {
		t.Errorf("equivalent filters produced different hashes: %q vs %q", hash1, hash2)
	}

	for name, other := range map[string]Filters{
		"watched false":          {Genres: []string{"action", "drama"}, Watched: boolPtr(false), AudioLanguages: []string{"eng", "fra"}, SubtitleLanguages: []string{"por"}},
		"different genre":        {Genres: []string{"action"}, Watched: boolPtr(true), AudioLanguages: []string{"eng", "fra"}, SubtitleLanguages: []string{"por"}},
		"audio vs subtitle swap": {AudioLanguages: []string{"eng"}},
		"subtitle only":          {SubtitleLanguages: []string{"eng"}},
	} {
		_, otherHash, err := cleanFilters(other)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", name, err)
		}
		if otherHash == hash1 {
			t.Errorf("%s collided with hash1 %q", name, hash1)
		}
	}
	_, audioOnly, _ := cleanFilters(Filters{AudioLanguages: []string{"eng"}})
	_, subOnly, _ := cleanFilters(Filters{SubtitleLanguages: []string{"eng"}})
	if audioOnly == subOnly {
		t.Errorf("audioLanguage=eng and subtitleLanguage=eng shared cursor hash %q", audioOnly)
	}
}

func TestCleanFiltersUnicodeCaseFolding(t *testing.T) {
	cases := []struct {
		name     string
		a        string
		b        string
		distinct string
		wantFold string
	}{
		{
			name:     "Turkish dotted capital I",
			a:        "İstanbul",
			b:        "i\u0307stanbul",
			distinct: "istanbul",
			wantFold: "i\u0307stanbul",
		},
		{
			name:     "Greek word-final sigma",
			a:        "ΟΔΟΣ",
			b:        "οδος",
			distinct: "οδοσ",
			wantFold: "οδος",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fa, ha, err := cleanFilters(Filters{Genres: []string{tc.a}})
			if err != nil {
				t.Fatalf("cleanFilters(%q): %v", tc.a, err)
			}
			fb, hb, err := cleanFilters(Filters{Genres: []string{tc.b}})
			if err != nil {
				t.Fatalf("cleanFilters(%q): %v", tc.b, err)
			}
			fd, hd, err := cleanFilters(Filters{Genres: []string{tc.distinct}})
			if err != nil {
				t.Fatalf("cleanFilters(%q): %v", tc.distinct, err)
			}
			if !slices.Equal(fa.Genres, []string{tc.wantFold}) {
				t.Errorf("cleanFilters(%q).Genres = %v, want [%q]", tc.a, fa.Genres, tc.wantFold)
			}
			if !slices.Equal(fb.Genres, []string{tc.wantFold}) {
				t.Errorf("cleanFilters(%q).Genres = %v, want [%q]", tc.b, fb.Genres, tc.wantFold)
			}
			if ha != hb {
				t.Errorf("equivalent spellings %q and %q produced different hashes: %q vs %q", tc.a, tc.b, ha, hb)
			}
			if hd == ha || slices.Equal(fd.Genres, fa.Genres) {
				t.Errorf("distinct spelling %q collided with %q (hash %q vs %q)", tc.distinct, tc.a, hd, ha)
			}
		})
	}
}

func TestCleanFiltersRefusesInvalidValues(t *testing.T) {
	tooMany := make([]string, MaxFilterValues+1)
	for i := range tooMany {
		tooMany[i] = "Drama"
	}
	for name, raw := range map[string]Filters{
		"empty genre":             {Genres: []string{""}},
		"whitespace genre":        {Genres: []string{"   "}},
		"control char genre":      {Genres: []string{"Drama\n"}},
		"invalid utf8 genre":      {Genres: []string{"\xff"}},
		"too long genre":          {Genres: []string{strings.Repeat("a", MaxGenreRunes+1)}},
		"too many genres":         {Genres: tooMany},
		"empty audio language":    {AudioLanguages: []string{""}},
		"undetermined audio":      {AudioLanguages: []string{"und"}},
		"zxx audio":               {AudioLanguages: []string{"zxx"}},
		"mul audio":               {AudioLanguages: []string{"mul"}},
		"mis audio":               {AudioLanguages: []string{"mis"}},
		"unknown audio code":      {AudioLanguages: []string{"not-a-lang"}},
		"undetermined subtitle":   {SubtitleLanguages: []string{"und"}},
		"invalid subtitle code":   {SubtitleLanguages: []string{"xx99"}},
		"too many audio values":   {AudioLanguages: tooMany},
		"too many subtitle value": {SubtitleLanguages: tooMany},
	} {
		if _, _, err := cleanFilters(raw); err != ErrInvalid {
			t.Errorf("%s: got err %v, want ErrInvalid", name, err)
		}
	}
}

func TestCursorRejectsMismatchedFilter(t *testing.T) {
	base := position{Sort: "name", Order: "asc", Name: "alpha", Rule: collection.SortRule, ID: "5eb97db7-0e14-4f7e-a883-38f7173f875f"}
	_, hashA, _ := cleanFilters(Filters{Genres: []string{"Drama"}})
	_, hashB, _ := cleanFilters(Filters{Genres: []string{"Mystery"}})

	unfiltered, err := base.encode()
	if err != nil {
		t.Fatal(err)
	}
	filteredA := base
	filteredA.Sort = cursorSort("name", hashA)
	cursorA, err := filteredA.encode()
	if err != nil {
		t.Fatal(err)
	}

	rawUnfiltered, err := base64.RawURLEncoding.DecodeString(unfiltered)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawUnfiltered), `"f"`) || !strings.Contains(string(rawUnfiltered), `"s":"name"`) {
		t.Errorf("unfiltered cursor JSON unexpected: %s", rawUnfiltered)
	}
	rawFiltered, err := base64.RawURLEncoding.DecodeString(cursorA)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawFiltered), `"f"`) || !strings.Contains(string(rawFiltered), `"s":"name+`+hashA+`"`) {
		t.Errorf("filtered cursor JSON unexpected: %s", rawFiltered)
	}

	if _, err := decode(cursorA, "name", "asc", hashA); err != nil {
		t.Errorf("matching filter cursor rejected: %v", err)
	}
	if _, err := decode(cursorA, "name", "asc", hashB); err != ErrInvalid {
		t.Errorf("cursor A accepted under filter B: %v", err)
	}
	if _, err := decode(cursorA, "name", "asc", ""); err != ErrInvalid {
		t.Errorf("filtered cursor accepted unfiltered: %v", err)
	}
	if _, err := decode(unfiltered, "name", "asc", hashA); err != ErrInvalid {
		t.Errorf("unfiltered cursor accepted filtered: %v", err)
	}
}
