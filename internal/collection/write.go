package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
)

const titleValues = `parent_id = NULLIF($3, '')::uuid, name = $4, year = NULLIF($5, 0), name_key = $6, label = $7,
	tmdb_id = NULLIF($8, ''), imdb_id = NULLIF($9, ''), season = NULLIF($10, -1), episode = NULLIF($11, -1),
	episode_last = NULLIF($12, -1), linked_to = NULLIF($13, '')::uuid, merged_into = NULLIF($14, '')::uuid,
	hidden_since = CASE WHEN $15 THEN COALESCE(hidden_since, now()) END,
	picture_location = NULLIF($16, ''), picture_key = NULLIF($17, ''), picture_version = NULLIF($18, '')`

func writeTitle(ctx context.Context, tx pgx.Tx, changed *title) error {
	if changed.stored == nil {
		if _, err := tx.Exec(ctx, "INSERT INTO items (id, kind, created) VALUES ($1, $2, $3)", changed.ID, changed.Kind, changed.created); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "UPDATE items SET kind = $2, "+titleValues+" WHERE id = $1",
		changed.ID, changed.Kind, changed.Parent, changed.Name, changed.Year, changed.NameKey, changed.Label, changed.TMDB, changed.IMDb,
		changed.Season, changed.First, changed.Last, changed.LinkedTo, changed.MergedInto, changed.Hidden,
		changed.PictureLocation, changed.PictureKey, changed.PictureVersion)
	return err
}

// seenOfIdentitySQL says whether the content in $7 has a reading with a
// fingerprint, as the copy's check sorts by it.
const seenOfIdentitySQL = `($7 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $7 AND fingerprint <> ''))`

const insertRow = `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size,
		content_identity, read_key, state, awaited, changed_scan, hidden_since, added_at, seen)
	VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $9, $10, $11, CASE WHEN $9 = 'hidden' THEN now() END, $12, ` + seenOfIdentitySQL + `)`

const updateRow = `UPDATE media_sources SET item_id = $2, location = $3, store_key = $4, object_etag = $5, size = $6,
		content_identity = $7, read_key = $8, state = $9, awaited = $10, changed_scan = $11,
		hidden_since = CASE WHEN $9 = 'hidden' THEN COALESCE(hidden_since, now()) END, seen = ` + seenOfIdentitySQL + `
	WHERE id = $1`

func writeRow(ctx context.Context, tx pgx.Tx, scanID int64, changed *row) error {
	values := []any{changed.ID, changed.Title, changed.Location, changed.Key, changed.Token, changed.Size,
		changed.Identity, changed.ReadKey, changed.State, changed.Awaited, scanID}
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
func (known *catalogue) writeBatches(ctx context.Context, held lease) error {
	batches := known.changes().batches()
	known.notes = nil
	for _, batch := range batches {
		err := held.transaction(ctx, func(tx pgx.Tx) error { return batch.write(ctx, tx, held.scan) })
		if err != nil {
			return err
		}
		batch.written()
	}
	return nil
}
