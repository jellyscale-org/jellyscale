package collection

import (
	"cmp"
	"slices"
	"strconv"
)

// titleIndex finds titles by what they are matched by. A title is added again
// when that changes; a lookup keeps those that still match.
type titleIndex map[string][]*title

func filmNameEntry(name, label string) string {
	return "film-name|" + nameKey(kindFilm, name, 0, label)
}

func showNameEntry(name string) string { return "show-name|" + showKey(name, 0) }

func identifierEntry(kind, source, id string) string { return source + "|" + kind + "|" + id }

func childEntry(parent string) string { return "child|" + parent }

func numberEntry(season string, first, last int) string {
	return "episode|" + season + "|" + strconv.Itoa(first) + "|" + strconv.Itoa(last)
}

func entriesOf(added *title) []string {
	var entries []string
	switch added.Kind {
	case kindFilm:
		entries = append(entries, added.NameKey, filmNameEntry(added.Name, added.Label))
	case kindShow:
		entries = append(entries, showNameEntry(added.Name))
	case kindSeason:
		entries = append(entries, childEntry(added.Parent))
	case kindEpisode:
		entries = append(entries, childEntry(added.Parent), numberEntry(added.Parent, added.First, added.Last))
	}
	if added.TMDB != "" {
		entries = append(entries, identifierEntry(added.Kind, "tmdb", added.TMDB))
	}
	if added.IMDb != "" {
		entries = append(entries, identifierEntry(added.Kind, "imdb", added.IMDb))
	}
	return entries
}

func (index titleIndex) add(added *title) {
	for _, entry := range entriesOf(added) {
		index[entry] = append(index[entry], added)
	}
}

// find are the titles of the entries that are still theirs, each once, oldest
// first.
func (index titleIndex) find(entries ...string) []*title {
	var out []*title
	for _, entry := range entries {
		for _, candidate := range index[entry] {
			if candidate.MergedInto == "" && slices.Contains(entriesOf(candidate), entry) {
				out = append(out, candidate)
			}
		}
	}
	slices.SortFunc(out, func(first, second *title) int { return cmp.Compare(first.created, second.created) })
	return slices.Compact(out)
}

func (known *catalogue) reindex() {
	known.index = titleIndex{}
	for _, existing := range known.ordered {
		known.index.add(existing)
	}
}
