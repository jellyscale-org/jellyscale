package collection

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Fold is a name as it is compared: without accents, capitals, punctuation or
// repeated spaces. A name of nothing else is compared as it is written. The
// operator's playback trace compares a given title with the same folding the
// catalogue matches its titles by.
func Fold(name string) string {
	return fold(name)
}

// fold is a name as it is compared: without accents, capitals, punctuation or
// repeated spaces. A name of nothing else is compared as it is written.
func fold(name string) string {
	var folded strings.Builder
	for _, letter := range norm.NFD.String(strings.ToLower(name)) {
		switch {
		case letter == '\'' || letter == '’':
		// Only the accents of Latin, Greek and Cyrillic: other scripts' marks
		// make different words.
		case letter >= 0x300 && letter <= 0x36f:
		case unicode.IsLetter(letter) || unicode.IsDigit(letter) || unicode.IsMark(letter):
			folded.WriteRune(letter)
		default:
			folded.WriteRune(' ')
		}
	}
	if words := strings.Fields(folded.String()); len(words) > 0 {
		return strings.Join(words, " ")
	}
	return strings.ToLower(name)
}

// titleName is what a film's name, or a show folder's, says.
type titleName struct {
	Name  string
	Year  int // 0 for none.
	Label string
	TMDB  string
	IMDb  string
}

var (
	tmdbID       = regexp.MustCompile(`(?i)\{tmdb-(\d+)\}|\[tmdbid-(\d+)\]`)
	imdbID       = regexp.MustCompile(`(?i)\{imdb-(tt\d+)\}|\[imdbid-(tt\d+)\]`)
	editionTag   = regexp.MustCompile(`(?i)\{edition-([^{}]+)\}`)
	bracketYear  = regexp.MustCompile(`[(\[]\s*(18[89]\d|19\d\d|20\d\d)\s*[)\]]`)
	bracketGroup = regexp.MustCompile(`\([^()]*\)|\[[^\[\]]*\]|\{[^{}]*\}`)
	word         = regexp.MustCompile(`\S+`)
	spacing      = strings.NewReplacer(".", " ", "_", " ")
)

// releaseWords say how a file was made. They are never part of a name, so only
// words no name holds are listed.
var releaseWords = map[string]bool{
	"480p": true, "576p": true, "720p": true, "1080p": true, "1080i": true, "2160p": true, "4320p": true, "4k": true, "uhd": true,
	"bluray": true, "blu-ray": true, "bdrip": true, "brrip": true, "webrip": true, "web-dl": true, "webdl": true, "hdtv": true,
	"dvdrip": true, "dvdscr": true, "remux": true, "hdrip": true, "repack": true,
	"x264": true, "x265": true, "h264": true, "h265": true, "hevc": true, "avc": true, "av1": true, "xvid": true, "divx": true,
	"hdr": true, "hdr10": true, "10bit": true, "dts": true, "dts-hd": true, "truehd": true, "atmos": true, "aac": true,
	"ac3": true, "eac3": true, "ddp": true, "flac": true,
}

func isReleaseWord(token string) bool {
	token = strings.ToLower(token)
	head, _, _ := strings.Cut(token, "-") // A group's name follows a hyphen.
	return releaseWords[token] || releaseWords[head]
}

func firstGroup(pattern *regexp.Regexp, text string) string {
	found := pattern.FindStringSubmatch(text)
	if found == nil {
		return ""
	}
	return strings.Join(found[1:], "")
}

// parseName reads the name, year, label and identifiers of a film or a show
// from the name of its file or folder.
func parseName(text string) titleName {
	parsed := titleName{TMDB: firstGroup(tmdbID, text), IMDb: strings.ToLower(firstGroup(imdbID, text))}
	edition := strings.TrimSpace(firstGroup(editionTag, text))
	for _, tag := range []*regexp.Regexp{tmdbID, imdbID, editionTag} {
		text = tag.ReplaceAllString(text, " ")
	}
	name, year, after := splitAtYear(spacing.Replace(text))
	parsed.Name, parsed.Year = cleanName(name), year
	if year != 0 {
		parsed.Label = labelIn(after)
	}
	if edition != "" {
		parsed.Label = editionLabel(edition)
	}
	return parsed
}

// splitAtYear finds the year: the bracketed one, else the last one before the
// first release word. A number that starts the name is the name.
func splitAtYear(text string) (name string, year int, after string) {
	if found := bracketYear.FindStringSubmatchIndex(text); found != nil {
		year, _ = strconv.Atoi(text[found[2]:found[3]])
		return text[:found[0]], year, text[found[1]:]
	}
	// Bracketed text is blanked in place, so that positions still fit text.
	bare := bracketGroup.ReplaceAllStringFunc(text, func(group string) string { return strings.Repeat(" ", len(group)) })
	words := word.FindAllStringIndex(bare, -1)
	end, yearAt := len(bare), -1
	for index := 1; index < len(words); index++ {
		token := bare[words[index][0]:words[index][1]]
		if isReleaseWord(token) {
			end = words[index][0]
			break
		}
		if number, err := strconv.Atoi(token); err == nil && len(token) == 4 && number >= 1880 && number <= 2099 {
			yearAt, year = index, number
		}
	}
	if yearAt < 0 {
		return bare[:end], 0, ""
	}
	return bare[:words[yearAt][0]], year, text[words[yearAt][1]:]
}

// cleanName is a name without its bracketed text and the separators around it.
func cleanName(name string) string {
	name = bracketGroup.ReplaceAllString(name, " ")
	return strings.Trim(strings.Join(strings.Fields(name), " "), " -")
}
