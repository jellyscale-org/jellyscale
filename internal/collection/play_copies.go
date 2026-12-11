package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
)

// Copy is a checked copy of a version that was read: where its bytes are, the
// version of the file that was checked, and what was read of it.
type Copy struct {
	ID        string
	VersionID string
	TrackList string
	Location  string
	Key       string
	Token     string
	Size      int64
	Container string
	StartMs   int64
	// PictureLate is a file whose picture starts more than lateBy after its clock
	// does, as when its sound starts first, by where the reading says its picture
	// starts, else by its first keyframe. AAC's priming starts a file's sound a
	// few frames early and is not late.
	PictureLate bool
	Reading     media.Reading
	// Held is a copy that is missing but still listed: it can't be played.
	Held bool
}

// lateBy is how much later than its file's clock a picture must start to be late.
const lateBy = 100 * time.Millisecond

// Copies are the title's checked copies of versions that were read, present
// ones before those held, then the earliest added first. Checking names the
// versions with a copy that is being checked; "" stands for a copy that has no
// version yet.
func Copies(ctx context.Context, pool *pgxpool.Pool, titleID string) (copies []Copy, checking []string, err error) {
	rows, err := pool.Query(ctx, `SELECT id::text, reading_id::text, location, store_key, object_etag, size, COALESCE(track_list_id::text, ''),
			COALESCE(container, ''), COALESCE(start_ms, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = checked_sources.reading_id) > COALESCE(start_ms, 0) + $2,
				keyframes[1] > (COALESCE(start_ms, 0) + $2) * 10000, false),
			tracks, state = 'held'
		FROM checked_sources WHERE `+listedSQL+` AND reading_state = 'read'
		ORDER BY state = 'held', added_at, id`, titleID, lateBy.Milliseconds())
	if err != nil {
		return nil, nil, err
	}
	var found Copy
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&found.ID, &found.VersionID, &found.Location, &found.Key, &found.Token, &found.Size, &found.TrackList,
		&found.Container, &found.StartMs, &found.PictureLate, &tracks, &found.Held}, func() error {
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

// KeyframeIndex is a version's keyframe index, in ticks on its own clock, and
// where its picture ends on the same clock: none when its file has no index that
// was read.
func KeyframeIndex(ctx context.Context, pool *pgxpool.Pool, versionID string) (keyframes []int64, end int64, err error) {
	var videoEnd *int64
	err = pool.QueryRow(ctx, `SELECT COALESCE(keyframes, '{}'), video_end FROM readings
		WHERE id = $1::uuid AND keyframe_state = 'read'`, versionID).Scan(&keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) || videoEnd == nil {
		return nil, 0, nil
	}
	return keyframes, *videoEnd, err
}

// PictureEnd is where a version's picture starts and ends on the file's clock,
// in ticks, as the reading measured them from the packets, and whether that
// measurement exists: a file whose packets were never read has none. A dropped
// index has no keyframes left but its measured end stands, so an encode it
// stands in for is still cut on the picture's own end. overLimit says the index
// was there but too large to read, which Playback tells the operator from a
// film that has no index at all.
func PictureEnd(ctx context.Context, pool *pgxpool.Pool, versionID string) (start, end int64, measured, overLimit bool, err error) {
	var state string
	var videoEnd *int64
	var pictureStart int64
	err = pool.QueryRow(ctx, `SELECT COALESCE(video_end, 0), COALESCE(picture_start_ms, 0) * 10000,
			COALESCE(keyframe_state, '')
		FROM readings WHERE id = $1::uuid`, versionID).Scan(&videoEnd, &pictureStart, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, false, nil
	}
	if err != nil || videoEnd == nil || *videoEnd <= 0 {
		return 0, 0, false, state == "over-limit", err
	}
	return pictureStart, *videoEnd, true, state == "over-limit", nil
}

// DroppedKeyframeIndex is the keyframe index a job found wrong and set aside,
// with where the version's picture ends: none when no index was found wrong.
func DroppedKeyframeIndex(ctx context.Context, pool *pgxpool.Pool, versionID string) (keyframes []int64, end int64, err error) {
	var videoEnd *int64
	err = pool.QueryRow(ctx, `SELECT COALESCE(dropped_keyframes, '{}'), video_end FROM readings
		WHERE id = $1::uuid AND keyframe_state = 'none'`, versionID).Scan(&keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) || videoEnd == nil {
		return nil, 0, nil
	}
	return keyframes, *videoEnd, err
}

// CopyGone and CopyChanged are what became of a copy a playback plays.
const (
	CopyHere    = "here"
	CopyGone    = "gone"
	CopyChanged = "changed"
)

// CopyState says whether the copy is still there at the version of its file
// given: here, gone, or changed since.
func CopyState(ctx context.Context, pool *pgxpool.Pool, copyID, token string) (string, error) {
	var state, seen string
	var checked *string
	err := pool.QueryRow(ctx, `SELECT state, object_etag, checked_token FROM media_sources WHERE id = $1::uuid`, copyID).
		Scan(&state, &seen, &checked)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return CopyGone, nil
	case err != nil:
		return "", err
	case state != "present":
		return CopyGone, nil
	case seen != token || checked == nil || *checked != token:
		return CopyChanged, nil
	}
	return CopyHere, nil
}
