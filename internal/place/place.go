// Package place is where a person stopped in a title, and whether they have
// played it. It knows no device, playback or HTTP.
package place

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// Move is a place a person reached in a title.
type Move struct {
	ProfileID, TitleID string
	// PositionMs is counted from the title's first moment.
	PositionMs int64
	// LengthMs is the length of the version watched; 0 when it isn't known.
	LengthMs int64
	// At is when the database took the move.
	At time.Time
}

// Finishes says that a position, counted from the title's first moment, is in
// the last 5 % of a version of the length: the title was watched to its end. A
// version of unknown length (0) is never finished by watching.
func Finishes(positionMs, lengthMs int64) bool {
	return lengthMs > 0 && positionMs*20 >= lengthMs*19
}

// newer says that the move being written is newer than the place held: later,
// or at the same moment unless the place held is a finish. A finish sets
// played_at to its own moved_at, which is how a write knows the place is one.
const newer = `(EXCLUDED.moved_at > held.moved_at
	OR (EXCLUDED.moved_at = held.moved_at AND held.played_at IS DISTINCT FROM held.moved_at))`

// Record moves the person's place to the move unless the place is newer. A
// finish sets the place to the beginning, and marks the title played even when
// the place is newer; nothing here takes a played mark away.
func Record(ctx context.Context, tx pgx.Tx, move Move) error {
	position, finished := move.PositionMs, Finishes(move.PositionMs, move.LengthMs)
	if finished {
		position = 0
	}
	// played_at never falls below what is held, so a finish that lost to a
	// newer place leaves that place's own finish mark as it was.
	_, err := tx.Exec(ctx, `INSERT INTO places AS held (profile_id, title_id, position_ms, moved_at, played_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, CASE WHEN $5 THEN $4::timestamptz END)
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			position_ms = CASE WHEN `+newer+` THEN EXCLUDED.position_ms ELSE held.position_ms END,
			moved_at = CASE WHEN `+newer+` THEN EXCLUDED.moved_at ELSE held.moved_at END,
			played_at = GREATEST(held.played_at, EXCLUDED.played_at)`,
		move.ProfileID, move.TitleID, position, move.At, finished)
	return err
}

// ForgetIn deletes every place and Continue watching removal a person kept, as
// the operator's purge of a removed person does inside its own transaction.
func ForgetIn(ctx context.Context, tx pgx.Tx, profileID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM places WHERE profile_id = $1::uuid`, profileID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM continue_watching_hidden WHERE profile_id = $1::uuid`, profileID)
	return err
}

// Read is the person's place in the title, 0 when they have none. A title
// joined from others has the newest of their places, its own on a tie.
func Read(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string) (positionMs int64, err error) {
	kept, ids, err := collection.AnsweredTo(ctx, pool, titleID)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	err = pool.QueryRow(ctx, `SELECT position_ms FROM places
		WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[])
		ORDER BY moved_at DESC, title_id = $3::uuid DESC LIMIT 1`,
		profileID, ids, kept).Scan(&positionMs)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return positionMs, err
}
