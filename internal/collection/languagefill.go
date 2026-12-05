package collection

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

// FillTrackLanguages converts, in place, the readings stored before track
// languages had one form, so every track keeps its identity. A role runs it
// before it is ready: a reread compared with an unconverted list would give
// every track a new identity. Every replica may run it at once.
func FillTrackLanguages(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		filled, err := fillLanguageBatch(ctx, pool)
		if err != nil || filled == 0 {
			return err
		}
	}
}

type dueReading struct {
	ID     string
	Video  string
	Tracks []byte
}

func fillLanguageBatch(ctx context.Context, pool *pgxpool.Pool) (filled int, err error) {
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// In the order of their IDs, so that two replicas never deadlock.
		rows, err := tx.Query(ctx, `SELECT r.id::text, COALESCE(m.store_key, ''), r.tracks
			FROM readings r LEFT JOIN media_sources m ON m.id = r.media_source_id
			WHERE r.languages_due ORDER BY r.id LIMIT $1 FOR UPDATE OF r`, fillBatch)
		if err != nil {
			return err
		}
		due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dueReading])
		if err != nil || len(due) == 0 {
			return err
		}
		batch := &pgx.Batch{}
		for _, reading := range due {
			batch.Queue("UPDATE readings SET tracks = $2, languages_due = false WHERE id = $1::uuid",
				reading.ID, convertedTracks(reading))
		}
		filled = len(due)
		return tx.SendBatch(ctx, batch).Close()
	})
	return filled, err
}

// convertedTracks is a reading's tracks as they are stored now. What does not
// decode is left as it was, and reported.
func convertedTracks(due dueReading) []byte {
	var reading media.Reading
	if err := json.Unmarshal(due.Tracks, &reading); err != nil {
		slog.Warn("stored tracks do not decode, and keep their languages", "reading", due.ID, "error", err)
		return due.Tracks
	}
	for position, track := range reading.Tracks {
		reading.Tracks[position] = library.StoredTrack(due.Video, track)
	}
	converted, err := json.Marshal(reading)
	if err != nil {
		slog.Warn("converted tracks do not encode, and keep their languages", "reading", due.ID, "error", err)
		return due.Tracks
	}
	return converted
}
