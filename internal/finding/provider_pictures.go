package finding

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// providerSet is the poster and wide picture the provider names for a title,
// as the enricher cached them; a kind with none has no key.
type providerSet struct {
	poster collection.PictureFile
	wide   collection.WidePicture
}

// fill gives a title the provider's picture of each kind it has none of its own
// of: a picture beside the films always wins.
func (set providerSet) fill(poster *collection.PictureFile, wide *collection.WidePicture) {
	if poster.Key == "" {
		*poster = set.poster
	}
	if wide.Key == "" {
		*wide = set.wide
	}
}

// rowQuerier is satisfied by both *pgxpool.Pool and pgx.Tx.
type rowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// providerPictures reads the cached provider pictures of titles by id. A
// picture older than the provider's terms allow it to be kept is not given, so
// a title whose provider cannot be reached still loses it in time.
func providerPictures(ctx context.Context, db rowQuerier, ids []string) (map[string]providerSet, error) {
	sets := map[string]providerSet{}
	if len(ids) == 0 {
		return sets, nil
	}
	rows, err := db.Query(ctx, `SELECT item_id::text, kind, location, key, sha256, width, height
		FROM title_provider_pictures
		WHERE item_id = ANY($1::uuid[]) AND fetched_at > now() - make_interval(days => $2::int)`,
		ids, collection.ProviderPictureDays)
	if err != nil {
		return nil, err
	}
	var id, kind string
	// Every row is a picture the enricher cached; the scan sets the rest.
	file := collection.PictureFile{Immutable: true}
	var width, height int
	_, err = pgx.ForEachRow(rows, []any{&id, &kind, &file.Location, &file.Key, &file.Version, &width, &height}, func() error {
		set := sets[id]
		if kind == "poster" {
			set.poster = file
		} else {
			// Lettering is read from a file's name, which a provider's backdrop has none to say it by.
			set.wide = collection.WidePicture{PictureFile: file, Width: width, Height: height}
		}
		sets[id] = set
		return nil
	})
	return sets, err
}

// providerPicture is the cached provider picture of a kind, poster or wide, of
// one title, ErrNoPicture for none.
func providerPicture(ctx context.Context, pool *pgxpool.Pool, id, kind string) (collection.PictureFile, error) {
	sets, err := providerPictures(ctx, pool, []string{id})
	if err != nil {
		return collection.PictureFile{}, err
	}
	picture := sets[id].poster
	if kind == "wide" {
		picture = sets[id].wide.PictureFile
	}
	if picture.Key == "" {
		return collection.PictureFile{}, ErrNoPicture
	}
	return picture, nil
}
