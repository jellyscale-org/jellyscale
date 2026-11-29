package collection

import (
	"regexp"
	"slices"
	"strings"
)

var (
	// A number after an extra word counts it; one of four digits is a year.
	extraWord = regexp.MustCompile(`(?i)(?:trailer|sample|featurette|behind[ ._-]*the[ ._-]*scenes|deleted[ ._-]*scenes|interview)(?:[ ._-]*\d{1,3})?[)\]]?$`)
	// afterYear is a name that ends with a film's year.
	afterYear = regexp.MustCompile(`[^ ._()\[\]-].*?[ ._-]*[(\[]?\b(?:18[89]\d|19\d\d|20\d\d)[)\]]?$`)
	// onlyNumber is a bare episode code and nothing else.
	onlyNumber = regexp.MustCompile(`(?i)^(?:episode[ ._-]*|e)?\d{1,3}$`)
)

var extrasFolders = []string{"extras", "featurettes", "trailers", "samples", "behind the scenes", "deleted scenes", "interviews"}

func isExtrasFolder(name string) bool { return slices.Contains(extrasFolders, fold(name)) }

// attached says that a word is joined to what is before it by a dash or
// brackets. After an episode, a dot or a space sets a word apart as its title.
func attached(join string) bool {
	return !strings.ContainsAny(join, " ._") && strings.ContainsAny(join, "-([")
}

// isExtraName says whether a video's name ends by saying that it is an extra.
// beside are the names of the other videos of its folder.
func isExtraName(stem, folder string, beside []string) bool {
	found := extraWord.FindStringIndex(stem)
	if found == nil {
		return false
	}
	before := strings.TrimRight(stem[:found[0]], " ._-([")
	join := stem[len(before):found[0]]
	if before == "" {
		return true
	}
	if join == "" {
		return false // The end of a longer word.
	}
	code, isEpisode := codeOf(stem, folder)
	_, inSeason := seasonOfFolder(folder)
	endsWithCode := isEpisode && (code.End == len(before) || inSeason && onlyNumber.MatchString(before))
	if endsWithCode && attached(join) {
		return true
	}
	withoutTags := strings.TrimRight(tmdbID.ReplaceAllString(imdbID.ReplaceAllString(before, ""), ""), " ")
	if !isEpisode && afterYear.MatchString(withoutTags) {
		return true
	}
	return slices.ContainsFunc(beside, func(neighbour string) bool {
		if !strings.EqualFold(neighbour, before) {
			return false
		}
		if _, neighbourIsEpisode := codeOf(neighbour, folder); neighbourIsEpisode {
			return attached(join)
		}
		return strings.ContainsAny(join, "-.([")
	})
}
