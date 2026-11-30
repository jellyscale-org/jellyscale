package collection

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// attachReading gives a listed copy a reading. Descriptions are not
// fingerprinted yet, so equal content identities share a reading and a copy
// without an identity has one for its own token.
func attachReading(ctx context.Context, tx pgx.Tx, changed *row) error {
	state := "waiting"
	if changed.disc {
		state = "unsupported"
	}
	_, err := tx.Exec(ctx, `INSERT INTO readings (id, kind, content_identity, media_source_id, token, state)
		VALUES ($1, 'video', $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		uuid.NewString(), changed.Identity, changed.ID, changed.Token, state)
	if err != nil {
		return err
	}
	// Locked, so that an attempt that is ending either sees this copy or has
	// ended before the copy looks at the reading.
	var readingID string
	err = tx.QueryRow(ctx, `SELECT id, state FROM readings
		WHERE kind = 'video' AND content_identity = $1 AND fingerprint = ''
			AND (content_identity <> '' OR (media_source_id = $2::uuid AND token = $3))
		FOR UPDATE`, changed.Identity, changed.ID, changed.Token).Scan(&readingID, &state)
	if err != nil {
		return err
	}
	newToken := changed.stored == nil || changed.stored.Token != changed.Token
	if newToken {
		if state, err = makeDue(ctx, tx, readingID, state); err != nil {
			return err
		}
	}
	// A copy of a reading that has ended is checked. Its retry state starts
	// afresh only for a new version of its file.
	_, err = tx.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid,
		checked_token = CASE WHEN $3 THEN object_etag END, seen_token = object_etag,
		reason = CASE WHEN $4 THEN NULL ELSE reason END, attempts = CASE WHEN $4 THEN 0 ELSE attempts END,
		retry_at = CASE WHEN $4 THEN NULL ELSE retry_at END
		WHERE id = $1`, changed.ID, readingID, state != "waiting", newToken)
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
		WHERE id = $1::uuid AND worker IS NULL
		RETURNING state`, readingID)
	if err != nil {
		return "", err
	}
	_, err = pgx.ForEachRow(rows, []any{&state}, func() error { return nil })
	return state, err
}
