package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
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
	// VideoEndTicks is where the last video frame ends on the reading's clock, as
	// measured from the packets; 0 when the reading has no measurement.
	VideoEndTicks int64
	// PictureStartMs is where the picture starts on the file's clock; 0 when the
	// reading does not say.
	PictureStartMs int64
	// Keyframes is the version's keyframe index on its clock when the reading
	// kept one and stored where its picture ends, as KeyframeIndex has it; nil
	// otherwise. Playability uses it to tell whether the picture can be copied
	// unchanged over HLS.
	Keyframes []int64
	// Peak is how heavy the film's heaviest four seconds are. A reading that
	// has none, as until it is read again or when its file has no index to
	// measure from, gives the zero Peak: unmeasured, never a light film.
	Peak    media.Peak
	Reading media.Reading
	// Held is a copy that is missing but still listed: it can't be played.
	Held bool
	// IndexWithdrawn says a job found the reading's keyframe index wrong and set
	// it aside, so the copy has none for that reason.
	IndexWithdrawn bool
	// Besides are the files beside the copy, and whether each may be used now.
	Besides library.Besides
}

// lateBy is how much later than its file's clock a picture must start to be late.
const lateBy = 100 * time.Millisecond

// peakSQL are the reading's peak as Copy.Peak has it, four columns: 0 and false
// where the reading has none.
const peakSQL = `COALESCE((SELECT peak_bps FROM readings r WHERE r.id = checked_sources.reading_id), 0),
			COALESCE((SELECT video_peak_bps FROM readings r WHERE r.id = checked_sources.reading_id), 0),
			COALESCE((SELECT init_bytes FROM readings r WHERE r.id = checked_sources.reading_id), 0),
			COALESCE((SELECT peak_exact FROM readings r WHERE r.id = checked_sources.reading_id), false)`

// Copies are the title's checked copies of versions that were read, present
// ones before those held, then the earliest added first. Checking names the
// versions with a copy that is being checked; "" stands for a copy that has no
// version yet.
func Copies(ctx context.Context, pool *pgxpool.Pool, titleID string) (copies []Copy, checking []string, err error) {
	return copiesOf(ctx, pool, titleID, true)
}

// JudgingCopies are Copies with no keyframe index, for judging many titles at
// once: an index can be large, and a copy is judged by KeyframeIndex only where
// the device can't play the file.
func JudgingCopies(ctx context.Context, pool *pgxpool.Pool, titleID string) (copies []Copy, checking []string, err error) {
	return copiesOf(ctx, pool, titleID, false)
}

func copiesOf(ctx context.Context, pool *pgxpool.Pool, titleID string, indexed bool) (copies []Copy, checking []string, err error) {
	rows, err := pool.Query(ctx, `SELECT id::text, reading_id::text, location, store_key, object_etag, size, COALESCE(track_list_id::text, ''),
			COALESCE(container, ''), COALESCE(start_ms, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = checked_sources.reading_id) > COALESCE(start_ms, 0) + $2,
				keyframes[1] > (COALESCE(start_ms, 0) + $2) * 10000, false),
			COALESCE(video_end, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = checked_sources.reading_id), 0),
			`+peakSQL+`,
			tracks,
			CASE WHEN $3 AND (SELECT keyframe_state FROM readings r WHERE r.id = checked_sources.reading_id) = 'read' AND video_end IS NOT NULL
				THEN COALESCE(keyframes, '{}') ELSE '{}' END,
			state = 'held',
			`+library.BesideColumn("checked_sources")+`,
			COALESCE((SELECT keyframe_state = 'none' AND cardinality(dropped_keyframes) > 0 FROM readings r WHERE r.id = checked_sources.reading_id), false)
		FROM checked_sources WHERE `+listedSQL+` AND reading_state = 'read'
		ORDER BY state = 'held', added_at, id`, titleID, lateBy.Milliseconds(), indexed)
	if err != nil {
		return nil, nil, err
	}
	var found Copy
	var tracks, besides []byte
	_, err = pgx.ForEachRow(rows, []any{&found.ID, &found.VersionID, &found.Location, &found.Key, &found.Token, &found.Size, &found.TrackList,
		&found.Container, &found.StartMs, &found.PictureLate, &found.VideoEndTicks, &found.PictureStartMs,
		&found.Peak.Bps, &found.Peak.VideoBps, &found.Peak.InitBytes, &found.Peak.Exact, &tracks, &found.Keyframes, &found.Held, &besides, &found.IndexWithdrawn}, func() error {
		each := found
		if err := json.Unmarshal(tracks, &each.Reading); err != nil {
			slog.Warn("a film's stored facts do not decode", "reading", each.VersionID, "error", err)
			return nil
		}
		// A copy with no file beside it has none, and one whose files do not decode
		// is played without them: the film does not depend on them, and what part of
		// them decoded is not to be trusted.
		if besides != nil {
			var files library.Besides
			if err := json.Unmarshal(besides, &files); err != nil {
				slog.Warn("the files beside a film do not decode", "reading", each.VersionID, "error", err)
			} else {
				each.Besides = files
			}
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

// PresentCopies are a title's present read copies, the earliest added first,
// with the measured picture bounds Playability needs. Held copies and copies
// still being checked are never read.
func PresentCopies(ctx context.Context, pool *pgxpool.Pool, titleID string) ([]Copy, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, reading_id::text, location, store_key, object_etag, size, COALESCE(track_list_id::text, ''),
			COALESCE(container, ''), COALESCE(start_ms, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = checked_sources.reading_id) > COALESCE(start_ms, 0) + $2,
				keyframes[1] > (COALESCE(start_ms, 0) + $2) * 10000, false),
			COALESCE(video_end, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = checked_sources.reading_id), 0),
			`+peakSQL+`,
			tracks,
			CASE WHEN (SELECT keyframe_state FROM readings r WHERE r.id = checked_sources.reading_id) = 'read' AND video_end IS NOT NULL
				THEN COALESCE(keyframes, '{}') ELSE '{}' END
		FROM checked_sources WHERE item_id = $1::uuid AND state = 'present' AND reading_state = 'read'
		ORDER BY added_at, id`, titleID, lateBy.Milliseconds())
	if err != nil {
		return nil, err
	}
	var copies []Copy
	var found Copy
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&found.ID, &found.VersionID, &found.Location, &found.Key, &found.Token, &found.Size, &found.TrackList,
		&found.Container, &found.StartMs, &found.PictureLate, &found.VideoEndTicks, &found.PictureStartMs,
		&found.Peak.Bps, &found.Peak.VideoBps, &found.Peak.InitBytes, &found.Peak.Exact, &tracks, &found.Keyframes}, func() error {
		each := found
		if err := json.Unmarshal(tracks, &each.Reading); err != nil {
			slog.Warn("a film's stored facts do not decode", "reading", each.VersionID, "error", err)
			return nil
		}
		copies = append(copies, each)
		return nil
	})
	return copies, err
}

// KeptCopy is the copy a version plays from, with the version's length.
type KeptCopy struct {
	Copy
	LengthMs *int64
}

// CopiesIn are the copies that read versions play from, the earliest added present copy of each as Play takes it,
// where that copy is kept in one of the locations.
func CopiesIn(ctx context.Context, pool *pgxpool.Pool, locations []string) ([]KeptCopy, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, reading_id::text, location, store_key, object_etag, size,
			COALESCE(container, ''), COALESCE(start_ms, 0),
			COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = played.reading_id), 0),
			tracks, length_ms
		FROM (SELECT DISTINCT ON (reading_id) * FROM checked_sources WHERE state = 'present' AND reading_state = 'read'
			ORDER BY reading_id, added_at, id) AS played
		WHERE location = ANY($1) ORDER BY added_at, id`, locations)
	if err != nil {
		return nil, err
	}
	var copies []KeptCopy
	var found KeptCopy
	var tracks []byte
	_, err = pgx.ForEachRow(rows, []any{&found.ID, &found.VersionID, &found.Location, &found.Key, &found.Token, &found.Size,
		&found.Container, &found.StartMs, &found.PictureStartMs, &tracks, &found.LengthMs}, func() error {
		each := found
		if err := json.Unmarshal(tracks, &each.Reading); err != nil {
			slog.Warn("a film's stored facts do not decode", "reading", each.VersionID, "error", err)
			return nil
		}
		copies = append(copies, each)
		return nil
	})
	return copies, err
}

// PictureLength is what a re-encode of the version is cut over: where its picture starts and how long it is, in
// ticks on the file's clock. measured says the reading measured them from the packets; otherwise the length is
// what the picture, else the version, says (0 when neither does). overLimit is as PictureEnd's.
func PictureLength(ctx context.Context, pool *pgxpool.Pool, versionID string, picture *media.Picture, versionLengthMs *int64) (start, length int64, measured, overLimit bool, err error) {
	start, end, measured, overLimit, err := PictureEnd(ctx, pool, versionID)
	if err != nil || measured {
		return start, end - start, measured, overLimit, err
	}
	switch {
	case picture != nil && picture.LengthMs > 0:
		length = picture.LengthMs * 10_000
	case versionLengthMs != nil:
		length = *versionLengthMs * 10_000
	}
	return start, length, false, overLimit, nil
}

// KeyframeIndex is a version's keyframe index, in ticks on its own clock, and
// where its picture ends on the same clock: none when its file has no index that
// was read. An index that could not be read is an error, not none.
func KeyframeIndex(ctx context.Context, pool *pgxpool.Pool, versionID string) (keyframes []int64, end int64, err error) {
	var videoEnd *int64
	err = pool.QueryRow(ctx, `SELECT COALESCE(keyframes, '{}'), video_end FROM readings
		WHERE id = $1::uuid AND keyframe_state = 'read'`, versionID).Scan(&keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if videoEnd == nil {
		return nil, 0, nil
	}
	return keyframes, *videoEnd, nil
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
// with where the version's picture ends: none when no index was found wrong. An
// index that could not be read is an error, not none.
func DroppedKeyframeIndex(ctx context.Context, pool *pgxpool.Pool, versionID string) (keyframes []int64, end int64, err error) {
	var videoEnd *int64
	err = pool.QueryRow(ctx, `SELECT COALESCE(dropped_keyframes, '{}'), video_end FROM readings
		WHERE id = $1::uuid AND keyframe_state = 'none'`, versionID).Scan(&keyframes, &videoEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if videoEnd == nil {
		return nil, 0, nil
	}
	return keyframes, *videoEnd, nil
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
