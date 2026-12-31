package finding

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// providerSet is the poster and wide picture the provider names for a title,
// as the enricher cached them; a kind with none has no key. When chosenByHand
// is true, the provider set replaces any picture kept beside the media file and
// omits any kind the chosen record lacks.
type providerSet struct {
	chosenByHand bool
	poster       collection.PictureFile
	wide         collection.WidePicture
}

// fill gives a title its provider pictures. Automatic matches prefer a picture
// beside the films and fill only missing kinds; hand-picked matches always use
// the chosen record's pictures and omit any kind it lacks.
func (set providerSet) fill(poster *collection.PictureFile, wide *collection.WidePicture) {
	if set.chosenByHand {
		*poster = set.poster
		*wide = set.wide
		return
	}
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

// providerPictures reads the cached provider pictures and manual-match flag of
// titles by id. A picture older than the provider's terms allow it to be kept
// is not given, so a title whose provider cannot be reached still loses it in
// time. A hand-picked title is returned even when it has no fresh provider
// picture rows, so callers never fall back to local sidecar files.
func providerPictures(ctx context.Context, db rowQuerier, ids []string) (map[string]providerSet, error) {
	sets := map[string]providerSet{}
	if len(ids) == 0 {
		return sets, nil
	}
	rows, err := db.Query(ctx, `SELECT i.id::text, COALESCE(e.chosen_by_hand, false),
			COALESCE(p.kind, ''), COALESCE(p.location, ''), COALESCE(p.key, ''), COALESCE(p.sha256, ''),
			COALESCE(p.width, 0), COALESCE(p.height, 0)
		FROM (SELECT DISTINCT id FROM unnest($1::uuid[]) AS u(id)) AS i
		LEFT JOIN title_enrichment e ON e.item_id = i.id AND e.chosen_by_hand
		LEFT JOIN title_provider_pictures p ON p.item_id = i.id
			AND p.fetched_at > now() - make_interval(days => $2::int)
		WHERE e.item_id IS NOT NULL OR p.item_id IS NOT NULL`,
		ids, collection.ProviderPictureDays)
	if err != nil {
		return nil, err
	}
	var id, kind, location, key, version string
	var chosenByHand bool
	var width, height int
	_, err = pgx.ForEachRow(rows, []any{&id, &chosenByHand, &kind, &location, &key, &version, &width, &height}, func() error {
		set := sets[id]
		if chosenByHand {
			set.chosenByHand = true
		}
		if kind != "" {
			// Every row is a picture the enricher cached; the scan sets the rest.
			file := collection.PictureFile{Location: location, Key: key, Version: version, Immutable: true}
			switch kind {
			case "poster":
				set.poster = file
			case "wide":
				// Lettering is read from a file's name, which a provider's backdrop has none to say it by.
				set.wide = collection.WidePicture{PictureFile: file, Width: width, Height: height}
			}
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
