package library

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

// Sources reads what is stored of the films' files.
type Sources struct {
	Pool *pgxpool.Pool
	Made string // The name of the location for what the server makes.
}

// Source finds an item's media source, a specific one if mediaSourceID is set.
func (sources *Sources) Source(ctx context.Context, itemID, mediaSourceID string) (media.Source, bool, error) {
	var source media.Source
	var streams []byte
	source.AssetStoreURI = sources.Made
	err := sources.Pool.QueryRow(ctx, `SELECT m.id::text, m.store_key, m.object_etag, m.container, m.location, m.size,
			COALESCE(i.run_time_ticks, 0), m.streams
		FROM media_sources m JOIN items i ON i.id = m.item_id
		WHERE m.item_id = $1::uuid AND ($2 = '' OR m.id = NULLIF($2, '')::uuid)
		ORDER BY m.id LIMIT 1`, itemID, mediaSourceID).
		Scan(&source.ID, &source.Key, &source.ETag, &source.Container, &source.StoreURI, &source.Size, &source.RunTimeTicks, &streams)
	if errors.Is(err, pgx.ErrNoRows) {
		return media.Source{}, false, nil
	}
	if err != nil {
		return media.Source{}, false, err
	}
	return source, true, json.Unmarshal(streams, &source.Streams)
}

// Keyframes returns the video's keyframe times in ticks from the file's index,
// and where its last frame ends on the same clock. None if the file has no
// index or none has been read.
func (sources *Sources) Keyframes(ctx context.Context, mediaSourceID string) (keyframes []int64, end int64, err error) {
	err = sources.Pool.QueryRow(ctx, "SELECT keyframes, video_end FROM media_sources WHERE id = $1::uuid", mediaSourceID).Scan(&keyframes, &end)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	return keyframes, end, err
}

// DropKeyframes marks a file's index as unusable, as an empty one, so that it
// is re-encoded and not copied. The index is kept apart, for the playlists that
// were cut from it (DroppedKeyframes). A file read again since, whose ETag is no
// longer etag, has a new index that this says nothing of, and nothing is dropped.
// It reports whether a row changed.
func (sources *Sources) DropKeyframes(ctx context.Context, mediaSourceID, etag string) (bool, error) {
	tag, err := sources.Pool.Exec(ctx, `UPDATE media_sources SET keyframes = '{}',
			dropped_keyframes = CASE WHEN cardinality(keyframes) > 0 THEN keyframes ELSE dropped_keyframes END
		WHERE id = $1::uuid AND object_etag = $2`, mediaSourceID, etag)
	return tag.RowsAffected() > 0, err
}

// DroppedKeyframes returns the index that DropKeyframes emptied, which the
// playlists already handed out were cut from, and where the video ends. None if
// the file's index was never found wrong.
func (sources *Sources) DroppedKeyframes(ctx context.Context, mediaSourceID string) (keyframes []int64, end int64, err error) {
	err = sources.Pool.QueryRow(ctx, "SELECT dropped_keyframes, video_end FROM media_sources WHERE id = $1::uuid", mediaSourceID).Scan(&keyframes, &end)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	return keyframes, end, err
}
