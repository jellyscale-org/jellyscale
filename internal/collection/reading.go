package collection

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

const (
	kindFilm    = "film"
	kindShow    = "show"
	kindSeason  = "season"
	kindEpisode = "episode"
)

// showName is the show an episode's file belongs to, as its names say it.
type showName struct {
	Name string
	Year int
	TMDB string // Only a show folder's: an episode file's identifier is not used.
	IMDb string // Only a show folder's: an episode file's identifier is not used.
}

// reading is what a video's names say it is.
type reading struct {
	Kind         string // film or episode
	Name         string // The film's name, or the episode's title.
	Year         int
	Label        string
	TMDB         string   // A film's.
	IMDb         string   // A film's.
	ConflictTMDB []string // Conflicting TMDB IDs between a film's folder and file.
	ConflictIMDb []string // Conflicting IMDb IDs between a film's folder and file.

	Show                showName // An episode's, as are the rest.
	Season, First, Last int
}

// nameKey is what a film or a show is matched by.
func nameKey(kind, name string, year int, label string) string {
	if label != "" {
		label = fold(label)
	}
	return fmt.Sprintf("%s|%s|%d|%s", kind, fold(name), year, label)
}

func showKey(name string, year int) string { return nameKey(kindShow, name, year, "") }

func episodeKey(show string, season, first, last int) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d", kindEpisode, show, season, first, last)
}

// showKeyOf is the part of an episode's key that names its show.
func showKeyOf(key string) string {
	parts := strings.Split(strings.TrimPrefix(key, kindEpisode+"|"), "|")
	return strings.Join(parts[:max(len(parts)-3, 0)], "|")
}

// key is what a file's name reads, as a file's row stores it.
func (read reading) key() string {
	if read.Kind == kindFilm {
		return nameKey(kindFilm, read.Name, read.Year, read.Label)
	}
	return episodeKey(showKey(read.Show.Name, read.Show.Year), read.Season, read.First, read.Last)
}

// folderOf is the folder of a key, "" for one at a location's root.
func folderOf(key string) string {
	if folder := path.Dir(key); folder != "." {
		return folder
	}
	return ""
}

// baseOf is the last part of a folder's key, "" for a location's root.
func baseOf(folder string) string {
	if folder == "" {
		return ""
	}
	return path.Base(folder)
}

// stemOf is a video's name without its extension. A disc folder's is its name.
func stemOf(found video) string {
	name := path.Base(found.Key)
	if !found.Disc || strings.EqualFold(path.Ext(name), ".iso") {
		name = strings.TrimSuffix(name, path.Ext(name))
	}
	return name
}

func readFilm(parsed titleName) reading {
	return reading{Kind: kindFilm, Name: parsed.Name, Year: parsed.Year, Label: parsed.Label, TMDB: parsed.TMDB, IMDb: parsed.IMDb}
}

// mergeFolderIDs inherits TMDB and IMDb identifiers separately from ancestor
// folders that name this film (skipping generic subfolders like "4K"). When a
// folder and file disagree on the same kind of ID, neither is picked silently.
func mergeFolderIDs(read reading, folder string) reading {
	for dir := folder; dir != ""; dir = folderOf(dir) {
		parsed := parseName(baseOf(dir))
		if parsed.TMDB == "" && parsed.IMDb == "" {
			continue
		}
		if parsed.Name != "" && fold(parsed.Name) != fold(read.Name) {
			continue
		}
		if parsed.TMDB != "" {
			switch {
			case len(read.ConflictTMDB) > 0:
				read.ConflictTMDB = append(read.ConflictTMDB, parsed.TMDB)
			case read.TMDB == "":
				read.TMDB = parsed.TMDB
			case read.TMDB != parsed.TMDB:
				read.ConflictTMDB = []string{read.TMDB, parsed.TMDB}
				read.TMDB = ""
			}
		}
		if parsed.IMDb != "" {
			switch {
			case len(read.ConflictIMDb) > 0:
				read.ConflictIMDb = append(read.ConflictIMDb, parsed.IMDb)
			case read.IMDb == "":
				read.IMDb = parsed.IMDb
			case read.IMDb != parsed.IMDb:
				read.ConflictIMDb = []string{read.IMDb, parsed.IMDb}
				read.IMDb = ""
			}
		}
	}
	return read
}

// readVideo reads a video by its names. alone says that it is its folder's only
// video, and readBefore what the rows at its place read. reason says why one that
// is neither a film nor an episode is not listed.
func readVideo(found video, alone bool, readBefore []string) (read reading, reason string) {
	stem, folder := stemOf(found), folderOf(found.Key)
	if found.Disc {
		return readFilm(parseName(stem)), ""
	}
	if code, ok := codeOf(stem, baseOf(folder)); ok {
		return readEpisode(stem, folder, code)
	}
	if _, inSeason := seasonOfFolder(baseOf(folder)); inSeason {
		return reading{}, "its name gives no episode number"
	}
	own := parseName(stem)
	if folder == "" {
		return readFilm(own), ""
	}
	named := parseName(baseOf(folder))
	// A film sitting alone in its own named film folder takes the folder's
	// clean title when the file has no year or the same year, so a release-tagged
	// or original-language filename does not override it. Once the folder has
	// named a file it goes on naming it, whatever is added beside it: what a
	// file reads must not turn on its neighbours.
	if named.Name == "" || named.Year == 0 || (own.Year != 0 && own.Year != named.Year) {
		return mergeFolderIDs(readFilm(own), folder), ""
	}
	if named.Label == "" && own.Label != "" {
		named.Label = own.Label
	}
	var conflictTMDB, conflictIMDb []string
	if own.TMDB != "" && named.TMDB != "" && own.TMDB != named.TMDB {
		conflictTMDB = []string{own.TMDB, named.TMDB}
		named.TMDB = ""
	} else if own.TMDB != "" {
		named.TMDB = own.TMDB
	}
	if own.IMDb != "" && named.IMDb != "" && own.IMDb != named.IMDb {
		conflictIMDb = []string{own.IMDb, named.IMDb}
		named.IMDb = ""
	} else if own.IMDb != "" {
		named.IMDb = own.IMDb
	}
	byFolder := readFilm(named)
	byFolder.ConflictTMDB = conflictTMDB
	byFolder.ConflictIMDb = conflictIMDb
	if !alone && !slices.Contains(readBefore, byFolder.key()) {
		return mergeFolderIDs(readFilm(own), folder), ""
	}
	return mergeFolderIDs(byFolder, folderOf(folder)), ""
}

func readEpisode(stem, folder string, code episodeCode) (reading, string) {
	read := reading{Kind: kindEpisode, Season: code.Season, First: code.First, Last: code.Last}
	read.Name = episodeTitle(stem[code.End:])
	if code.Last > code.First {
		read.Label = fmt.Sprintf("%d-%d", code.First, code.Last)
	}
	read.Show = showOfEpisode(stem, folder, code)
	if read.Show.Name == "" {
		return reading{}, "its name gives no show"
	}
	return read, ""
}

// showOfEpisode names the show from the folder above the season folder, else
// from the name before the code (inheriting year and IDs from a flat show
// folder of the same name), else from the file's folder.
func showOfEpisode(stem, folder string, code episodeCode) showName {
	fromFolder := func(name string) showName {
		parsed := parseName(name)
		return showName{Name: parsed.Name, Year: parsed.Year, TMDB: parsed.TMDB, IMDb: parsed.IMDb}
	}
	_, inSeason := seasonOfFolder(baseOf(folder))
	if above := folderOf(folder); inSeason && above != "" {
		return fromFolder(baseOf(above))
	}
	before := parseName(stem[:code.Start])
	if before.Name != "" {
		var tmdb, imdb string
		if !inSeason && folder != "" {
			parent := parseName(baseOf(folder))
			if parent.Name != "" && fold(parent.Name) == fold(before.Name) {
				if before.Year == 0 {
					before.Year = parent.Year
				}
				tmdb, imdb = parent.TMDB, parent.IMDb
			}
		}
		return showName{Name: before.Name, Year: before.Year, TMDB: tmdb, IMDb: imdb}
	}
	if inSeason {
		return showName{}
	}
	return fromFolder(baseOf(folder))
}
