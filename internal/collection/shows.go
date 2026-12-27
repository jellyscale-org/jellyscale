package collection

import "slices"

// matchesShow says whether a file's names give this show: by its name and year.
// Identifiers never match shows of different names or years.
func matchesShow(named showName, show *title) bool {
	return showKey(named.Name, named.Year) == show.NameKey
}

// showFolderOf returns the show folder that holds an episode file: the folder
// above its season folder, or the file's own folder in a flat layout.
func showFolderOf(key string) string {
	folder := folderOf(key)
	if _, inSeason := seasonOfFolder(baseOf(folder)); inSeason {
		return folderOf(folder)
	}
	return folder
}

// showForFolder returns the one live show that already holds unchanged present
// episodes in this folder that read as the same show as named, so pre-upgrade
// multi-folder shows keep accepting new episodes without merging another show
// added to a shared folder.
func (known *catalogue) showForFolder(location, key string, named showName) *title {
	want := showFolderOf(key)
	if want == "" {
		return nil
	}
	wantKey := showKey(named.Name, named.Year)
	var found *title
	for _, candidate := range known.rows {
		if candidate.stored == nil || candidate.file == nil || candidate.Location != location || candidate.foundAt.location != location || candidate.foundAt.key != candidate.Key || showFolderOf(candidate.Key) != want {
			continue
		}
		existing := candidate.file.read.Show
		if showKey(existing.Name, existing.Year) != wantKey || existing.TMDB != named.TMDB || existing.IMDb != named.IMDb {
			continue
		}
		owner := known.titles[candidate.Title]
		if owner.Kind != kindEpisode || owner.MergedInto != "" || !known.isPresent(candidate) {
			continue
		}
		show := known.showOf(owner)
		if show == nil || show.MergedInto != "" {
			continue
		}
		if found != nil && found != show {
			return nil
		}
		found = show
	}
	return found
}

// showFor finds the show a file's names give, or makes it. doubt says why a new
// one may be a show the collection already has.
func (known *catalogue) showFor(named showName) (show *title, doubt string) {
	// A show with a year and one without never match, and of two without a
	// year neither is taken for the other: only one may fit.
	sameName := known.index.find(showNameEntry(named.Name))
	fitting := slices.DeleteFunc(slices.Clone(sameName), func(candidate *title) bool {
		return candidate.Year != named.Year || !identifiersAgree(candidate.TMDB, candidate.IMDb, named.TMDB, named.IMDb)
	})
	if len(fitting) > 1 {
		// Of several, the one without an identifier, so that each further episode
		// doesn't make one more show.
		bare := slices.DeleteFunc(slices.Clone(fitting), func(candidate *title) bool { return candidate.TMDB != "" || candidate.IMDb != "" })
		if len(bare) == 1 {
			return bare[0], ""
		}
		doubt = sameNameOrNumber
	}
	if len(fitting) == 1 {
		return fitting[0], ""
	}
	for _, other := range sameName {
		if (other.Year == 0) != (named.Year == 0) {
			doubt = noYear(other)
		}
	}
	made := known.newTitle(titleData{
		Kind: kindShow, Name: named.Name, Year: named.Year, NameKey: showKey(named.Name, named.Year),
		TMDB: named.TMDB, IMDb: named.IMDb,
		Season: -1, First: -1, Last: -1,
	})
	return made, doubt
}

func (known *catalogue) seasonOf(show *title, season int) *title {
	for _, candidate := range known.childrenOf(show) {
		if candidate.Season == season {
			return candidate
		}
	}
	return known.newTitle(titleData{Kind: kindSeason, Parent: show.ID, Season: season, First: -1, Last: -1})
}
