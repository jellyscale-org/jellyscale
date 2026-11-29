package collection

import "slices"

// follow decides which title each listed video belongs to: first the rows that
// already stand for it, then the titles that follow their files, then the
// videos no row stands for, and last the films that are one.
func (known *catalogue) follow() {
	known.match()
	known.followShows()
	known.joinAll(kindShow, known.showPartners)
	known.followTitles()
	known.assign()
	known.adoptIdentifiers()
	known.joinAll(kindFilm, known.filmPartners)
	known.refreshNames()
}

// refreshNames shows each film and episode as the file added first among those
// that read it writes it.
func (known *catalogue) refreshNames() {
	for _, owner := range known.live(kindFilm, kindEpisode) {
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
		owner.Name, owner.Label = first.file.read.Name, first.file.read.Label
		known.index.add(owner)
	}
}
