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
			if known.heldByGrace(owner) {
				break
			}
			known.markSettled(owner)
			from := firstListed(v.present)
			target := known.filmTargetByIdentifierMode(from.file.read, owner, true)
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
		folderConflict := false
		for _, candidate := range known.presentRows(known.rowsOf[owner.ID]) {
			if candidate.file == nil {
				continue
			}
			if len(candidate.file.read.ConflictTMDB) > 0 || len(candidate.file.read.ConflictIMDb) > 0 {
				folderConflict = true
				tmdbs = append(tmdbs, candidate.file.read.ConflictTMDB...)
				imdbs = append(imdbs, candidate.file.read.ConflictIMDb...)
			}
			tmdbs = append(tmdbs, candidate.file.read.TMDB)
			imdbs = append(imdbs, candidate.file.read.IMDb)
		}
		_, tmdbConflict := agreedValue(tmdbs)
		_, imdbConflict := agreedValue(imdbs)
		if !tmdbConflict && !imdbConflict {
			continue
		}
		if folderConflict {
			lines = append(lines, fmt.Sprintf("Title %s (%s) has a folder and file naming different identifiers (%s); keeping the current match. Keep one identifier.",
				owner.ID, owner.Name, formatIDs(tmdbs, imdbs)))
			continue
		}
		reason := "its files have the same bytes"
		if known.waits(owner) {
			reason = "a file of it may still be there"
		}
		lines = append(lines, fmt.Sprintf("Title %s has files naming different identifiers (%s) that were not separated because %s. Give its copies the same identifier, or replace one with a different file so they can be listed separately.",
			owner.ID, formatIDs(tmdbs, imdbs), reason))
	}
	for _, show := range known.live(kindShow) {
		var tmdbs, imdbs []string
		for _, episode := range known.episodesOf(show) {
			for _, candidate := range known.presentRows(known.rowsOf[episode.ID]) {
				if candidate.file == nil {
					continue
				}
				tmdbs = append(tmdbs, candidate.file.read.Show.TMDB)
				imdbs = append(imdbs, candidate.file.read.Show.IMDb)
			}
		}
		_, tmdbConflict := agreedValue(tmdbs)
		_, imdbConflict := agreedValue(imdbs)
		if !tmdbConflict && !imdbConflict {
			continue
		}
		lines = append(lines, fmt.Sprintf("Show %s (%s) has folders naming different identifiers (%s). Keep one identifier across the show's folders.",
			show.ID, show.Name, formatIDs(tmdbs, imdbs)))
	}
	return lines
}

// adoptIdentifiers updates each film's and show's identifiers from its present
// files. Removed identifiers are cleared only once every present file of the
// title was read this scan without conflict.
func (known *catalogue) adoptIdentifiers() {
	tmdb, imdb := map[string][]string{}, map[string][]string{}
	hasPresent, allRead := map[string]bool{}, map[string]bool{}
	for _, candidate := range known.rows {
		owner := known.titles[candidate.Title]
		isFilm := owner.Kind == kindFilm
		if owner.Kind == kindEpisode {
			owner = known.showOf(owner)
		} else if !isFilm {
			continue
		}
		if !known.isPresent(candidate) {
			continue
		}
		if !hasPresent[owner.ID] {
			hasPresent[owner.ID] = true
			allRead[owner.ID] = true
		}
		if candidate.file == nil {
			allRead[owner.ID] = false
			continue
		}
		if isFilm {
			if len(candidate.file.read.ConflictTMDB) > 0 {
				tmdb[owner.ID] = append(tmdb[owner.ID], candidate.file.read.ConflictTMDB...)
			} else {
				tmdb[owner.ID] = append(tmdb[owner.ID], candidate.file.read.TMDB)
			}
			if len(candidate.file.read.ConflictIMDb) > 0 {
				imdb[owner.ID] = append(imdb[owner.ID], candidate.file.read.ConflictIMDb...)
			} else {
				imdb[owner.ID] = append(imdb[owner.ID], candidate.file.read.IMDb)
			}
		} else {
			tmdb[owner.ID] = append(tmdb[owner.ID], candidate.file.read.Show.TMDB)
			imdb[owner.ID] = append(imdb[owner.ID], candidate.file.read.Show.IMDb)
		}
	}
	for _, owner := range known.live(kindFilm, kindShow) {
		if !hasPresent[owner.ID] || known.waits(owner) {
			continue
		}
		tmdbVal, tmdbConflict := agreedValue(tmdb[owner.ID])
		imdbVal, imdbConflict := agreedValue(imdb[owner.ID])
		adoptedTMDB, adoptedIMDb := owner.TMDB, owner.IMDb
		if !tmdbConflict && (tmdbVal != "" || allRead[owner.ID]) {
			adoptedTMDB = tmdbVal
		}
		if !imdbConflict && (imdbVal != "" || allRead[owner.ID]) {
			adoptedIMDb = imdbVal
		}
		if adoptedTMDB == owner.TMDB && adoptedIMDb == owner.IMDb {
			continue
		}
		if known.heldByGrace(owner) {
			continue
		}
		known.markSettled(owner)
		owner.TMDB, owner.IMDb = adoptedTMDB, adoptedIMDb
		known.index.add(owner)
	}
}
