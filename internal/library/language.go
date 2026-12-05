package library

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// specialLanguages are valid ISO 639-3 codes that x/text/language/display has
// no name for ("mis") or that name non-single-language tracks ("mul", "zxx").
var specialLanguages = []string{"mis", "mul", "zxx"}

// legacyBibliographic maps retired ISO 639-2/B codes that x/text/language
// rejects as unknown to their ISO 639-3 replacements.
var legacyBibliographic = map[string]string{
	"scc": "srp",
	"scr": "hrv",
}

// languageNames maps English language names to codes, so "Film.English.srt"
// reads like "Film.en.srt". Built once.
var languageNames = sync.OnceValue(func() map[string]string {
	names := map[string]string{}
	for a := 'a'; a <= 'z'; a++ {
		for b := 'a'; b <= 'z'; b++ {
			code := string([]rune{a, b})
			if tag, err := language.Parse(code); err == nil {
				names[strings.ToLower(display.English.Languages().Name(tag))] = code
			}
		}
	}
	return names
})

// NormalizeLanguage puts a track language code from a media file or VobSub
// index into the contract's single form: a lower-case three-letter ISO 639-3
// code (deu, fra, nld rather than ger, fre, dut), with an optional BCP 47
// script or region subtag (por-BR, zho-Hant). Undetermined ("und") and
// unrecognised values return "".
func NormalizeLanguage(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if lower == "und" {
		return ""
	}
	if slices.Contains(specialLanguages, lower) {
		return lower
	}
	if full, found := languageNames()[lower]; found {
		trimmed = full
	}
	tag, err := language.Parse(replaceLegacyBase(trimmed))
	if err != nil || len(tag.Extensions()) > 0 {
		return ""
	}
	return canonicalLanguage(tag)
}

// fileNameTag is the only shape of tag read from a file name:
// language[-Script][-REGION]. x/text also reads "en-sdh" as an extended
// language (Southern Kurdish), where the words are a title.
var fileNameTag = regexp.MustCompile(`^[a-z]{2,3}(-[a-z]{4})?(-([a-z]{2}|[0-9]{3}))?$`)

// parseLanguage reads a lower-case word of a file name beside a film: a two- or
// three-letter code, one with a script or region ("pt-br", "zh-hant"), or an
// English name. ok is true when the word is a language (including "und", which
// yields "" so the track has no language rather than keeping "und" as a title).
func parseLanguage(word string) (code string, ok bool) {
	if word == "und" {
		return "", true
	}
	if slices.Contains(specialLanguages, word) {
		return word, true
	}
	if full, found := languageNames()[word]; found {
		word = full
	}
	if !fileNameTag.MatchString(word) {
		return "", false
	}
	tag, err := language.Parse(replaceLegacyBase(word))
	if err != nil {
		return "", false
	}
	base, confidence := tag.Base()
	if confidence != language.Exact {
		return "", false
	}
	// A code with no English display name ("cht", "qaa") stays a word of the
	// title rather than being misread as an obscure ISO 639-3 language.
	if display.English.Languages().Name(language.Make(base.String())) == "" {
		return "", false
	}
	out := canonicalLanguage(tag)
	return out, out != ""
}

// replaceLegacyBase rewrites retired ISO 639-2/B codes (scc, scr) before
// language.Parse so any following script or region subtag is preserved.
func replaceLegacyBase(raw string) string {
	sep := strings.IndexAny(raw, "-_")
	head, rest := raw, ""
	if sep >= 0 {
		head, rest = raw[:sep], raw[sep:]
	}
	if replacement, ok := legacyBibliographic[strings.ToLower(head)]; ok {
		return replacement + rest
	}
	return raw
}

// canonicalLanguage formats a parsed BCP 47 tag as lower-case ISO 639-3 plus
// any explicitly present script (Title Case) and region (UPPER CASE).
func canonicalLanguage(tag language.Tag) string {
	base, confidence := tag.Base()
	if confidence != language.Exact {
		return ""
	}
	iso3 := base.ISO3()
	// Reject undetermined and ISO 639-3 private-use codes (qaa..qtz).
	if len(iso3) != 3 || iso3 == "und" || iso3 == "zzz" || (iso3 >= "qaa" && iso3 <= "qtz") {
		return ""
	}
	out := iso3
	if script, conf := tag.Script(); conf == language.Exact {
		out += "-" + script.String()
	}
	if region, conf := tag.Region(); conf == language.Exact {
		out += "-" + region.String()
	}
	return out
}
