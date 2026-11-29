package collection

import (
	"regexp"
	"strconv"
	"strings"
)

// episodeCode is where a file's name says its season and episodes.
type episodeCode struct {
	Season, First, Last int
	Start, End          int // Where the code lies in the name.
}

var (
	// The first group of each is the code itself, and the fourth the further
	// episodes of a file that holds several: each with its E or its season, else
	// two or more digits straight after a dash. Words set apart by spaces are the
	// episode's title.
	seasonEpisode = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(s(\d{1,2})[ ._-]?e(\d{1,3})((?:[ ._]*-[ ._]*(?:s\d{1,2})?e\d{1,3}|e\d{1,3}|-\d{2,3})*))(?:[^a-z0-9]|$)`)
	crossEpisode  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((\d{1,2})x(\d{2,3})((?:[ ._]*-[ ._]*\d{1,2}x\d{2,3}|-\d{2,3})*))(?:[^a-z0-9]|$)`)
	lastDigits    = regexp.MustCompile(`\d+$`)
	// bareEpisode is a number alone, which only a season folder explains.
	bareEpisode  = regexp.MustCompile(`(?i)^((?:episode[ ._-]*|e)?(\d{1,3}))(?:$|[ ._()\[\]-])`)
	seasonFolder = regexp.MustCompile(`(?i)^(?:(?:season[ ._-]*|s)(\d{1,3})|specials)$`)
)

// seasonOfFolder is the season a folder holds; specials are season 0.
func seasonOfFolder(name string) (season int, ok bool) {
	found := seasonFolder.FindStringSubmatch(name)
	if found == nil {
		return 0, false
	}
	season, _ = strconv.Atoi(found[1])
	return season, true
}

func number(text string, found []int, group int) int {
	if found[2*group] < 0 {
		return 0
	}
	value, _ := strconv.Atoi(text[found[2*group]:found[2*group+1]])
	return value
}

// findEpisodeCode finds a code that names both a season and an episode.
func findEpisodeCode(stem string) (episodeCode, bool) {
	for _, pattern := range []*regexp.Regexp{seasonEpisode, crossEpisode} {
		found := pattern.FindStringSubmatchIndex(stem)
		if found == nil {
			continue
		}
		code := episodeCode{Start: found[2], End: found[3], Season: number(stem, found, 2), First: number(stem, found, 3)}
		further := ""
		if found[8] >= 0 {
			further = stem[found[8]:found[9]]
		}
		last, _ := strconv.Atoi(lastDigits.FindString(further)) // 0 for none.
		code.Last = max(code.First, last)
		return code, true
	}
	return episodeCode{}, false
}

// codeOf is the code of a file's name. In a season folder a leading number is
// one too, and the folder gives the season.
func codeOf(stem, folder string) (episodeCode, bool) {
	if code, ok := findEpisodeCode(stem); ok {
		return code, true
	}
	season, inSeason := seasonOfFolder(folder)
	found := bareEpisode.FindStringSubmatchIndex(stem)
	if !inSeason || found == nil {
		return episodeCode{}, false
	}
	episode := number(stem, found, 2)
	return episodeCode{Season: season, First: episode, Last: episode, Start: found[2], End: found[3]}, true
}

// episodeTitle is the words that follow a code, up to the first release word.
func episodeTitle(after string) string {
	text := bracketGroup.ReplaceAllString(spacing.Replace(after), " ")
	var words []string
	for _, token := range strings.Fields(text) {
		if isReleaseWord(strings.Trim(token, "-")) {
			break
		}
		words = append(words, token)
	}
	return strings.Trim(strings.Join(words, " "), " -")
}
