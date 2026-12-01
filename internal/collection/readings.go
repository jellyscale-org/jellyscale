package collection

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// attachDisc gives a disc image or folder its reading, of a kind that can't be
// read yet. Nothing of it is read, so it is checked at once.
func attachDisc(ctx context.Context, tx pgx.Tx, changed *row) error {
	_, err := tx.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state)
		VALUES ($1, 'video', $2, $3, 'unsupported') ON CONFLICT DO NOTHING`, uuid.NewString(), changed.ID, changed.Token)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE media_sources m SET reading_id = r.id, checked_token = r.token, seen_token = r.token,
			changes = m.changes + 1, reason = NULL, attempts = 0, retry_at = NULL
		FROM readings r WHERE m.id = $1::uuid AND r.content_identity = '' AND r.kind = 'video'
			AND r.media_source_id = m.id AND r.token = $2`, changed.ID, changed.Token)
	return err
}

// detachDisc takes a disc's reading off a row that is now a plain video, one
// that followed the same bytes. It is checked as a new copy is: nothing ever
// checks a copy of a kind that can't be read.
func detachDisc(ctx context.Context, tx pgx.Tx, mediaSourceID string) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources m SET reading_id = NULL, checked_token = NULL, changes = m.changes + 1,
			reason = NULL, attempts = 0, retry_at = NULL
		FROM readings r WHERE m.id = $1::uuid AND r.id = m.reading_id AND r.state = 'unsupported'`, mediaSourceID)
	return err
}

// makeDue makes a reading due for a new version of a file, unless an attempt
// holds it. A failure that may have been the file's is forgotten, so the film
// is read afresh; one of our limits waits for the limit to be raised. It
// returns the reading's state.
func makeDue(ctx context.Context, tx pgx.Tx, readingID, state string) (string, error) {
	const forgotten = `(state = 'failed' AND reason IN ('not-a-video', 'no-picture', 'read-failed'))`
	rows, err := tx.Query(ctx, `UPDATE readings SET
			state = CASE WHEN `+forgotten+` THEN 'waiting' ELSE state END,
			reason = CASE WHEN `+forgotten+` THEN NULL ELSE reason END,
			limits_hit = CASE WHEN `+forgotten+` THEN '{}' ELSE limits_hit END,
			attempts = 0, retry_at = CASE WHEN retry_at IS NOT NULL THEN clock_timestamp() END
		WHERE id = $1::uuid AND worker IS NULL AND (state = 'failed' OR retry_at IS NOT NULL)
		RETURNING state`, readingID)
	if err != nil {
		return "", err
	}
	_, err = pgx.ForEachRow(rows, []any{&state}, func() error { return nil })
	return state, err
}
