package collection

import (
	"context"
	"strings"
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
	rows, err := pool.Query(ctx, `SELECT i.id::text, i.created, i.kind, COALESCE(i.parent_id::text, ''), i.name, COALESCE(i.year, 0), i.name_key, i.label,
			COALESCE(i.tmdb_id, ''), COALESCE(i.imdb_id, ''), COALESCE(i.season, -1), COALESCE(i.episode, -1), COALESCE(i.episode_last, -1),
			COALESCE(i.linked_to::text, ''), COALESCE(i.merged_into::text, ''), i.hidden_since IS NOT NULL, i.hidden_since,
			COALESCE(i.picture_location, ''), COALESCE(i.picture_key, ''), COALESCE(i.picture_version, ''),
			COALESCE(i.wide_location, ''), COALESCE(i.wide_key, ''), COALESCE(i.wide_version, ''), COALESCE(i.wide_width, 0), COALESCE(i.wide_height, 0),
			COALESCE(i.wide_lettering, false),
			COALESCE(e.chosen_by_hand, false), e.local_name IS NOT NULL, COALESCE(e.local_name, i.name), COALESCE(e.local_year, 0),
			COALESCE(e.manual_name, i.name), COALESCE(e.manual_year, 0), COALESCE(e.facts->>'title', '')
		FROM items i
		LEFT JOIN title_enrichment e ON e.item_id = i.id
		ORDER BY i.created`)
	if err != nil {
		return err
	}
	var loaded title
	var hiddenSince *time.Time
	var chosenByHand, hasLocalName bool
	var localName, manualName, localizedTitle string
	var localYear, manualYear int
	_, err = pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.created, &loaded.Kind, &loaded.Parent, &loaded.Name, &loaded.Year,
		&loaded.NameKey, &loaded.Label, &loaded.TMDB, &loaded.IMDb, &loaded.Season, &loaded.First, &loaded.Last,
		&loaded.LinkedTo, &loaded.MergedInto, &loaded.Hidden, &hiddenSince, &loaded.PictureLocation, &loaded.PictureKey, &loaded.PictureVersion,
		&loaded.Wide.Location, &loaded.Wide.Key, &loaded.Wide.Version, &loaded.Wide.Width, &loaded.Wide.Height, &loaded.Wide.Lettering,
		&chosenByHand, &hasLocalName, &localName, &localYear, &manualName, &manualYear, &localizedTitle},
		func() error {
			kept := loaded
			if kept.Hidden && hiddenSince != nil {
				kept.hiddenSince = *hiddenSince
			}
			// Keep scan identity strictly file-derived while preserving the
			// manually chosen (or provider-localized) display name and year on
			// write (and self-healing items if an older scanner overwrote them
			// during a rolling upgrade).
			if chosenByHand {
				kept.chosenByHand = true
				kept.displayDirty = kept.Name != manualName || kept.Year != manualYear
				kept.manualName = manualName
				kept.manualYear = manualYear
				kept.Name = localName
				kept.Year = localYear
			} else if hasLocalName {
				expected := strings.TrimSpace(localizedTitle)
				if expected == "" || kept.Name != expected {
					kept.displayDirty = true
				}
				kept.Name = localName
				kept.Year = localYear
			}
			hiddenSince = nil
			stored := kept.titleData
			kept.stored, kept.wasHidden = &stored, stored.Hidden
			known.addTitle(&kept)
			return nil
		})
	return err
}

func (known *catalogue) loadRows(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `SELECT id::text, item_id::text, location, store_key, object_etag, size, content_identity, read_key, state, awaited,
			lost_since_request, COALESCE(lost_location, ''), added_at, COALESCE(finished_state, ''), COALESCE(finished_location, ''), changed_scan
		FROM media_sources ORDER BY added_at, store_key, location, id`)
	if err != nil {
		return err
	}
	var loaded row
	_, err = pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.Title, &loaded.Location, &loaded.Key, &loaded.Token, &loaded.Size,
		&loaded.Identity, &loaded.ReadKey, &loaded.State, &loaded.Awaited, &loaded.lostSinceRequest, &loaded.lostLocation,
		&loaded.addedAt, &loaded.finishedState, &loaded.finishedLocation, &loaded.changedScan},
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
