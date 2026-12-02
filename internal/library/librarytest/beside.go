package librarytest

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// firstBesideNumber is the lowest number the engine knows a track beside a film
// by.
const firstBesideNumber = 1_025

// besideRead is one subtitle file beside a film, with what was read of it.
type besideRead struct {
	file  library.Beside
	found library.BesideTracks
}

func (l *Library) readBesides(ctx context.Context, film store.Object, objects []store.Object) ([]besideRead, error) {
	listed, _ := library.IndexBeside(objects).Of(film.Key)
	var reads []besideRead
	for _, beside := range listed {
		if library.BesideKind(beside.File.Key) != "subtitle" {
			continue
		}
		found, err := library.ReadBeside(ctx, l.Media, film.Key, beside)
		if err != nil {
			return nil, fmt.Errorf("beside the film, %s: %w", beside.File.Key, err)
		}
		reads = append(reads, besideRead{beside, found})
	}
	return reads, nil
}

// storeBesides stores the files beside a film, and forgets those that are gone.
func storeBesides(ctx context.Context, tx pgx.Tx, mediaSourceID string, reads []besideRead) error {
	keys := []string{}
	for _, read := range reads {
		keys = append(keys, read.file.File.Key)
		if err := storeBeside(ctx, tx, mediaSourceID, read); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "DELETE FROM side_files WHERE media_source_id = $1 AND key <> ALL($2::text[])", mediaSourceID, keys)
	return err
}

func storeBeside(ctx context.Context, tx pgx.Tx, mediaSourceID string, read besideRead) error {
	version := read.file.Version()
	_, err := tx.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, tracks, track_list_id)
		VALUES ($1, 'subtitle', $2, $3, 'read', $4, $5) ON CONFLICT DO NOTHING`, uuid.NewString(), mediaSourceID, version,
		media.Reading{Tracks: read.found.Tracks, Attachments: []media.MediaStream{}}, uuid.NewString())
	if err != nil {
		return err
	}
	var readingID string
	err = tx.QueryRow(ctx, `SELECT id::text FROM readings
		WHERE content_identity = '' AND kind = 'subtitle' AND media_source_id = $1 AND token = $2`,
		mediaSourceID, version).Scan(&readingID)
	if err != nil {
		return err
	}
	numbers, err := besideNumbers(ctx, tx, mediaSourceID, read.file.File.Key, readingID, len(read.found.Tracks))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO side_files (media_source_id, key, partner_key, reading_id, checked_token, seen_token, numbers)
		VALUES ($1, $2, $3, $4, $5, $5, $6)
		ON CONFLICT (media_source_id, key) DO UPDATE SET partner_key = excluded.partner_key, reading_id = excluded.reading_id,
			checked_token = excluded.checked_token, seen_token = excluded.seen_token, numbers = excluded.numbers`,
		mediaSourceID, read.file.File.Key, read.file.Partner.Key, readingID, read.file.Token(), numbers)
	return err
}

// besideNumbers are those the file's reading has already, else the next ones of
// its film, which are never given twice.
func besideNumbers(ctx context.Context, tx pgx.Tx, mediaSourceID, key, readingID string, tracks int) (numbers []int, err error) {
	err = tx.QueryRow(ctx, "SELECT numbers FROM side_files WHERE media_source_id = $1 AND key = $2 AND reading_id = $3",
		mediaSourceID, key, readingID).Scan(&numbers)
	if !errors.Is(err, pgx.ErrNoRows) {
		return numbers, err
	}
	var next int
	err = tx.QueryRow(ctx, `UPDATE media_sources SET next_index = GREATEST(next_index, $2) + $3
		WHERE id = $1 RETURNING next_index`, mediaSourceID, firstBesideNumber, tracks).Scan(&next)
	for number := next - tracks; number < next; number++ {
		numbers = append(numbers, number)
	}
	return numbers, err
}
