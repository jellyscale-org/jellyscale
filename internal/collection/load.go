package collection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// loadCatalogue reads every title and file, hidden ones included.
func loadCatalogue(ctx context.Context, pool *pgxpool.Pool) (*catalogue, error) {
	var started time.Time
	if err := pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&started); err != nil {
		return nil, err
	}
	known := newCatalogue(started)
	if err := known.loadTitles(ctx, pool); err != nil {
		return nil, err
	}
	if err := known.loadRows(ctx, pool); err != nil {
		return nil, err
	}
	if err := known.loadScanStarts(ctx, pool); err != nil {
		return nil, err
	}
	known.reindex()
	return known, nil
}

func (known *catalogue) loadScanStarts(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, "SELECT id, started_at FROM scans WHERE started_at IS NOT NULL")
	if err != nil {
		return err
	}
	var id int64
	var started time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &started}, func() error {
		known.scanStarts[id] = started
		return nil
	})
	return err
}

func (known *catalogue) loadTitles(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `SELECT id::text, created, kind, COALESCE(parent_id::text, ''), name, COALESCE(year, 0), name_key, label,
			COALESCE(tmdb_id, ''), COALESCE(imdb_id, ''), COALESCE(season, -1), COALESCE(episode, -1), COALESCE(episode_last, -1),
			COALESCE(linked_to::text, ''), COALESCE(merged_into::text, ''), hidden_since IS NOT NULL, hidden_since,
			COALESCE(picture_location, ''), COALESCE(picture_key, ''), COALESCE(picture_version, ''),
			COALESCE(wide_location, ''), COALESCE(wide_key, ''), COALESCE(wide_version, ''), COALESCE(wide_width, 0), COALESCE(wide_height, 0),
			COALESCE(wide_lettering, false)
		FROM items ORDER BY created`)
	if err != nil {
		return err
	}
	var loaded title
	var hiddenSince *time.Time
	_, err = pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.created, &loaded.Kind, &loaded.Parent, &loaded.Name, &loaded.Year,
		&loaded.NameKey, &loaded.Label, &loaded.TMDB, &loaded.IMDb, &loaded.Season, &loaded.First, &loaded.Last,
		&loaded.LinkedTo, &loaded.MergedInto, &loaded.Hidden, &hiddenSince, &loaded.PictureLocation, &loaded.PictureKey, &loaded.PictureVersion,
		&loaded.Wide.Location, &loaded.Wide.Key, &loaded.Wide.Version, &loaded.Wide.Width, &loaded.Wide.Height, &loaded.Wide.Lettering},
		func() error {
			kept := loaded
			if kept.Hidden && hiddenSince != nil {
				kept.hiddenSince = *hiddenSince
			}
			hiddenSince = nil
			stored := loaded.titleData
			kept.stored, kept.wasHidden = &stored, stored.Hidden
			known.addTitle(&kept)
			return nil
		})
	return err
}

func (known *catalogue) loadRows(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `SELECT id::text, item_id::text, location, store_key, object_etag, size, content_identity, read_key, state, awaited,
			added_at, COALESCE(finished_state, ''), COALESCE(finished_location, ''), changed_scan
		FROM media_sources ORDER BY added_at, store_key, location, id`)
	if err != nil {
		return err
	}
	var loaded row
	_, err = pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.Title, &loaded.Location, &loaded.Key, &loaded.Token, &loaded.Size,
		&loaded.Identity, &loaded.ReadKey, &loaded.State, &loaded.Awaited, &loaded.addedAt, &loaded.finishedState, &loaded.finishedLocation, &loaded.changedScan},
		func() error {
			kept := loaded
			stored := loaded.rowData
			kept.stored = &stored
			kept.foundAt.location, kept.foundAt.key = kept.Location, kept.Key
			known.addRow(&kept)
			return nil
		})
	return err
}
