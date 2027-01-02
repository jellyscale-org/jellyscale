package collection

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

const titleValues = `parent_id = NULLIF($3, '')::uuid, name = $4, year = NULLIF($5, 0), name_key = $6, label = $7,
	tmdb_id = NULLIF($8, ''), imdb_id = NULLIF($9, ''), season = NULLIF($10, -1), episode = NULLIF($11, -1),
	episode_last = NULLIF($12, -1), linked_to = NULLIF($13, '')::uuid, merged_into = NULLIF($14, '')::uuid,
	hidden_since = CASE WHEN $15 THEN COALESCE(hidden_since, now()) END,
	picture_location = NULLIF($16, ''), picture_key = NULLIF($17, ''), picture_version = NULLIF($18, ''),
	sort_name = $19, sort_group = $20,
	wide_location = NULLIF($21, ''), wide_key = NULLIF($22, ''), wide_version = NULLIF($23, ''),
	wide_width = NULLIF($24, 0), wide_height = NULLIF($25, 0), wide_lettering = $26, next_pictures = $27`

func writeTitle(ctx context.Context, tx pgx.Tx, changed *title) error {
	if changed.stored == nil {
		if err := insertTitle(ctx, tx, changed); err != nil {
			return err
		}
	}
	poster, wide, next, err := shownPictures(ctx, tx, changed)
	if err != nil {
		return err
	}
	var lettering *bool
	if wide.Key != "" {
		lettering = &wide.Lettering
	}
	if changed.stored != nil && (changed.Kind == kindFilm || changed.Kind == kindShow) {
		// Lock the items row first, then read chosen_by_hand in a separate
		// statement inside the same tx. Because ApplyMatch and ResetMatch also
		// lock items FOR UPDATE before committing, name, year, sort_name, and
		// sort_group are always written from one consistent decision under
		// READ COMMITTED, and a row overwritten by an older scanner self-heals.
		var curName string
		var curYear *int
		if err := tx.QueryRow(ctx, `SELECT name, year FROM items WHERE id = $1::uuid FOR UPDATE`, changed.ID).Scan(&curName, &curYear); err != nil {
			return err
		}
		var chosenByHand bool
		var manualName, localName, localizedTitle, searchName *string
		var manualYear *int
		err = tx.QueryRow(ctx, `SELECT chosen_by_hand, manual_name, manual_year, local_name, facts->>'title', search_name
			FROM title_enrichment WHERE item_id = $1::uuid`, changed.ID).Scan(&chosenByHand, &manualName, &manualYear, &localName, &localizedTitle, &searchName)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		displayName := changed.Name
		var displayYear *int
		if changed.Year != 0 {
			y := changed.Year
			displayYear = &y
		}
		nameOrYearChanged := changed.stored.Name != changed.Name || changed.stored.Year != changed.Year
		clearLocalization := false
		if chosenByHand {
			if manualName != nil && *manualName != "" {
				displayName = *manualName
				displayYear = manualYear
			} else {
				displayName = curName
				displayYear = curYear
			}
		} else if !changed.chosenByHand && localName != nil {
			localized := ""
			if localizedTitle != nil {
				localized = strings.TrimSpace(*localizedTitle)
			}
			// Only preserve/self-heal rows that are genuinely provider-localized
			// (matching search_name), never resurrecting a stale manual facts
			// title over a concurrent ResetMatch.
			if nameOrYearChanged || localized == "" || searchName == nil || Fold(localized) != *searchName {
				clearLocalization = true
			} else {
				displayName = localized
				displayYear = curYear
			}
		}
		sortName, sortGroup := sortFacts(displayName)
		if _, err := tx.Exec(ctx, `UPDATE items SET kind = $2,
				parent_id = NULLIF($3, '')::uuid,
				name = $4,
				year = $5,
				name_key = $6, label = $7,
				tmdb_id = NULLIF($8, ''), imdb_id = NULLIF($9, ''), season = NULLIF($10, -1), episode = NULLIF($11, -1),
				episode_last = NULLIF($12, -1), linked_to = NULLIF($13, '')::uuid, merged_into = NULLIF($14, '')::uuid,
				hidden_since = CASE WHEN $15 THEN COALESCE(hidden_since, now()) END,
				picture_location = NULLIF($16, ''), picture_key = NULLIF($17, ''), picture_version = NULLIF($18, ''),
				sort_name = $19, sort_group = $20,
				wide_location = NULLIF($21, ''), wide_key = NULLIF($22, ''), wide_version = NULLIF($23, ''),
				wide_width = NULLIF($24, 0), wide_height = NULLIF($25, 0), wide_lettering = $26, next_pictures = $27
			WHERE id = $1`,
			changed.ID, changed.Kind, changed.Parent, displayName, displayYear, changed.NameKey, changed.Label, changed.TMDB, changed.IMDb,
			changed.Season, changed.First, changed.Last, changed.LinkedTo, changed.MergedInto, changed.Hidden,
			poster.Location, poster.Key, poster.Version, sortName, sortGroup,
			wide.Location, wide.Key, wide.Version, wide.Width, wide.Height, lettering, next); err != nil {
			return err
		}
		if chosenByHand && nameOrYearChanged {
			if _, err := tx.Exec(ctx, `UPDATE title_enrichment SET local_name = $2, local_year = NULLIF($3, 0)
				WHERE item_id = $1::uuid AND chosen_by_hand`,
				changed.ID, changed.Name, changed.Year); err != nil {
				return err
			}
		} else if clearLocalization {
			if _, err := tx.Exec(ctx, `UPDATE title_enrichment SET local_name = NULL, local_year = NULL, search_name = NULL
				WHERE item_id = $1::uuid AND NOT chosen_by_hand`,
				changed.ID); err != nil {
				return err
			}
		}
	} else {
		var sortName, sortGroup *string
		if changed.Kind == kindFilm || changed.Kind == kindShow {
			read, group := sortFacts(changed.Name)
			sortName, sortGroup = &read, &group
		}
		if _, err := tx.Exec(ctx, "UPDATE items SET kind = $2, "+titleValues+" WHERE id = $1",
			changed.ID, changed.Kind, changed.Parent, changed.Name, changed.Year, changed.NameKey, changed.Label, changed.TMDB, changed.IMDb,
			changed.Season, changed.First, changed.Last, changed.LinkedTo, changed.MergedInto, changed.Hidden,
			poster.Location, poster.Key, poster.Version, sortName, sortGroup,
			wide.Location, wide.Key, wide.Version, wide.Width, wide.Height, lettering, next); err != nil {
			return err
		}
	}
	// Clear stale ID notices immediately when the title's IDs change, even before enrichment runs.
	if changed.stored != nil && (changed.stored.TMDB != changed.TMDB || changed.stored.IMDb != changed.IMDb) {
		_, err := tx.Exec(ctx, `UPDATE title_enrichment SET last_failure = NULL
			WHERE item_id = $1::uuid AND (last_failure = $2 OR last_failure = $3 OR last_failure LIKE $3 || ':%')`,
			changed.ID, failureConflictingIDs, failureUnknownID)
		return err
	}
	return nil
}

func insertTitle(ctx context.Context, tx pgx.Tx, added *title) error {
	// A film is added in the order it is first listed. A show's order is its
	// newest episode's, written by orderShows.
	var addedOrder int64
	if added.Kind == kindFilm {
		addedOrder = added.created
	}
	_, err := tx.Exec(ctx, "INSERT INTO items (id, kind, created, added_order) VALUES ($1, $2, $3, $4)",
		added.ID, added.Kind, added.created, addedOrder)
	return err
}

// orderShows sorts each show among the titles named by its newest listed
// episode. Only a show whose order changed is written, so that a rescan of an
// unchanged collection writes no row.
func orderShows(ctx context.Context, tx pgx.Tx, ids []string) error {
	_, err := tx.Exec(ctx, `UPDATE items s SET added_order = newest.created FROM (
			SELECT shows.id, COALESCE(max(e.created), 0) AS created FROM items shows
			LEFT JOIN items r ON r.parent_id = shows.id
			LEFT JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL
			WHERE shows.kind = 'show' AND shows.id = ANY($1::uuid[])
			GROUP BY shows.id) AS newest
		WHERE s.id = newest.id AND s.added_order <> newest.created`, ids)
	return err
}

// lineage is the titles written and those they are or were under.
func (known *catalogue) lineage(written []*title) []string {
	var ids []string
	for _, changed := range written {
		starts := []string{changed.ID}
		if changed.stored != nil {
			starts = append(starts, changed.stored.Parent)
		}
		for _, id := range starts {
			for ; id != ""; id = known.titles[id].Parent {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// seenOfIdentitySQL says whether the content in $7 has a reading with a
// fingerprint, as the copy's check sorts by it.
const seenOfIdentitySQL = `($7 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $7 AND fingerprint <> ''))`

const insertRow = `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size,
		content_identity, read_key, state, awaited, lost_since_request, lost_location, changed_scan, hidden_since, added_at, seen)
	VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), $13, CASE WHEN $9 = 'hidden' THEN now() END, $14, ` + seenOfIdentitySQL + `)`

const updateRow = `UPDATE media_sources SET item_id = $2, location = $3, store_key = $4, object_etag = $5, size = $6,
		content_identity = $7, read_key = $8, state = $9, awaited = $10, lost_since_request = $11, lost_location = NULLIF($12, ''), changed_scan = $13,
		hidden_since = CASE WHEN $9 = 'hidden' THEN COALESCE(hidden_since, now()) END, seen = ` + seenOfIdentitySQL + `
	WHERE id = $1`

func writeRow(ctx context.Context, tx pgx.Tx, scanID int64, changed *row) error {
	values := []any{changed.ID, changed.Title, changed.Location, changed.Key, changed.Token, changed.Size,
		changed.Identity, changed.ReadKey, changed.State, changed.Awaited, changed.lostSinceRequest, changed.lostLocation, scanID}
	if changed.stored == nil {
		_, err := tx.Exec(ctx, insertRow, append(values, changed.addedAt)...)
		if err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, updateRow, values...); err != nil {
			return err
		}
	}
	if changed.file == nil {
		return nil
	}
	if changed.disc {
		return attachDisc(ctx, tx, changed)
	}
	if changed.stored != nil {
		if err := detachDisc(ctx, tx, changed.ID); err != nil {
			return err
		}
	}
	// A file followed to another place was not seen there by uncheckListed.
	if changed.stored != nil && changed.stored.Token != changed.Token {
		return uncheckMoved(ctx, tx, changed.ID, changed.Token)
	}
	return nil
}

func writeNotes(ctx context.Context, tx pgx.Tx, scanID int64, lines []string) error {
	_, err := tx.Exec(ctx, `INSERT INTO scan_notes (scan_id, line)
		SELECT $1, line FROM unnest($2::text[]) WITH ORDINALITY AS given(line, position) ORDER BY position`, scanID, lines)
	return err
}

// write writes the changes in the transaction: titles before the rows that are
// theirs.
func (pending changes) write(ctx context.Context, tx pgx.Tx, scanID int64) error {
	for _, changed := range pending.titles {
		if err := writeTitle(ctx, tx, changed); err != nil {
			return err
		}
	}
	for _, changed := range pending.rows {
		if err := writeRow(ctx, tx, scanID, changed); err != nil {
			return err
		}
	}
	var lines []string
	for _, each := range pending.notes {
		lines = append(lines, each.line)
	}
	return writeNotes(ctx, tx, scanID, lines)
}

// written marks the changes as what the database holds.
func (pending changes) written() {
	for _, changed := range pending.titles {
		stored := changed.titleData
		changed.stored = &stored
	}
	for _, changed := range pending.rows {
		stored := changed.rowData
		changed.stored = &stored
	}
}

// writeBatches writes what following the files changed, each batch in its own
// transaction under the scan's lease. Links between films wait for the finish.
func (known *catalogue) writeBatches(ctx context.Context, held lease) (wrote bool, notes []string, err error) {
	batches := known.changes().batches()
	known.notes = nil
	for _, batch := range batches {
		if len(batch.titles) > 0 || len(batch.rows) > 0 {
			wrote = true
		}
		for _, n := range batch.notes {
			notes = append(notes, n.line)
		}
		err := held.transaction(ctx, func(tx pgx.Tx) error {
			if err := batch.write(ctx, tx, held.scan); err != nil {
				return err
			}
			// A scan that stops after this batch leaves its shows in order.
			return orderShows(ctx, tx, known.lineage(batch.titles))
		})
		if err != nil {
			return false, nil, err
		}
		batch.written()
	}
	return wrote, notes, nil
}
