package finding

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// ErrNoPicture is a title that is not listed, or has no such picture.
var ErrNoPicture = errors.New("no picture")

// Poster is the poster of a listed film or show, for anyone with its link: it is
// public artwork, read without a viewer. The id of a title joined into another
// reads as that one.
func Poster(ctx context.Context, pool *pgxpool.Pool, titleID string) (collection.PictureFile, error) {
	return artwork(ctx, pool, titleID, "poster", "t.picture_location, t.picture_key, t.picture_version")
}

// Wide is the wide picture of a listed film or show, read as its poster is.
func Wide(ctx context.Context, pool *pgxpool.Pool, titleID string) (collection.PictureFile, error) {
	return artwork(ctx, pool, titleID, "wide", "t.wide_location, t.wide_key, t.wide_version")
}

// Still is the cached still of a listed episode, read as its poster is.
func Still(ctx context.Context, pool *pgxpool.Pool, titleID string) (collection.PictureFile, error) {
	if !idShape.MatchString(titleID) {
		return collection.PictureFile{}, ErrNoPicture
	}
	var location, key, version *string
	err := pool.QueryRow(ctx, `SELECT n.still_location, n.still_key, n.still_sha256
		FROM items t
		JOIN items p ON p.id = t.parent_id
		JOIN items g ON g.id = p.parent_id
		JOIN title_enrichment n ON n.item_id = t.id
		WHERE t.id = $1::uuid AND t.kind = 'episode' AND t.hidden_since IS NULL AND t.merged_into IS NULL
			AND p.kind = 'season' AND p.hidden_since IS NULL AND p.merged_into IS NULL
			AND g.kind = 'show' AND g.hidden_since IS NULL AND g.merged_into IS NULL`, titleID).Scan(&location, &key, &version)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (location == nil || key == nil || version == nil) {
		return collection.PictureFile{}, ErrNoPicture
	}
	if err != nil {
		return collection.PictureFile{}, err
	}
	return collection.PictureFile{Location: *location, Key: *key, Version: *version, Immutable: true}, nil
}

// artwork reads one picture's place, key and version. Hand-picked matches
// always use the provider's picture (or none when absent); automatic matches
// prefer a picture kept beside the films. columns is never a client's.
func artwork(ctx context.Context, pool *pgxpool.Pool, titleID, kind, columns string) (collection.PictureFile, error) {
	if !idShape.MatchString(titleID) {
		return collection.PictureFile{}, ErrNoPicture
	}
	var id string
	var location, key, version *string
	var chosenByHand bool
	err := pool.QueryRow(ctx, `WITH RECURSIVE joined AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT t.id::text, `+columns+`, COALESCE(e.chosen_by_hand, false)
		FROM joined j JOIN items t ON t.id = j.id
		LEFT JOIN title_enrichment e ON e.item_id = t.id
		WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`,
		titleID).Scan(&id, &location, &key, &version, &chosenByHand)
	if errors.Is(err, pgx.ErrNoRows) {
		return collection.PictureFile{}, ErrNoPicture
	}
	if err != nil {
		return collection.PictureFile{}, err
	}
	if chosenByHand || location == nil || key == nil || version == nil {
		return providerPicture(ctx, pool, id, kind)
	}
	return collection.PictureFile{Location: *location, Key: *key, Version: *version}, nil
}
