package collection

import "slices"

// follow decides which title each listed video belongs to: first the rows that
// already stand for it, then what is missing, then the titles that follow their
// files, then the videos no row stands for, and last the films that are one. It
// returns what is to become of the missing files.
func (known *catalogue) follow(confirmed []string) losses {
	known.match()
	known.deferDoubtful()
	away := known.awayLocations(confirmed)
	known.keepInPlace(away)
	// Judged before any title is renamed or joined: a file that may still be
	// there keeps its title as it is.
	decided := known.judgeMissing(confirmed, away)
	known.followShows()
	known.joinAll(kindShow, known.showPartners)
	known.followTitles()
	known.splitConflictingFilms()
	known.assign()
	known.adoptIdentifiers()
	known.joinAll(kindFilm, known.filmPartners)
	known.joinConfirmedReplacements()
	known.refreshNames()
	return decided
}

// refreshNames shows each film and episode as the file added first among those
// that read it writes it.
func (known *catalogue) refreshNames() {
	for _, owner := range known.live(kindFilm, kindEpisode) {
		if known.waits(owner) {
			continue
		}
		reading := slices.DeleteFunc(known.presentRows(known.rowsOf[owner.ID]), func(candidate *row) bool {
			return !known.readsTitle(candidate, owner)
		})
		if len(reading) == 0 {
			continue
		}
		first := slices.MinFunc(reading, byAdded)
		if first.file == nil || first.file.read.Name == owner.Name && first.file.read.Label == owner.Label {
			continue
		}
		if known.heldByGrace(owner) {
			continue
		}
		known.markSettled(owner)
		owner.Name, owner.Label = first.file.read.Name, first.file.read.Label
		known.index.add(owner)
	}
}
