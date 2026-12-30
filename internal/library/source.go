package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

// ErrUnchecked says that a copy contributes no facts until its check ends.
var ErrUnchecked = errors.New("the copy is being checked")

// Sources reads what is stored of the films' files.
type Sources struct {
	Pool *pgxpool.Pool
	Made string // The name of the location for what the server makes.
}

// Source finds an item's checked media source, a specific one if mediaSourceID
// is set, whatever itemID names then. With none named it picks a present copy
// of the item, one that has been read before any other.
func (sources *Sources) Source(ctx context.Context, itemID, mediaSourceID string) (media.Source, bool, error) {
	var source media.Source
	var readingID, container, streams sql.NullString
	var length, start sql.NullInt64
	var beside Besides
	source.AssetStoreURI = sources.Made
	err := sources.Pool.QueryRow(ctx, `SELECT m.id, m.reading_id::text, m.store_key, m.object_etag, m.location, m.size,
			c.container, c.tracks, c.length_ms, c.start_ms, `+BesideColumn("m")+`
		FROM media_sources m JOIN items i ON i.id = m.item_id
		LEFT JOIN checked_sources c ON c.id = m.id
		WHERE ($2 <> '' OR m.item_id = $1::uuid) AND m.state IN ('present', 'held')
			AND ($2 <> '' OR m.state = 'present')
			AND ($2 = '' OR m.id = NULLIF($2, '')::uuid)
		ORDER BY COALESCE(c.reading_state = 'read', false) DESC, m.added_at, m.id
		LIMIT 1`, itemID, mediaSourceID).
		Scan(&source.ID, &readingID, &source.Key, &source.ETag, &source.StoreURI, &source.Size, &container, &streams, &length, &start, &beside)
	if errors.Is(err, pgx.ErrNoRows) {
		return media.Source{}, false, nil
	}
	if err != nil {
		return media.Source{}, false, err
	}
	if !readingID.Valid || !container.Valid {
		return media.Source{}, false, ErrUnchecked
	}
	source.ReadingID, source.Container = readingID.String, container.String
	if length.Valid {
		source.RunTimeTicks = length.Int64 * 10_000
	}
	source.StartMs = start.Int64
	var reading media.Reading
	if err := json.Unmarshal([]byte(streams.String), &reading); err != nil {
		return media.Source{}, false, err
	}
	source.StartTicks = reading.StartTicks
	besideStreams, _ := beside.Streams()
	source.Streams = append(reading.Streams(), besideStreams...)
	return source, true, nil
}

// Keyframes returns the video's keyframe times in ticks from the file's index,
// and where its last frame ends on the same clock.
func (sources *Sources) Keyframes(ctx context.Context, mediaSourceID string) (keyframes []int64, end int64, err error) {
	var checked sql.NullString
	var videoEnd sql.NullInt64
	err = sources.Pool.QueryRow(ctx, `SELECT c.id::text, c.keyframes, c.video_end
		FROM media_sources m LEFT JOIN checked_sources c ON c.id = m.id
		WHERE m.id = $1::uuid`, mediaSourceID).Scan(&checked, &keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if !checked.Valid {
		return nil, 0, ErrUnchecked
	}
	return keyframes, videoEnd.Int64, nil
}

// ImageCues returns where the packets of a Matroska film's image tracks lie.
func (sources *Sources) ImageCues(ctx context.Context, mediaSourceID string) (ImageCues, error) {
	readingID, err := sources.checkedReading(ctx, mediaSourceID)
	if err != nil || readingID == "" {
		return nil, err
	}
	var cues ImageCues
	err = sources.Pool.QueryRow(ctx, "SELECT image_cues FROM readings WHERE id = $1::uuid", readingID).Scan(&cues)
	return cues, err
}

// SaveImageCues persists verified image cue metadata onto an existing read
// cue index without touching track identities, reading state, or reader version.
// It updates only when mediaSourceID still matches etag.
func (sources *Sources) SaveImageCues(ctx context.Context, mediaSourceID, etag string, cues ImageCues) (bool, error) {
	if len(cues) == 0 {
		return false, nil
	}
	readingID, err := sources.checkedReading(ctx, mediaSourceID)
	if err != nil || readingID == "" {
		return false, err
	}
	tag, err := sources.Pool.Exec(ctx, `UPDATE readings SET image_cues = $2
		WHERE id = $1::uuid AND state = 'read' AND cue_state = 'read'
			AND jsonb_typeof(image_cues) = 'object'
			AND EXISTS (SELECT 1 FROM media_sources m
				WHERE m.reading_id = readings.id AND m.id = $3::uuid AND m.object_etag = $4)`,
		readingID, cues, mediaSourceID, etag)
	return tag.RowsAffected() > 0, err
}

// DropKeyframes marks a file's index as unusable, keeping the old one for
// playlists already cut from it. It reports whether a row changed.
func (sources *Sources) DropKeyframes(ctx context.Context, mediaSourceID, etag string) (bool, error) {
	readingID, err := sources.checkedReading(ctx, mediaSourceID)
	if err != nil || readingID == "" {
		return false, err
	}
	tag, err := sources.Pool.Exec(ctx, `UPDATE readings SET keyframes = '{}', keyframe_state = 'none',
			dropped_keyframes = CASE WHEN cardinality(keyframes) > 0 THEN keyframes ELSE dropped_keyframes END
		WHERE id = $1::uuid AND EXISTS (SELECT 1 FROM media_sources m
			WHERE m.reading_id = readings.id AND m.id = $2::uuid AND m.object_etag = $3)`,
		readingID, mediaSourceID, etag)
	return tag.RowsAffected() > 0, err
}

// DroppedKeyframes returns the index that DropKeyframes emptied and where the
// video ends. None if the file's index was never found wrong.
func (sources *Sources) DroppedKeyframes(ctx context.Context, mediaSourceID string) (keyframes []int64, end int64, err error) {
	readingID, err := sources.checkedReading(ctx, mediaSourceID)
	if err != nil || readingID == "" {
		return nil, 0, err
	}
	var videoEnd sql.NullInt64
	err = sources.Pool.QueryRow(ctx, "SELECT dropped_keyframes, video_end FROM readings WHERE id = $1::uuid", readingID).Scan(&keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	return keyframes, videoEnd.Int64, err
}

func (sources *Sources) checkedReading(ctx context.Context, mediaSourceID string) (string, error) {
	var readingID, checked sql.NullString
	err := sources.Pool.QueryRow(ctx, `SELECT m.reading_id::text, c.id::text
		FROM media_sources m LEFT JOIN checked_sources c ON c.id = m.id
		WHERE m.id = $1::uuid`, mediaSourceID).Scan(&readingID, &checked)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !checked.Valid {
		return "", ErrUnchecked
	}
	return readingID.String, nil
}
