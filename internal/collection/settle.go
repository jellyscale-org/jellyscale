package collection

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

func (known *catalogue) isListed(candidate *row) bool {
	return candidate.State == statePresent || candidate.State == stateHeld
}

// revealFound lists again each title a file that is there belongs to, with its
// season and show, before any of it is written: a title with a present file is
// never hidden.
func (known *catalogue) revealFound() {
	for _, candidate := range known.rows {
		if candidate.file == nil {
			continue
		}
		owner := known.titles[candidate.Title]
		owner.Hidden = false
		for owner.Parent != "" {
			owner = known.titles[owner.Parent]
			owner.Hidden = false
		}
	}
}

// settleHidden lists each film and episode that has a present or held file, and
// each season and show while one of its episodes is listed.
func (known *catalogue) settleHidden() {
	for _, owner := range known.live(kindFilm, kindEpisode) {
		owner.Hidden = !slices.ContainsFunc(known.rowsOf[owner.ID], known.isListed)
	}
	for _, kind := range []string{kindSeason, kindShow} {
		for _, owner := range known.live(kind) {
			owner.Hidden = !slices.ContainsFunc(known.childrenOf(owner), func(child *title) bool { return !child.Hidden })
		}
	}
}

// linkCuts links each cut and part to the film of its name and year.
func (known *catalogue) linkCuts() {
	for _, cut := range known.live(kindFilm) {
		if cut.Label == "" {
			cut.LinkedTo = ""
			continue
		}
		films := known.index.find(nameKey(kindFilm, cut.Name, cut.Year, ""))
		agreeing := slices.IndexFunc(films, func(film *title) bool { return titlesAgree(film, cut) })
		cut.LinkedTo = ""
		if agreeing >= 0 {
			cut.LinkedTo = films[agreeing].ID
		}
	}
}

// listedFile is the file added first among a title's listed ones.
func (known *catalogue) listedFile(owner *title) *row {
	listed := slices.DeleteFunc(slices.Clone(known.rowsOf[owner.ID]), func(candidate *row) bool { return !known.isListed(candidate) })
	if len(listed) == 0 {
		return nil
	}
	return slices.MinFunc(listed, byAdded)
}

// duplicates are the lines about two listed episodes of a show with the same
// numbers. They stay two, and the operator is told at every scan.
func (known *catalogue) duplicates() []string {
	var lines []string
	for _, show := range known.live(kindShow) {
		first := map[[3]int]*title{}
		episodes := known.episodesOf(show)
		slices.SortFunc(episodes, func(one, other *title) int { return cmp.Compare(one.created, other.created) })
		for _, episode := range episodes {
			if episode.Hidden {
				continue
			}
			numbers := [3]int{episode.Season, episode.First, episode.Last}
			if first[numbers] == nil {
				first[numbers] = episode
				continue
			}
			one, other := known.listedFile(first[numbers]), known.listedFile(episode)
			if one == nil || other == nil {
				continue
			}
			lines = append(lines, fmt.Sprintf("%s has two listed episodes numbered season %d, episode %d: %s in location %s and %s in location %s. Both are listed. If they are different episodes, give one its own number.",
				show.Name, episode.Season, episode.First, one.Key, one.Location, other.Key, other.Location))
		}
	}
	return lines
}

// lookAlikeFilms are the lines about listed films that share a name and year
// (and label) without disagreeing identifiers. One line is emitted per group
// at every scan while at least two look-alike films remain listed.
func (known *catalogue) lookAlikeFilms() []string {
	groups := map[string][]*title{}
	for _, film := range known.live(kindFilm) {
		if film.Hidden || film.Year == 0 {
			continue
		}
		groups[film.NameKey] = append(groups[film.NameKey], film)
	}
	var lines []string
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		films := groups[key]
		if len(films) < 2 {
			continue
		}
		slices.SortFunc(films, func(one, other *title) int { return cmp.Compare(one.created, other.created) })
		var listed []*row
		var matched []*title
		for _, film := range films {
			agrees := slices.ContainsFunc(films, func(other *title) bool {
				return other != film && titlesAgree(film, other)
			})
			if !agrees {
				continue
			}
			if file := known.listedFile(film); file != nil {
				listed = append(listed, file)
				matched = append(matched, film)
			}
		}
		if len(listed) < 2 {
			continue
		}
		var files []string
		for _, file := range listed {
			files = append(files, file.Key+" in location "+file.Location)
		}
		label := ""
		if matched[0].Label != "" {
			label = " - " + matched[0].Label
		}
		lines = append(lines, fmt.Sprintf("%d listed films look alike (%s, %d%s): %s. All are listed. If they are different films, give each an identifier; if they are copies of one film, give them the same identifier or keep them together in the film's own folder (named with the film's name and year).",
			len(listed), matched[0].Name, matched[0].Year, label, strings.Join(files, ", ")))
	}
	return lines
}

// listedAgain counts the films and episodes that were hidden and are listed.
func (known *catalogue) listedAgain() int {
	count := 0
	for _, owner := range known.live(kindFilm, kindEpisode) {
		if owner.wasHidden && !owner.Hidden {
			count++
		}
	}
	return count
}
