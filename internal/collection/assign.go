package collection

import (
	"fmt"
	"slices"
	"strings"
)

const sameNameOrNumber = "more than one title has its name or episode number"

func otherFilm(other *title) string { return "its identifier names another film than " + other.Name }

func noYear(other *title) string {
	return "its name matches " + other.Name + ", but one of them has no year"
}

// assign lists each video that no row stands for: under a title its identifier
// or its name gives, else under a new one. Exact name-and-year ID matches run
// first, then same-name replacements of confirmed-gone titles (ID-less exact
// name+year or same-name matching-ID), then everything else, so file name sort
// order never lets a mistyped ID take a replaced film.
func (known *catalogue) assign() {
	var exact, sameNameGone, rest []*foundFile
	for _, file := range known.unmatched() {
		if known.scheduled && file.doubt != "" && known.hasHolder(file) {
			known.deferred = true
			known.note("", fmt.Sprintf("Skipped %s in location %s for now: %s. A scheduled scan waits in case a move, rename, or swap is still in progress.", file.Key, file.Location, file.doubt))
			continue
		}
		switch {
		case file.read.Kind == kindFilm && known.filmTargetByIdentifierMode(file.read, nil, true) != nil:
			exact = append(exact, file)
		case file.read.Kind == kindFilm && known.hasSameNameGoneMatch(file.read):
			sameNameGone = append(sameNameGone, file)
		default:
			rest = append(rest, file)
		}
	}
	for _, batch := range [][]*foundFile{exact, sameNameGone, rest} {
		for _, file := range batch {
			if file.read.Kind == kindFilm {
				known.newRow(file, known.filmFor(file).ID)
				continue
			}
			known.newRow(file, known.episodeFor(file).ID)
		}
	}
}

func (known *catalogue) hasSameNameGoneMatch(read reading) bool {
	if read.Year != 0 {
		candidates := known.activeNamesakes(known.index.find(read.key()))
		if len(candidates) == 1 && known.titleIdentifiersAgree(candidates[0], read.TMDB, read.IMDb) && known.isGone(candidates[0]) {
			return true
		}
	}
	var entries []string
	if read.TMDB != "" {
		entries = append(entries, identifierEntry(kindFilm, "tmdb", read.TMDB))
	}
	if read.IMDb != "" {
		entries = append(entries, identifierEntry(kindFilm, "imdb", read.IMDb))
	}
	if len(entries) == 0 {
		return false
	}
	folded := fold(read.Name)
	for _, candidate := range known.index.find(entries...) {
		if candidate.Label == read.Label && fold(candidate.Name) == folded &&
			identifiersAgree(candidate.TMDB, candidate.IMDb, read.TMDB, read.IMDb) && known.isGone(candidate) {
			return true
		}
	}
	return false
}

// filmTargetByIdentifier is the one film other than exclude that the video's
// identifier names: preferring an exact name, year and label match, else a
// confirmed-gone title of the same label with agreeing identifiers.
func (known *catalogue) filmTargetByIdentifier(read reading, exclude *title) *title {
	if exact := known.filmTargetByIdentifierMode(read, exclude, true); exact != nil {
		return exact
	}
	return known.filmTargetByIdentifierMode(read, exclude, false)
}

func (known *catalogue) filmTargetByIdentifierMode(read reading, exclude *title, exactOnly bool) *title {
	var entries []string
	if read.TMDB != "" {
		entries = append(entries, identifierEntry(kindFilm, "tmdb", read.TMDB))
	}
	if read.IMDb != "" {
		entries = append(entries, identifierEntry(kindFilm, "imdb", read.IMDb))
	}
	readKey := read.key()
	named := slices.DeleteFunc(known.index.find(entries...), func(candidate *title) bool {
		if candidate == exclude || candidate.Label != read.Label || !identifiersAgree(candidate.TMDB, candidate.IMDb, read.TMDB, read.IMDb) {
			return true
		}
		if exactOnly {
			return candidate.NameKey != readKey
		}
		// Reject cross-name/year filing while the existing title still has a
		// present file; allow replacing a confirmed-gone title by its ID.
		return candidate.NameKey != readKey && !known.isGone(candidate)
	})
	if len(named) != 1 {
		return nil
	}
	return named[0]
}

// baseFilmKey returns the name-and-year prefix of a film key (without its
// label), and reports whether it carries a non-zero year.
func baseFilmKey(key string) (string, bool) {
	if !strings.HasPrefix(key, kindFilm+"|") {
		return "", false
	}
	parts := strings.Split(key, "|")
	if len(parts) != 4 || parts[2] == "0" {
		return "", false
	}
	return strings.Join(parts[:3], "|") + "|", true
}

// ownFilmFolders returns every ancestor folder below the location root whose
// name matches the film's name and year (ignoring any cut or edition label).
// Shared folders such as a location root or a genre folder do not count.
func ownFilmFolders(location, key string, disc bool, readKey string) []place {
	want, ok := baseFilmKey(readKey)
	if !ok {
		return nil
	}
	folder := folderOf(key)
	if disc {
		folder = key
	}
	var folders []place
	for folder != "" {
		parsed := parseName(baseOf(folder))
		if parsed.Year != 0 && nameKey(kindFilm, parsed.Name, parsed.Year, "") == want {
			folders = append(folders, place{location, folder})
		}
		folder = folderOf(folder)
	}
	return folders
}

func (known *catalogue) titleOwnFilmFolders(owner *title) []place {
	var folders []place
	for _, r := range known.rowsOf[owner.ID] {
		// Waiting/held files still count for own-folder matching so a copy or
		// replacement inside the same film folder stays with the title.
		if !known.isPresent(r) && !r.mayStillBeThere || r.ReadKey != owner.NameKey {
			continue
		}
		folders = append(folders, ownFilmFolders(r.Location, r.Key, !isVideo(r.Key), r.ReadKey)...)
	}
	return folders
}

func (known *catalogue) shareOwnFilmFolder(first, second *title) bool {
	folders := known.titleOwnFilmFolders(first)
	if len(folders) == 0 {
		return false
	}
	for _, other := range known.titleOwnFilmFolders(second) {
		if slices.Contains(folders, other) {
			return true
		}
	}
	return false
}

// titleIdentifiersAgree checks that neither title's stored identifiers nor
// any identifier read from its present files this scan disagrees with (tmdb, imdb).
func (known *catalogue) titleIdentifiersAgree(candidate *title, tmdb, imdb string) bool {
	if !identifiersAgree(candidate.TMDB, candidate.IMDb, tmdb, imdb) {
		return false
	}
	for _, r := range known.presentRows(known.rowsOf[candidate.ID]) {
		if r.file != nil && !identifiersAgree(r.file.read.TMDB, r.file.read.IMDb, tmdb, imdb) {
			return false
		}
	}
	return true
}

// filmInOwnFolder is the one film other than exclude with a present or waiting
// file in the same own film folder as file, with agreeing identifiers and label.
func (known *catalogue) filmInOwnFolder(file *foundFile, exclude *title) *title {
	read := file.read
	readKey := read.key()
	folders := ownFilmFolders(file.Location, file.Key, file.Disc, readKey)
	if len(folders) == 0 {
		return nil
	}
	var matched []*title
	for _, candidate := range known.index.find(readKey) {
		if candidate == exclude || candidate.Label != read.Label || !known.titleIdentifiersAgree(candidate, read.TMDB, read.IMDb) {
			continue
		}
		if slices.ContainsFunc(known.titleOwnFilmFolders(candidate), func(f place) bool { return slices.Contains(folders, f) }) {
			matched = append(matched, candidate)
		}
	}
	if len(matched) != 1 {
		return nil
	}
	return matched[0]
}

// isGone says whether every file of a title is confirmed gone: none is present
// and none may still be in an unreachable, held or unreadable place.
func (known *catalogue) isGone(candidate *title) bool {
	return len(known.presentRows(known.rowsOf[candidate.ID])) == 0 && !known.waits(candidate)
}

// allRowsSuperseded says whether every row of candidate is gone and at least
// one of its paths now lists another file in this scan (for example an
// unfinished copy replaced by the finished file).
func (known *catalogue) allRowsSuperseded(candidate *title) bool {
	rows := known.rowsOf[candidate.ID]
	if len(rows) == 0 || !known.isGone(candidate) {
		return false
	}
	for _, r := range rows {
		if known.listedPaths[place{r.Location, r.Key}] {
			return true
		}
	}
	return false
}

// activeNamesakes filters same to titles that were not already hidden before
// this scan and were not superseded at their own path. If none remain, it
// returns same so a lone hidden namesake is still continued.
func (known *catalogue) activeNamesakes(same []*title) []*title {
	active := slices.DeleteFunc(slices.Clone(same), func(candidate *title) bool {
		return candidate.wasHidden || known.allRowsSuperseded(candidate)
	})
	if len(active) == 0 {
		return same
	}
	return active
}

func (known *catalogue) filmFor(file *foundFile) *title {
	return known.filmForExcluding(file, nil)
}

func (known *catalogue) filmForExcluding(file *foundFile, exclude *title) *title {
	read := file.read
	if named := known.filmTargetByIdentifier(read, exclude); named != nil {
		return named
	}
	if file.doubt == "" && file.Identity != "" {
		holders := slices.DeleteFunc(known.holders(file.Identity, kindFilm), func(candidate *title) bool { return candidate == exclude })
		if len(holders) == 1 && holders[0].NameKey == read.key() && known.titleIdentifiersAgree(holders[0], read.TMDB, read.IMDb) {
			return holders[0]
		}
	}
	if file.doubt == "" {
		if folder := known.filmInOwnFolder(file, exclude); folder != nil {
			return folder
		}
	}
	same := slices.DeleteFunc(known.index.find(read.key()), func(candidate *title) bool { return candidate == exclude })
	candidates := known.activeNamesakes(same)
	if file.doubt == "" && len(candidates) == 1 && read.Year != 0 && known.titleIdentifiersAgree(candidates[0], read.TMDB, read.IMDb) && known.isGone(candidates[0]) {
		return candidates[0]
	}
	reason := known.filmDoubt(file, candidates)
	made := known.newTitle(titleData{
		Kind: kindFilm, Name: read.Name, Year: read.Year, NameKey: read.key(), Label: read.Label,
		TMDB: read.TMDB, IMDb: read.IMDb, Season: -1, First: -1, Last: -1,
	})
	known.reportNew(file, made, reason)
	if read.Year == 0 {
		known.note(made.ID, "Named without a year: "+file.Key+". It is listed by its name alone.")
	}
	return made
}

// filmDoubt says why a new film may be one the collection already has.
func (known *catalogue) filmDoubt(file *foundFile, same []*title) string {
	read := file.read
	switch {
	case file.doubt != "":
		return file.doubt
	case len(same) == 1 && !identifiersAgree(same[0].TMDB, same[0].IMDb, read.TMDB, read.IMDb):
		return otherFilm(same[0])
	case len(same) == 1 && read.Year != 0:
		return "another title has its name and year"
	case len(same) > 1:
		return sameNameOrNumber
	}
	for _, other := range known.index.find(filmNameEntry(read.Name, read.Label)) {
		if read.Year == 0 || other.Year == 0 {
			return noYear(other)
		}
	}
	return ""
}

// episodeFor is the listed episode of the video's show and numbers if there is
// just one, else the hidden one if there is just one, else a new episode.
func (known *catalogue) episodeFor(file *foundFile) *title {
	read := file.read
	show := known.showForFolder(file.Location, file.Key, read.Show)
	var showDoubt string
	if show == nil {
		show, showDoubt = known.showFor(read.Show)
	}
	season := known.seasonOf(show, read.Season)
	same := known.index.find(numberEntry(season.ID, read.First, read.Last))
	listed := slices.DeleteFunc(slices.Clone(same), func(candidate *title) bool { return candidate.Hidden })
	switch {
	case len(listed) == 1:
		return listed[0]
	case len(listed) == 0 && len(same) == 1:
		return same[0]
	}
	reason := file.doubt
	if reason == "" && len(same) > 0 {
		reason = sameNameOrNumber
	}
	if reason == "" {
		reason = showDoubt
	}
	made := known.newEpisode(season, read)
	known.reportNew(file, made, reason)
	return made
}

func (known *catalogue) newEpisode(season *title, read reading) *title {
	return known.newTitle(titleData{
		Kind: kindEpisode, Parent: season.ID, Name: read.Name, Label: read.Label,
		Season: read.Season, First: read.First, Last: read.Last,
	})
}

func (known *catalogue) reportNew(file *foundFile, made *title, reason string) {
	if reason == "" {
		return
	}
	known.unsure++
	known.note(made.ID, "Not sure of "+file.Key+" in location "+file.Location+": "+reason+". It is listed as a new title, "+made.ID+".")
}
