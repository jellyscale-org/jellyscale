package transcode

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
)

// removeChapterPictures removes chapter pictures, those of the films added
// longest ago first, until total is within Budget. A film with a chapter job
// queued or running keeps its own. The rest read as not made yet, and what went
// is counted so that none is made until there is room for it again.
func (w *Worker) removeChapterPictures(ctx context.Context, pictures []store.Object, total *int64) error {
	if *total <= w.Budget {
		return nil
	}
	// Recorded before any picture goes, so the store counts as full until the
	// sweep ends: on the last sweep's total a job could be queued that stores the
	// same keys again, for this sweep to delete.
	if _, err := w.Pool.Exec(ctx, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', $1)
		ON CONFLICT (name) DO UPDATE SET store_bytes = $1`, *total); err != nil {
		return err
	}
	of := map[string][]store.Object{}
	for _, picture := range pictures {
		source, _, _ := strings.Cut(strings.TrimPrefix(picture.Key, "chapters/"), "/")
		of[source] = append(of[source], picture)
	}
	rows, err := w.Pool.Query(ctx, `SELECT c.source_id::text FROM chapter_images c JOIN media_sources m ON m.id = c.source_id
		WHERE c.source_id::text = ANY($1) ORDER BY m.added_at, m.id`, slices.Collect(maps.Keys(of)))
	if err != nil {
		return err
	}
	sources, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, source := range sources {
		if *total <= w.Budget {
			return nil
		}
		var size int64
		for _, picture := range of[source] {
			size += picture.Size
		}
		// The row stops naming the pictures before they go, so none is offered
		// that is gone. The attempts of finished pictures start again.
		tag, err := w.Pool.Exec(ctx, `WITH removed AS (
				UPDATE chapter_images SET state = 'making', keys = '{}', attempts = CASE WHEN state = 'done' THEN 0 ELSE attempts END
				WHERE source_id = $1::text::uuid AND NOT EXISTS (SELECT 1 FROM subtitle_jobs
					WHERE key = 'chapters/' || $1::text AND state IN ('queued', 'running'))
				RETURNING 1)
			INSERT INTO sweeps (name, store_bytes) SELECT 'removed_pictures', $2::bigint FROM removed
			ON CONFLICT (name) DO UPDATE SET store_bytes = sweeps.store_bytes + $2::bigint`, source, size)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		for _, picture := range of[source] {
			if err := w.Segments.Delete(ctx, picture.Key); err != nil {
				return err
			}
			*total -= picture.Size
		}
		w.Log.Info("deleted a film's chapter pictures, the transcode store being over its budget",
			"source", source, "objects", len(of[source]), "bytes", size, "budget", w.Budget)
	}
	return nil
}
