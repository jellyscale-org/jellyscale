package finding

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// ErrNoPoster is a title that is not listed, or has no picture.
var ErrNoPoster = errors.New("no poster")

// Poster is the poster of a listed film or show, for anyone with its link: it is
// public artwork, read without a viewer. The id of a title joined into another
// reads as that one.
func Poster(ctx context.Context, pool *pgxpool.Pool, titleID string) (collection.Poster, error) {
	if !idShape.MatchString(titleID) {
		return collection.Poster{}, ErrNoPoster
	}
	var poster collection.Poster
	err := pool.QueryRow(ctx, `WITH RECURSIVE joined AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT COALESCE(t.picture_location, ''), t.picture_key, COALESCE(t.picture_version, '')
		FROM joined j JOIN items t ON t.id = j.id
		WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')
			AND t.picture_key IS NOT NULL`, titleID).Scan(&poster.Location, &poster.Key, &poster.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return collection.Poster{}, ErrNoPoster
	}
	return poster, err
}
