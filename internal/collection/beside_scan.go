package collection

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// A scan lists the files beside each film from its own listing. It unchecks
// those it sees with another version before it reads anything, attaches the
// rest, and settles what is no longer there.

// uncheckBesideSQL unchecks the files beside a copy that a scan saw with
// another version than the one they were checked at, or last seen with.
// Retries start afresh for it.
const uncheckBesideSQL = `UPDATE side_files s SET checked_token = NULL, changes = s.changes + 1, seen_token = listed.token,
	reason = CASE WHEN s.seen_token IS DISTINCT FROM listed.token THEN NULL ELSE s.reason END,
	attempts = CASE WHEN s.seen_token IS DISTINCT FROM listed.token THEN 0 ELSE s.attempts END,
	retry_at = CASE WHEN s.seen_token IS DISTINCT FROM listed.token THEN NULL ELSE s.retry_at END
	FROM media_sources m, unnest($1::text[], $2::text[], $3::text[]) AS listed(key, location, token)
	WHERE s.media_source_id = m.id AND m.location = listed.location AND s.key = listed.key
		AND (s.checked_token <> listed.token OR s.checked_token IS NULL AND s.seen_token IS DISTINCT FROM listed.token)`

func uncheckListedBeside(ctx context.Context, tx pgx.Tx, files []*foundFile) (bool, error) {
	var keys, locations, tokens []string
	for _, file := range files {
		for _, beside := range file.beside {
			keys, locations, tokens = append(keys, beside.File.Key), append(locations, file.Location), append(tokens, beside.Token())
		}
	}
	tag, err := tx.Exec(ctx, uncheckBesideSQL, keys, locations, tokens)
	return tag.RowsAffected() > 0, err
}

// storedBeside is what a row holds of one file beside a copy.
type storedBeside struct {
	sourceID, key, partner, checked string
}

// besideChange attaches one listed file to its copy, or forgets one that is no
// longer there.
type besideChange func(context.Context, pgx.Tx) error

// besideChanges compares the files listed beside each listed copy with what is
// held of them. An unchanged one is not written.
func (known *catalogue) besideChanges(held []storedBeside) []besideChange {
	holding := map[string]map[string]storedBeside{}
	for _, each := range held {
		if holding[each.sourceID] == nil {
			holding[each.sourceID] = map[string]storedBeside{}
		}
		holding[each.sourceID][each.key] = each
	}
	var changes []besideChange
	for _, copied := range known.rows {
		if copied.file == nil {
			continue
		}
		before := holding[copied.ID]
		for _, listed := range copied.file.beside {
			had, was := before[listed.File.Key]
			delete(before, listed.File.Key)
			if was && had.checked == listed.Token() && had.partner == listed.Partner.Key {
				continue
			}
			changes = append(changes, func(ctx context.Context, tx pgx.Tx) error {
				return attachBeside(ctx, tx, copied.ID, listed)
			})
		}
		for _, gone := range before {
			// One that could not be read stays as it is.
			if known.found.isUntouched(copied.Location, gone.key) {
				continue
			}
			changes = append(changes, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "DELETE FROM side_files WHERE media_source_id = $1::uuid AND key = $2", gone.sourceID, gone.key)
				return err
			})
		}
	}
	return changes
}

// writeBeside brings what is held of the files beside the listed copies up to
// date, in batches under the scan's lease, once the copies are written.
func (known *catalogue) writeBeside(ctx context.Context, held lease) (bool, error) {
	rows, err := held.pool.Query(ctx, "SELECT media_source_id::text, key, partner_key, COALESCE(checked_token, '') FROM side_files")
	if err != nil {
		return false, err
	}
	stored, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found storedBeside, err error) {
		err = row.Scan(&found.sourceID, &found.key, &found.partner, &found.checked)
		return found, err
	})
	if err != nil {
		return false, err
	}
	changes := known.besideChanges(stored)
	for batch := range slices.Chunk(changes, batchFiles) {
		err := held.transaction(ctx, func(tx pgx.Tx) error {
			for _, change := range batch {
				if err := change(ctx, tx); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	return len(changes) > 0, nil
}

// unusedBesideLine says which files beside a video are past the most that are
// listed.
func unusedBesideLine(video, location string, unused int) string {
	return fmt.Sprintf("Read %s in location %s: the number of files beside it passes jellyscale's limit, so the last %d by name are not used.",
		video, location, unused)
}
