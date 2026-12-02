package collection

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrNotConfirmed is a playing film whose file can't be shown to hold what it
// held: it changed, or it has no fingerprint to compare.
var ErrNotConfirmed = errors.New("the file changed, or can't be confirmed unchanged")

// confirmations bounds how often a confirmation starts over because another
// version was seen while it looked.
const confirmations = 3

// Confirm checks a film that is playing, at once, against the reading it plays,
// and returns the version of its file to go on with. A confirmed copy is
// checked at that version, with the same track identities and seek data. It
// reads no more than the content identity and the fingerprint. A store's fault
// is returned as the store's.
func (reader *Reader) Confirm(ctx context.Context, mediaSourceID, readingID string) (token string, err error) {
	for range confirmations {
		token, overtaken, err := reader.confirmOnce(ctx, mediaSourceID, readingID)
		if !overtaken {
			return token, err
		}
	}
	return "", ErrNotConfirmed
}

type playedCopy struct {
	checkJob
	fingerprint string
}

func (reader *Reader) confirmOnce(ctx context.Context, mediaSourceID, readingID string) (token string, overtaken bool, err error) {
	var played playedCopy
	played.sourceID = mediaSourceID
	err = reader.Pool.QueryRow(ctx, `SELECT m.location, m.store_key, m.object_etag, m.content_identity, m.size, m.changes,
			r.fingerprint
		FROM media_sources m JOIN readings r ON r.id = $2::uuid AND r.content_identity = m.content_identity
		WHERE m.id = $1::uuid AND m.state IN ('present', 'held') AND r.content_identity <> ''
			AND r.fingerprint <> '' AND r.state = 'read'`, mediaSourceID, readingID).
		Scan(&played.location, &played.key, &played.etag, &played.identity, &played.size, &played.changes,
			&played.fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrNotConfirmed
	}
	if err != nil {
		return "", false, err
	}
	files := reader.films(played.location)
	if files == nil {
		return "", false, ErrNotConfirmed
	}
	var found examined
	_, err = reader.look(ctx, played.checkJob, &found)
	if errors.Is(err, errReplaced) || err == nil && found.fingerprint != played.fingerprint {
		return "", false, ErrNotConfirmed
	}
	if err != nil {
		return "", false, err
	}
	tag, err := reader.Pool.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid, object_etag = $3, size = $4,
			checked_token = $3, seen_token = $3, changes = changes + 1, scan_token = NULL, missing = false,
			reason = NULL, attempts = 0, retry_at = NULL, worker = NULL, lease_expires_at = NULL
		WHERE id = $1::uuid AND changes = $5 AND object_etag = $6 AND content_identity = $7`,
		mediaSourceID, readingID, found.token, found.size, played.changes, played.etag, played.identity)
	if err != nil {
		return "", false, err
	}
	return found.token, tag.RowsAffected() == 0, nil
}
