package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kept is where a title's kept track choice is stored: under these ids, which
// for an episode are its show's.
type Kept struct {
	Under []string
	Film  bool
}

// KeptUnder answers it for each of the titles in one statement, by title id; a
// title that is not listed has no entry.
func KeptUnder(ctx context.Context, pool *pgxpool.Pool, titleIDs []string) (map[string]Kept, error) {
	rows, err := pool.Query(ctx, `WITH RECURSIVE asked AS (
			SELECT i.id AS title, COALESCE(season.parent_id, i.id) AS under, i.kind = 'film' AS film
			FROM items i LEFT JOIN items season ON season.id = i.parent_id WHERE i.id = ANY($1::uuid[])
		), up AS (
			SELECT asked.title, asked.film, i.id, i.merged_into FROM asked JOIN items i ON i.id = asked.under
			UNION
			SELECT up.title, up.film, i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		), down AS (
			SELECT title, film, id FROM up WHERE merged_into IS NULL
			UNION
			SELECT down.title, down.film, i.id FROM items i JOIN down ON i.merged_into = down.id
		)
		SELECT title::text, film, id::text FROM down`, titleIDs)
	if err != nil {
		return nil, err
	}
	found := map[string]Kept{}
	var title, id string
	var film bool
	_, err = pgx.ForEachRow(rows, []any{&title, &film, &id}, func() error {
		found[title] = Kept{Under: append(found[title].Under, id), Film: film}
		return nil
	})
	return found, err
}

// PickedTrack is the track a choice kept under titleID names, which for a show
// is a track of one of its episodes, and says whether the title is a film. It
// answers ErrTrackGone or ErrBeingChecked as LookUpTrack does.
func PickedTrack(ctx context.Context, pool *pgxpool.Pool, titleID, trackID string) (track Track, film bool, err error) {
	var holder string
	list, _, _, _ := ParseTrackID(trackID)
	err = pool.QueryRow(ctx, `WITH titles AS (
			SELECT i.id FROM items i LEFT JOIN items season ON season.id = i.parent_id
			WHERE i.id = $1::uuid OR season.parent_id = $1::uuid
		)
		SELECT COALESCE((SELECT c.item_id FROM checked_sources c WHERE c.item_id IN (SELECT id FROM titles)
				AND c.track_list_id::text = $2 LIMIT 1),
			(SELECT c.item_id FROM checked_sources c JOIN side_files s ON s.media_source_id = c.id
				JOIN readings r ON r.id = s.reading_id
				WHERE c.item_id IN (SELECT id FROM titles) AND r.track_list_id::text = $2 LIMIT 1),
			$1::uuid)::text,
			EXISTS (SELECT 1 FROM items WHERE id = $1::uuid AND kind = 'film')`, titleID, list).Scan(&holder, &film)
	if err != nil {
		return Track{}, false, err
	}
	track, err = LookUpTrack(ctx, pool, holder, trackID)
	return track, film, err
}
