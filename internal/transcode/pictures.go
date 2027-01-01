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
const titlePicturesSQL = `SELECT f.location, f.key, f.version
	FROM (
		SELECT id AS item_id, picture_location AS location, picture_key AS key, picture_version AS version FROM items
		UNION ALL SELECT id, wide_location, wide_key, wide_version FROM items
		UNION ALL SELECT id, next_pictures#>>'{poster,location}', next_pictures#>>'{poster,key}', next_pictures#>>'{poster,version}' FROM items
		UNION ALL SELECT id, next_pictures#>>'{wide,location}', next_pictures#>>'{wide,key}', next_pictures#>>'{wide,version}' FROM items
		UNION ALL SELECT item_id, location, key, sha256 FROM title_provider_pictures
			WHERE fetched_at > now() - interval '151 days'
		UNION ALL SELECT item_id, still_location, still_key, still_sha256 FROM title_enrichment
	) f
	JOIN items i ON i.id = f.item_id
	LEFT JOIN items p ON p.id = i.parent_id
	LEFT JOIN items g ON g.id = p.parent_id
	WHERE f.key IS NOT NULL
		AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')
		AND (p.id IS NULL OR p.hidden_since IS NULL OR p.hidden_since > now() - interval '30 days')
		AND (g.id IS NULL OR g.hidden_since IS NULL OR g.hidden_since > now() - interval '30 days')`

// pictureFolders is where the copies of every title's pictures are kept.
func (w *Worker) pictureFolders(ctx context.Context) ([]string, error) {
	rows, err := w.Pool.Query(ctx, titlePicturesSQL)
	if err != nil {
		return nil, err
	}
	var folders []string
	var picture collection.PictureFile
	_, err = pgx.ForEachRow(rows, []any{&picture.Location, &picture.Key, &picture.Version}, func() error {
		folders = append(folders, picture.CopyFolder())
		return nil
	})
	return folders, err
}

func isSHA256(name string) bool {
	sum, err := hex.DecodeString(name)
	return err == nil && len(sum) == sha256.Size
}
