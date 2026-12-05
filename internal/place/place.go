// Package place is where a person stopped in a title. It knows no device,
// playback or HTTP.
package place

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Record keeps where the person is in the title, counted from its first moment,
// over whatever was there.
func Record(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string, positionMs int64) error {
	_, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (profile_id, title_id) DO UPDATE SET position_ms = EXCLUDED.position_ms`,
		profileID, titleID, positionMs)
	return err
}

// Read is the person's place in the title, 0 when they have none.
func Read(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string) (positionMs int64, err error) {
	err = pool.QueryRow(ctx, `SELECT position_ms FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, titleID).Scan(&positionMs)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return positionMs, err
}
