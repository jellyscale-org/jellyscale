package collection

import "cmp"

// identifiersAgree says that two things name no different identifier.
func identifiersAgree(firstTMDB, firstIMDb, secondTMDB, secondIMDb string) bool {
	agree := func(first, second string) bool { return first == "" || second == "" || first == second }
	return agree(firstTMDB, secondTMDB) && agree(firstIMDb, secondIMDb)
}

func titlesAgree(first, second *title) bool {
	return identifiersAgree(first.TMDB, first.IMDb, second.TMDB, second.IMDb)
}

// only is the one value every file that names one names, else "".
func only(values []string) string {
	found := ""
	for _, value := range values {
		if value != "" && found != "" && value != found {
			return ""
		}
		if value != "" {
			found = value
		}
	}
	return found
}

// adoptIdentifiers gives each film and show the identifier its files that are
// there name, when they name one between them.
func (known *catalogue) adoptIdentifiers() {
	tmdb, imdb := map[string][]string{}, map[string][]string{}
	for _, candidate := range known.rows {
		if candidate.file == nil {
			continue
		}
		owner := known.titles[candidate.Title]
		switch owner.Kind {
		case kindFilm:
			tmdb[owner.ID] = append(tmdb[owner.ID], candidate.file.read.TMDB)
			imdb[owner.ID] = append(imdb[owner.ID], candidate.file.read.IMDb)
		case kindEpisode:
			show := known.showOf(owner)
			tmdb[show.ID] = append(tmdb[show.ID], candidate.file.read.Show.TMDB)
		}
	}
	for _, owner := range known.live(kindFilm, kindShow) {
		adoptedTMDB := cmp.Or(only(tmdb[owner.ID]), owner.TMDB)
		adoptedIMDb := cmp.Or(only(imdb[owner.ID]), owner.IMDb)
		if adoptedTMDB == owner.TMDB && adoptedIMDb == owner.IMDb || known.waits(owner) {
			continue
		}
		owner.TMDB, owner.IMDb = adoptedTMDB, adoptedIMDb
		known.index.add(owner)
	}
}
