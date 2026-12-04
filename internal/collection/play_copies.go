package collection

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

// Copy is a checked copy of a version that was read: where its bytes are, the
// version of the file that was checked, and what was read of it.
type Copy struct {
	VersionID string
	Location  string
	Key       string
	Token     string
	Size      int64
	Container string
	StartMs   int64
	Reading   media.Reading
	// Held is a copy that is missing but still listed: it can't be played.
	Held bool
}

// Copies are the title's checked copies of versions that were read, present
// ones before those held, then the earliest added first. Checking names the
// versions with a copy that is being checked; "" stands for a copy that has no
// version yet.
func Copies(ctx context.Context, pool *pgxpool.Pool, titleID string) (copies []Copy, checking []string, err error) {
	rows, err := pool.Query(ctx, `SELECT reading_id::text, location, store_key, object_etag, size,
			COALESCE(container, ''), COALESCE(start_ms, 0), tracks, state = 'held'
		FROM checked_sources WHERE `+listedSQL+` AND reading_state = 'read'
		ORDER BY state = 'held', added_at, id`, titleID)
	if err != nil {
		return nil, nil, err
	}
	var found Copy
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&found.VersionID, &found.Location, &found.Key, &found.Token, &found.Size,
		&found.Container, &found.StartMs, &tracks, &found.Held}, func() error {
		each := found
		if err := json.Unmarshal(tracks, &each.Reading); err != nil {
			slog.Warn("a film's stored facts do not decode", "reading", each.VersionID, "error", err)
			return nil
		}
		copies = append(copies, each)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	rows, err = pool.Query(ctx, `SELECT DISTINCT COALESCE(m.reading_id::text, '') FROM media_sources m
		WHERE m.item_id = $1::uuid AND m.state IN ('present', 'held')
			AND NOT EXISTS (SELECT 1 FROM checked_sources c WHERE c.id = m.id)`, titleID)
	if err != nil {
		return nil, nil, err
	}
	checking, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return copies, checking, err
}
