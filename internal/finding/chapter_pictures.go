package finding

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
)

// ChapterPicture is the chapter picture of a listed film or episode that has the
// address version, from made, the location for what the server makes. It is read
// without a viewer, as a poster is. The id of a title joined into another reads
// as that one.
func ChapterPicture(ctx context.Context, pool *pgxpool.Pool, made, titleID, version string) (collection.PictureFile, error) {
	if !idShape.MatchString(titleID) {
		return collection.PictureFile{}, ErrNoPicture
	}
	pictures, _, err := chapterPictures(ctx, pool, titleID)
	if err != nil {
		return collection.PictureFile{}, err
	}
	for _, chapters := range pictures {
		for _, picture := range chapters {
			if picture.Digest() == version {
				picture.Location = made
				return picture, nil
			}
		}
	}
	return collection.PictureFile{}, ErrNoPicture
}

// addChapterPictures gives each of the title's versions the pictures made of its
// chapters, and where more may come from.
func addChapterPictures(ctx context.Context, pool *pgxpool.Pool, titleID string, versions []collection.Version) error {
	pictures, toCome, err := chapterPictures(ctx, pool, titleID)
	if err != nil {
		return err
	}
	for index := range versions {
		versions[index].ChapterPictures = pictures[versions[index].ID]
		versions[index].ChapterPicturesToCome = toCome[versions[index].ID]
	}
	return nil
}

// chapterPictures are the pictures made of the chapters of each version of a
// listed film or episode, in the order the file lists its chapters; one not made
// is zero. Any copy's pictures of the file as it is now count for its version.
// toCome is collection.Version.ChapterPicturesToCome of each: where a copy's job
// is not done, unless none can be made of it.
func chapterPictures(ctx context.Context, pool *pgxpool.Pool, titleID string) (pictures map[string][]collection.PictureFile, toCome map[string]map[string]int, err error) {
	rows, err := pool.Query(ctx, `WITH RECURSIVE joined AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
		)
		SELECT m.reading_id::text, COALESCE(m.location, ''), m.tracks->'picture', c.state IS DISTINCT FROM 'done', COALESCE(c.keys, '{}')
		FROM joined j JOIN items t ON t.id = j.id
		LEFT JOIN items p ON p.id = t.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		JOIN checked_sources m ON m.item_id = t.id AND m.state IN ('present', 'held')
		LEFT JOIN chapter_images c ON c.source_id = m.id AND c.etag = m.object_etag
		WHERE j.merged_into IS NULL AND t.hidden_since IS NULL
			AND p.hidden_since IS NULL AND p.merged_into IS NULL
			AND g.hidden_since IS NULL AND g.merged_into IS NULL
		ORDER BY m.added_at, m.id`, titleID)
	if err != nil {
		return nil, nil, err
	}
	pictures, toCome = map[string][]collection.PictureFile{}, map[string]map[string]int{}
	var version, location string
	var picture []byte
	var unfinished bool
	var keys []string
	_, err = pgx.ForEachRow(rows, []any{&version, &location, &picture, &unfinished, &keys}, func() error {
		// Decided as the job decides it, which records the same once it runs.
		var shot media.Picture
		if unfinished && picture != nil {
			if err := json.Unmarshal(picture, &shot); err != nil {
				return err
			}
		}
		if unfinished && !shot.HasNoBaseLayerDolbyVision() {
			if toCome[version] == nil {
				toCome[version] = map[string]int{}
			}
			if from, found := toCome[version][location]; !found || len(keys) < from {
				toCome[version][location] = len(keys)
			}
		}
		for chapter, key := range keys {
			if chapter == len(pictures[version]) {
				pictures[version] = append(pictures[version], collection.PictureFile{})
			}
			if digest := library.ChapterDigest(key); digest != "" && pictures[version][chapter].Key == "" {
				pictures[version][chapter] = collection.PictureFile{Key: key, Version: digest, Immutable: true}
			}
		}
		return nil
	})
	return pictures, toCome, err
}
