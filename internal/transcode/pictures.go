package transcode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
)

// titlePicturesSQL is every picture of a title that is listed, or hidden too
// lately to be removed: the ones beside the films and the provider's.
const titlePicturesSQL = `SELECT f.item_id::text, f.location, f.key, f.version, f.immutable, f.waiting
	FROM (
		SELECT id AS item_id, picture_location AS location, picture_key AS key, picture_version AS version, false AS immutable, false AS waiting FROM items
		UNION ALL SELECT id, wide_location, wide_key, wide_version, false, false FROM items
		UNION ALL SELECT id, next_pictures#>>'{poster,location}', next_pictures#>>'{poster,key}', next_pictures#>>'{poster,version}', false, true FROM items
		UNION ALL SELECT id, next_pictures#>>'{wide,location}', next_pictures#>>'{wide,key}', next_pictures#>>'{wide,version}', false, true FROM items
		UNION ALL SELECT item_id, location, key, sha256, true, false FROM title_provider_pictures
			WHERE fetched_at > now() - interval '151 days'
		UNION ALL SELECT item_id, still_location, still_key, still_sha256, true, false FROM title_enrichment
	) f
	JOIN items i ON i.id = f.item_id
	LEFT JOIN items p ON p.id = i.parent_id
	LEFT JOIN items g ON g.id = p.parent_id
	WHERE f.key IS NOT NULL AND ($1::uuid IS NULL OR f.item_id = $1::uuid)
		AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')
		AND (p.id IS NULL OR p.hidden_since IS NULL OR p.hidden_since > now() - interval '30 days')
		AND (g.id IS NULL OR g.hidden_since IS NULL OR g.hidden_since > now() - interval '30 days')`

// titlePicture is a picture and a title that has it.
type titlePicture struct {
	collection.PictureFile
	item    string
	waiting bool // Chosen in a kept picture's place, which it has not taken yet.
}

// titlePictures lists the pictures of the title item, or of every title for nil.
func (w *Worker) titlePictures(ctx context.Context, item *string) ([]titlePicture, error) {
	rows, err := w.Pool.Query(ctx, titlePicturesSQL, item)
	if err != nil {
		return nil, err
	}
	var all []titlePicture
	var one titlePicture
	_, err = pgx.ForEachRow(rows, []any{&one.item, &one.Location, &one.Key, &one.Version, &one.Immutable, &one.waiting}, func() error {
		all = append(all, one)
		return nil
	})
	return all, err
}

// pictureFolders is where the copies of every title's pictures are kept.
func (w *Worker) pictureFolders(ctx context.Context) ([]string, error) {
	all, err := w.titlePictures(ctx, nil)
	var folders []string
	for _, picture := range all {
		folders = append(folders, picture.CopyFolder())
	}
	return folders, err
}

func isSHA256(name string) bool {
	sum, err := hex.DecodeString(name)
	return err == nil && len(sum) == sha256.Size
}
