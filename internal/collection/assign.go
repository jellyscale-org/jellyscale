package collection

import "slices"

const sameNameOrNumber = "more than one title has its name or episode number"

func otherFilm(other *title) string { return "its identifier names another film than " + other.Name }

func noYear(other *title) string {
	return "its name matches " + other.Name + ", but one of them has no year"
}

// assign lists each video that no row stands for: under a title its identifier
// or its name gives, else under a new one.
func (known *catalogue) assign() {
	for _, file := range known.unmatched() {
		if file.read.Kind == kindFilm {
			known.newRow(file, known.filmFor(file).ID)
			continue
		}
		known.newRow(file, known.episodeFor(file).ID)
	}
}

// filmByIdentifier is the one film the video's identifier names, of its label.
func (known *catalogue) filmByIdentifier(read reading) *title {
	var entries []string
	if read.TMDB != "" {
		entries = append(entries, identifierEntry(kindFilm, "tmdb", read.TMDB))
	}
	if read.IMDb != "" {
		entries = append(entries, identifierEntry(kindFilm, "imdb", read.IMDb))
	}
	named := slices.DeleteFunc(known.index.find(entries...), func(candidate *title) bool {
		return candidate.Label != read.Label || !identifiersAgree(candidate.TMDB, candidate.IMDb, read.TMDB, read.IMDb)
	})
	if len(named) != 1 {
		return nil
	}
	return named[0]
}

func (known *catalogue) filmFor(file *foundFile) *title {
	read := file.read
	if named := known.filmByIdentifier(read); named != nil {
		return named
	}
	same := known.index.find(read.key())
	if len(same) == 1 && read.Year != 0 && identifiersAgree(same[0].TMDB, same[0].IMDb, read.TMDB, read.IMDb) {
		return same[0]
	}
	reason := known.filmDoubt(file, same)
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
	show, showDoubt := known.showFor(read.Show)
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
