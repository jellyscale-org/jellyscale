package collection

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNoPoster is a title that is not listed, or has no picture.
var ErrNoPoster = errors.New("no poster")

// Poster is the picture chosen for a film or show: where it is kept and the
// version of its file it was chosen at.
type Poster struct {
	Location, Key, Version string
}

// Digest names the poster in its address. It changes when the picture does, and
// says nothing of where the picture is kept.
func (poster Poster) Digest() string {
	if poster.Key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(poster.Location + "\x00" + poster.Key + "\x00" + poster.Version))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ListedPoster is the poster of a listed film or show. The id of a title joined
// into another reads as that one.
func ListedPoster(ctx context.Context, pool *pgxpool.Pool, titleID string) (Poster, error) {
	if uuid.Validate(titleID) != nil || len(titleID) != 36 {
		return Poster{}, ErrNoPoster
	}
	var poster Poster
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
		return Poster{}, ErrNoPoster
	}
	return poster, err
}
