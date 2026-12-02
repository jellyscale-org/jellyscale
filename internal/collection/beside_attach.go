package collection

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

// A file beside a film has a reading of its own, for one copy and one version
// of the file, so that changing it never has the film read again.

// besideNumberBase is the first number the engine knows a track beside a copy
// by: above every stream a film may hold. A number is never given twice.
const besideNumberBase = 1_025

// attachBeside commits a file beside a copy as checked at the version seen,
// with the reading of that version, made here if there is none. A text
// subtitle's is read at once, from its name; any other waits to be read.
func attachBeside(ctx context.Context, tx pgx.Tx, mediaSourceID string, seen library.Beside) error {
	// The copy is locked first, as by everything that writes of its files.
	var video string
	err := tx.QueryRow(ctx, "SELECT store_key FROM media_sources WHERE id = $1::uuid FOR UPDATE", mediaSourceID).Scan(&video)
	if err != nil {
		return err
	}
	reading, err := besideReading(ctx, tx, mediaSourceID, seen)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO side_files (media_source_id, key, partner_key, reading_id, checked_token, seen_token, queued_at)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5, $5, (SELECT added_at FROM media_sources WHERE id = $1::uuid))
		ON CONFLICT (media_source_id, key) DO UPDATE SET partner_key = excluded.partner_key,
			numbers = CASE WHEN side_files.reading_id IS DISTINCT FROM excluded.reading_id THEN '{}' ELSE side_files.numbers END,
			reading_id = excluded.reading_id, checked_token = excluded.checked_token, seen_token = excluded.seen_token,
			changes = side_files.changes + 1, scan_token = NULL, reason = NULL, attempts = 0, retry_at = NULL,
			worker = NULL, lease_expires_at = NULL`,
		mediaSourceID, seen.File.Key, seen.Partner.Key, reading.id, seen.Token())
	if err != nil {
		return err
	}
	switch {
	case library.IsTextBeside(seen.File.Key) && reading.state != "read":
		return storeBesideTracks(ctx, tx, reading.id, reading.heldReading, library.TextBesideTrack(video, seen))
	case !library.IsTextBeside(seen.File.Key):
		if _, err := makeDue(ctx, tx, reading.id, reading.state); err != nil {
			return err
		}
	}
	return numberBeside(ctx, tx, reading.id)
}

// besideReading is the reading of one version of a file beside a copy.
func besideReading(ctx context.Context, tx pgx.Tx, mediaSourceID string, seen library.Beside) (targetedReading, error) {
	kind := library.BesideKind(seen.File.Key)
	_, err := tx.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, queued_at) VALUES ($1, $2, $3::uuid, $4, (SELECT added_at FROM media_sources WHERE id = $3::uuid))
		ON CONFLICT DO NOTHING`, uuid.NewString(), kind, mediaSourceID, seen.Version())
	if err != nil {
		return targetedReading{}, err
	}
	var found targetedReading
	err = tx.QueryRow(ctx, `SELECT id::text, state, COALESCE(reason, ''), COALESCE(track_list_id::text, ''), tracks, attempts
		FROM readings WHERE content_identity = '' AND kind = $1 AND media_source_id = $2::uuid AND token = $3 FOR UPDATE`,
		kind, mediaSourceID, seen.Version()).
		Scan(&found.id, &found.state, &found.reason, &found.trackList, &found.tracks, &found.attempts)
	return found, err
}

// storeBesideTracks stores everything read of a file beside a copy, at once.
func storeBesideTracks(ctx context.Context, tx pgx.Tx, readingID string, held heldReading, found library.BesideTracks) error {
	reading := media.Reading{Tracks: found.Tracks, Attachments: []media.MediaStream{}}
	trackList := uuid.NewString()
	same := held.tracks != nil && held.trackList != "" && sameTrackList(*held.tracks, reading)
	if same {
		trackList = held.trackList
	}
	_, err := tx.Exec(ctx, `UPDATE readings SET state = 'read', reason = NULL, failed_limit = NULL, retry_at = NULL,
		reader = $2, worker = NULL, lease_expires_at = NULL, limits_hit = $3, limits_revision = $4,
		track_list_id = $5, tracks = $6 WHERE id = $1::uuid`,
		readingID, readerVersion, append([]string{}, found.Limits...), limitsRevision(), trackList, reading)
	if err != nil {
		return err
	}
	if !same {
		// Another list has other numbers.
		if _, err := tx.Exec(ctx, "UPDATE side_files SET numbers = '{}' WHERE reading_id = $1::uuid", readingID); err != nil {
			return err
		}
	}
	return numberBeside(ctx, tx, readingID)
}

// numberBeside gives the engine's numbers to the tracks of a read file that has
// none yet, from the copy's counter.
func numberBeside(ctx context.Context, tx pgx.Tx, readingID string) error {
	var mediaSourceID string
	var tracks int
	err := tx.QueryRow(ctx, `SELECT s.media_source_id::text, jsonb_array_length(r.tracks -> 'tracks')
		FROM side_files s JOIN readings r ON r.id = s.reading_id
		WHERE r.id = $1::uuid AND r.state = 'read' AND cardinality(s.numbers) = 0`, readingID).Scan(&mediaSourceID, &tracks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var first int
	err = tx.QueryRow(ctx, `UPDATE media_sources SET next_index = GREATEST(next_index, $2) + $3
		WHERE id = $1::uuid RETURNING next_index - $3`, mediaSourceID, besideNumberBase, tracks).Scan(&first)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE side_files SET numbers = ARRAY(SELECT generate_series($2::int, $2::int + $3::int - 1))
		WHERE reading_id = $1::uuid`, readingID, first, tracks)
	return err
}
