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

// finished says that the move is in the last 5 % of the version: the title was
// watched to its end. A version of unknown length is never finished by watching.
func (move Move) finished() bool {
	return move.LengthMs > 0 && move.PositionMs*20 >= move.LengthMs*19
}

// Record keeps the move as the person's place unless the place they have moved
// later, or at the same moment by a finish. A finish marks the title played and
// sets the place to the beginning; nothing here takes a played mark away.
func Record(ctx context.Context, tx pgx.Tx, move Move) error {
	position, finished := move.PositionMs, move.finished()
	if finished {
		position = 0
	}
	// A finish sets played_at to its own moved_at, which is how a later write
	// with the same time knows the place it would replace is a finish.
	_, err := tx.Exec(ctx, `INSERT INTO places AS held (profile_id, title_id, position_ms, moved_at, played_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, CASE WHEN $5 THEN $4::timestamptz END)
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			position_ms = EXCLUDED.position_ms,
			moved_at = EXCLUDED.moved_at,
			played_at = COALESCE(EXCLUDED.played_at, held.played_at)
		WHERE EXCLUDED.moved_at > held.moved_at
			OR (EXCLUDED.moved_at = held.moved_at AND held.played_at IS DISTINCT FROM held.moved_at)`,
		move.ProfileID, move.TitleID, position, move.At, finished)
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
