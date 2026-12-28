// Package place is where a person stopped in a title, and whether they have
// played it. It knows no device, playback or HTTP.
package place

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// Record moves the person's place to the move unless the place is newer or a
// watched mark was recorded at or after move.At on the title or any title
// joined with it. A finish sets the place to the beginning, and marks the title
// played even when the place is newer; nothing here takes a played mark away.
func Record(ctx context.Context, tx pgx.Tx, move Move) error {
	titleID := strings.ToLower(move.TitleID)
	superseded, err := markedAtOrAfter(ctx, tx, move.ProfileID, titleID, move.At)
	if err != nil || superseded {
		return err
	}
	position, finished := move.PositionMs, Finishes(move.PositionMs, move.LengthMs)
	if finished {
		position = 0
	}
	// played_at never falls below what is held, so a finish that lost to a
	// newer place leaves that place's own finish mark as it was.
	_, err = tx.Exec(ctx, `INSERT INTO places AS held (profile_id, title_id, position_ms, moved_at, played_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, CASE WHEN $5 THEN $4::timestamptz END)
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			position_ms = CASE WHEN `+newer+` THEN EXCLUDED.position_ms ELSE held.position_ms END,
			moved_at = CASE WHEN `+newer+` THEN EXCLUDED.moved_at ELSE held.moved_at END,
			played_at = GREATEST(held.played_at, EXCLUDED.played_at)`,
		move.ProfileID, titleID, position, move.At, finished)
	return err
}

func markedAtOrAfter(ctx context.Context, tx pgx.Tx, profileID, titleID string, at time.Time) (bool, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE up AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		), down AS (
			SELECT id FROM up WHERE merged_into IS NULL
			UNION
			SELECT i.id FROM items i JOIN down ON i.merged_into = down.id
		)
		SELECT id::text FROM down`, titleID)
	if err != nil {
		return false, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	if len(ids) == 0 {
		ids = []string{titleID}
	}
	var exists bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM place_watched_marks
			WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[]) AND marked_at >= $3::timestamptz
		)`, profileID, ids, at).Scan(&exists)
	return exists, err
}

// ForgetIn deletes every place, watched mark, Continue watching override and
// Continue watching removal a person kept, as the operator's purge of a removed
// person does inside its own transaction.
func ForgetIn(ctx context.Context, tx pgx.Tx, profileID string) error {
	for _, stmt := range []string{
		`DELETE FROM places WHERE profile_id = $1::uuid`,
		`DELETE FROM place_watched_marks WHERE profile_id = $1::uuid`,
		`DELETE FROM place_continue_overrides WHERE profile_id = $1::uuid`,
		`DELETE FROM continue_watching_hidden WHERE profile_id = $1::uuid`,
	} {
		if _, err := tx.Exec(ctx, stmt, profileID); err != nil {
			return err
		}
	}
	return nil
}

// Read is the person's place in the title, 0 when they have none or a mark
// cleared it. A title joined from others has the newest of their places and
// marks, its own on a tie.
func Read(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string) (int64, error) {
	lower := strings.ToLower(titleID)
	states, err := States(ctx, pool, profileID, []string{lower})
	if err != nil {
		return 0, err
	}
	return states[lower].PositionMs, nil
}
