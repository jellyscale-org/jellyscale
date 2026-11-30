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
	var readingID, current string
	err = tx.QueryRow(ctx, `SELECT id, state FROM readings
		WHERE content_identity = $1 AND fingerprint = ''
			AND (content_identity <> '' OR (media_source_id = $2::uuid AND token = $3))`,
		changed.Identity, changed.ID, changed.Token).Scan(&readingID, &current)
	if err != nil {
		return err
	}
	if current == "failed" {
		_, err = tx.Exec(ctx, `UPDATE readings SET state = 'waiting', reason = NULL, tracks = NULL,
			chapters = NULL, keyframes = NULL, video_end = NULL, image_cues = NULL,
			keyframe_state = NULL, cue_state = NULL, container = NULL, length_ms = NULL, start_ms = NULL,
			track_list_id = NULL, attempts = 0, retry_at = NULL, worker = NULL, lease_expires_at = NULL
			WHERE id = $1::uuid`, readingID)
		if err != nil {
			return err
		}
		current = "waiting"
	}
	checked := current == "read" || current == "unsupported"
	_, err = tx.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid,
		checked_token = CASE WHEN $3 THEN object_etag END, seen_token = object_etag,
		reason = NULL, retry_at = NULL, worker = NULL, lease_expires_at = NULL WHERE id = $1`, changed.ID, readingID, checked)
	return err
}
