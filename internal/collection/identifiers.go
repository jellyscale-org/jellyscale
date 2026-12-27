package collection

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// identifiersAgree says that two things name no different identifier.
func identifiersAgree(firstTMDB, firstIMDb, secondTMDB, secondIMDb string) bool {
	agree := func(first, second string) bool { return first == "" || second == "" || first == second }
	return agree(firstTMDB, secondTMDB) && agree(firstIMDb, secondIMDb)
}

func titlesAgree(first, second *title) bool {
	return identifiersAgree(first.TMDB, first.IMDb, second.TMDB, second.IMDb)
}

// agreedValue returns the one non-empty value in values, "" if none, and
// conflict when two non-empty entries disagree.
func agreedValue(values []string) (value string, conflict bool) {
	for _, entry := range values {
		if entry == "" {
			continue
		}
		if value != "" && value != entry {
			return "", true
		}
		value = entry
	}
	return value, false
}

// only is the one value every file that names one names, else "".
func only(values []string) string {
	value, conflict := agreedValue(values)
	if conflict {
		return ""
	}
	return value
}

// versionIDs summarizes the identifiers named by a version's present files.
type versionIDs struct {
	rows     []*row
	present  []*row
	tmdb     string
	imdb     string
	conflict bool
}

func readVersionIDs(version, present []*row) versionIDs {
	var tmdbs, imdbs []string
	for _, candidate := range present {
		if candidate.file == nil {
			continue
		}
		tmdbs = append(tmdbs, candidate.file.read.TMDB)
		imdbs = append(imdbs, candidate.file.read.IMDb)
	}
	tmdb, tmdbConflict := agreedValue(tmdbs)
	imdb, imdbConflict := agreedValue(imdbs)
	return versionIDs{
		rows:     version,
		present:  present,
		tmdb:     tmdb,
		imdb:     imdb,
		conflict: tmdbConflict || imdbConflict,
	}
}

// splitConflictingFilms separates distinct versions of one film whose files
// name different identifiers in the same scan. Identical copies (one version)
// and titles waiting on a file that may still be there are left together and
// reported by conflictingIdentifiers.
func (known *catalogue) splitConflictingFilms() {
	for _, owner := range known.live(kindFilm) {
		if known.waits(owner) {
			continue
		}
		var versions []versionIDs
		for _, version := range versionsOf(known.rowsOf[owner.ID]) {
			present := known.presentRows(version)
			if len(present) == 0 {
				continue
			}
			versions = append(versions, readVersionIDs(version, present))
		}
		if len(versions) < 2 {
			continue
		}
		// Keep the earliest clean version naming an identifier that agrees with
		// the stored title, else the earliest clean agreeing version, else the
		// earliest version overall.
		keeper := -1
		for i, v := range versions {
			if !v.conflict && (v.tmdb != "" || v.imdb != "") && identifiersAgree(owner.TMDB, owner.IMDb, v.tmdb, v.imdb) {
				keeper = i
				break
			}
		}
		if keeper < 0 {
			for i, v := range versions {
				if !v.conflict && identifiersAgree(owner.TMDB, owner.IMDb, v.tmdb, v.imdb) {
					keeper = i
					break
				}
			}
		}
		if keeper < 0 {
			keeper = 0
		}
		keep := versions[keeper]
		if keep.conflict {
			continue
		}
		keepTMDB, keepIMDb := keep.tmdb, keep.imdb
		for i, v := range versions {
			if i == keeper || v.conflict || firstListed(v.present) == nil {
				continue
			}
			if identifiersAgree(keepTMDB, keepIMDb, v.tmdb, v.imdb) {
				keepTMDB = cmp.Or(keepTMDB, v.tmdb)
				keepIMDb = cmp.Or(keepIMDb, v.imdb)
				continue
			}
			from := firstListed(v.present)
			target := known.filmTargetByIdentifier(from.file.read, owner)
			if target == nil {
				read := from.file.read
				target = known.newTitle(titleData{
					Kind: kindFilm, Name: read.Name, Year: read.Year, NameKey: read.key(), Label: read.Label,
					TMDB: cmp.Or(v.tmdb, read.TMDB), IMDb: cmp.Or(v.imdb, read.IMDb), Season: -1, First: -1, Last: -1,
				})
			}
			for _, leaving := range v.rows {
				known.moveRow(leaving, target.ID)
			}
			slices.SortFunc(v.present, func(first, second *row) int { return strings.Compare(first.Key, second.Key) })
			for _, moved := range v.present {
				known.note(target.ID, splitLine(moved, owner.ID, target.ID))
			}
		}
	}
}

func formatIDs(tmdbs, imdbs []string) string {
	var ids []string
	for _, id := range tmdbs {
		if id != "" {
			ids = append(ids, "tmdb-"+id)
		}
	}
	for _, id := range imdbs {
		if id != "" {
			ids = append(ids, "imdb-"+id)
		}
	}
	slices.Sort(ids)
	return strings.Join(slices.Compact(ids), ", ")
}

// conflictingIdentifiers reports films whose present files still name
// disagreeing identifiers because identical copies or a file that may still be
// there prevent separating them.
func (known *catalogue) conflictingIdentifiers() []string {
	var lines []string
	for _, owner := range known.live(kindFilm) {
		var tmdbs, imdbs []string
		for _, candidate := range known.presentRows(known.rowsOf[owner.ID]) {
			if candidate.file == nil {
				continue
			}
			tmdbs = append(tmdbs, candidate.file.read.TMDB)
			imdbs = append(imdbs, candidate.file.read.IMDb)
		}
		_, tmdbConflict := agreedValue(tmdbs)
		_, imdbConflict := agreedValue(imdbs)
		if !tmdbConflict && !imdbConflict {
			continue
		}
		reason := "its files have the same bytes"
		if known.waits(owner) {
			reason = "a file of it may still be there"
		}
		lines = append(lines, fmt.Sprintf("Title %s has files naming different identifiers (%s) that were not separated because %s. Give its copies the same identifier, or replace one with a different file so they can be listed separately.",
			owner.ID, formatIDs(tmdbs, imdbs), reason))
	}
	return lines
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
