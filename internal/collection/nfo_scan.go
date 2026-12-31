package collection

import (
	"context"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

// A scan records, for each listed film and show, the identifiers in the NFO
// files that apply to it. See the title_nfos table.

// maxNFOBytes is the largest NFO read; real ones are a few KiB.
const maxNFOBytes = 1 << 20

// nfoRow is one NFO as it applies to a title.
type nfoRow struct {
	location, key, token string
	nfoFile
	problem string
}

// nfoChange is what a scan writes about one NFO of a title.
type nfoChange struct {
	title   string
	row     nfoRow
	removed bool
}

// titlesWithin are the films and episodes with a listed file anywhere under each
// folder. A disc folder is under itself.
func (known *catalogue) titlesWithin() map[place]map[string]bool {
	within := map[place]map[string]bool{}
	for _, candidate := range known.rows {
		if !known.isListed(candidate) {
			continue
		}
		folder := candidate.Key
		if isVideo(folder) {
			folder = folderOf(folder)
		}
		for ; folder != ""; folder = folderOf(folder) {
			at := place{candidate.Location, folder}
			if within[at] == nil {
				within[at] = map[string]bool{}
			}
			within[at][candidate.Title] = true
		}
	}
	return within
}

// besideNFOs are the NFOs that may describe one listed file of a film, the one
// that counts first.
func besideNFOs(within map[place]map[string]bool, file *row, film string) []string {
	folder := folderOf(file.Key)
	disc := !isVideo(file.Key) // A disc folder's key is the folder.
	stem := path.Base(file.Key)
	if !disc {
		stem = strings.TrimSuffix(stem, path.Ext(stem))
	}
	names := []string{path.Join(folder, stem+".nfo")}
	// movie.nfo only says which film a folder holds when it holds one. A disc
	// folder's own counts before the one of the folder above.
	folders := []string{folder}
	if disc {
		folders = []string{file.Key, folder}
	}
	for _, folder := range folders {
		held := within[place{file.Location, folder}]
		if len(held) == 1 && held[film] {
			names = append(names, path.Join(folder, "movie.nfo"))
		}
	}
	return names
}

// nfoPlaces are the NFOs that may describe a title, grouped by the file or show
// folder they are kept with. listed is false when the scan listed none of the
// title's files, and so can't say.
func (known *catalogue) nfoPlaces(owner *title, within map[place]map[string]bool) (groups [][]place, listed bool) {
	files := known.rowsOf[owner.ID]
	if owner.Kind == kindShow {
		files = nil
		for _, episode := range known.episodesOf(owner) {
			files = append(files, known.rowsOf[episode.ID]...)
		}
	}
	var seen []place
	for _, file := range files {
		if file.file == nil {
			continue
		}
		listed = true
		var names []string
		if owner.Kind == kindFilm {
			names = besideNFOs(within, file, owner.ID)
		} else if folder, found := showFolder(file, owner); found {
			names = []string{path.Join(folder, "tvshow.nfo")}
		}
		var group []place
		for _, name := range names {
			group = append(group, place{file.Location, strings.ToLower(name)})
		}
		// The episodes of a show share its folder.
		if len(group) > 0 && !slices.Contains(seen, group[0]) {
			seen = append(seen, group[0])
			groups = append(groups, group)
		}
	}
	return groups, listed
}

// readNFOAt reads one listed NFO. problem is the file's own fault, which is
// recorded; err is the store's, which is not.
func readNFOAt(ctx context.Context, files store.Store, object store.Object, root string) (found nfoFile, problem string, err error) {
	if object.Size > maxNFOBytes {
		return nfoFile{}, "it is larger than 1 MiB", nil
	}
	if object.Size == 0 {
		return nfoFile{}, "it is empty", nil
	}
	data, err := files.ReadRange(ctx, object.Key, 0, object.Size, object.ETag)
	if err != nil {
		return nfoFile{}, "", err
	}
	found, err = readNFO(data, root)
	if err != nil {
		return nfoFile{}, "it is not well-formed XML", nil
	}
	return found, "", nil
}

// readNFOs decides what each listed film's and show's NFOs say, reading only
// those whose version changed. finish writes it. It returns the report's lines.
func (known *catalogue) readNFOs(ctx context.Context, pool *pgxpool.Pool, locations []Location) ([]string, error) {
	stored, read, err := loadNFOs(ctx, pool)
	if err != nil {
		return nil, err
	}
	files := map[string]store.Store{}
	for _, location := range locations {
		files[location.Name] = location.Files
	}
	within := known.titlesWithin()
	owners := known.live(kindFilm, kindShow)
	changes := make([][]nfoChange, len(owners))
	lines := make([]string, len(owners))
	slots := make(chan struct{}, wideReads)
	var working sync.WaitGroup
	for index, owner := range owners {
		if owner.Hidden {
			continue
		}
		groups, listed := known.nfoPlaces(owner, within)
		if !listed {
			continue
		}
		root := "movie"
		if owner.Kind == kindShow {
			root = "tvshow"
		}
		slots <- struct{}{}
		working.Go(func() {
			defer func() { <-slots }()
			var rows []nfoRow
			for _, group := range groups {
				for _, at := range group {
					object, there := known.found.nfos[at]
					if !there {
						continue
					}
					row, seen := read[place{at.location, object.Key}]
					if !seen || row.token != object.ETag {
						last := row.nfoFile
						row = nfoRow{location: at.location, key: object.Key, token: object.ETag}
						var err error
						row.nfoFile, row.problem, err = readNFOAt(ctx, files[at.location], object, root)
						if err != nil {
							// What the title has stays, and the next scan reads again.
							lines[index] = "NFO " + object.Key + " in location " + at.location +
								" could not be read: " + faultWords(err) + ". It is tried again at the next scan."
							return
						}
						// A broken file may be one being rewritten: what it last gave stays.
						if row.problem != "" {
							row.nfoFile = last
						}
					}
					rows = append(rows, row)
					if row.nfoFile != (nfoFile{}) {
						break
					}
				}
			}
			changes[index] = known.nfoChanges(owner.ID, stored[owner.ID], rows)
		})
	}
	working.Wait()
	var notes []string
	for index := range owners {
		known.nfoWrites = append(known.nfoWrites, changes[index]...)
		if lines[index] != "" {
			notes = append(notes, lines[index])
		}
	}
	return notes, ctx.Err()
}

// nfoChanges are the writes that make a title's stored NFOs those it has now. One
// in a place the scan decides nothing about stays.
func (known *catalogue) nfoChanges(title string, stored []nfoRow, now []nfoRow) []nfoChange {
	var changes []nfoChange
	for _, row := range now {
		if !slices.Contains(stored, row) {
			changes = append(changes, nfoChange{title: title, row: row})
		}
	}
	for _, old := range stored {
		kept := slices.ContainsFunc(now, func(row nfoRow) bool { return row.location == old.location && row.key == old.key })
		if !kept && known.found.inScope(old.location, old.key) {
			changes = append(changes, nfoChange{title: title, row: old, removed: true})
		}
	}
	return changes
}

// loadNFOs returns the stored NFOs by title, and by place so that an unchanged
// one is not read again.
func loadNFOs(ctx context.Context, pool *pgxpool.Pool) (map[string][]nfoRow, map[place]nfoRow, error) {
	stored, read := map[string][]nfoRow{}, map[place]nfoRow{}
	rows, err := pool.Query(ctx, `SELECT item_id::text, location, key, token, tmdb_id, imdb_id, conflicting, problem FROM title_nfos`)
	if err != nil {
		return nil, nil, err
	}
	var title string
	var row nfoRow
	_, err = pgx.ForEachRow(rows, []any{&title, &row.location, &row.key, &row.token, &row.TMDB, &row.IMDb, &row.Conflicting, &row.problem}, func() error {
		stored[title] = append(stored[title], row)
		read[place{row.location, row.key}] = row
		return nil
	})
	return stored, read, err
}

func (known *catalogue) writeNFOs(ctx context.Context, tx pgx.Tx) error {
	for _, change := range known.nfoWrites {
		row := change.row
		var err error
		if change.removed {
			_, err = tx.Exec(ctx, `DELETE FROM title_nfos WHERE item_id = $1::uuid AND location = $2 AND key = $3`,
				change.title, row.location, row.key)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO title_nfos (item_id, location, key, token, tmdb_id, imdb_id, conflicting, problem)
				VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (item_id, location, key) DO UPDATE SET token = EXCLUDED.token, tmdb_id = EXCLUDED.tmdb_id,
					imdb_id = EXCLUDED.imdb_id, conflicting = EXCLUDED.conflicting, problem = EXCLUDED.problem`,
				change.title, row.location, row.key, row.token, row.TMDB, row.IMDb, row.Conflicting, row.problem)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
