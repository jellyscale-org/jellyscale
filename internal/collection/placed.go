package collection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Placed is what Place needs of a title a person has a place in.
type Placed struct {
	// Kept is the title the ID resolves to after joins; Kind is its kind.
	Kept, Kind string
	// Listed: the title is in the lists, and so are an episode's season and show.
	Listed bool
	// ShowID is an episode's show, and ShowListed says the show is listed,
	// whether or not the episode is; "" and false for a film.
	ShowID     string
	ShowListed bool
	// Season is an episode's season number, 0 for the specials.
	Season int
	// Episode orders an episode in its season, as Season.episodes are ordered.
	Episode EpisodeOrder
}

// EpisodeOrder is what orders an episode in its season: its numbers, then its
// name by code point, then its id. One with no number follows those with one.
type EpisodeOrder struct {
	Number, Last *int
	Name, ID     string
}

// PlacedTitles are the titles the IDs resolve to, read for all of them at once,
// by the ID asked for. An ID that names no title is left out.
func PlacedTitles(ctx context.Context, pool *pgxpool.Pool, ids []string) (map[string]Placed, error) {
	rows, err := pool.Query(ctx, `WITH RECURSIVE up AS (
			SELECT id AS asked, id, merged_into FROM items WHERE id = ANY($1::uuid[])
			UNION
			SELECT up.asked, i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		)
		SELECT up.asked::text, t.id::text, t.kind,
			t.hidden_since IS NULL AND s.hidden_since IS NULL AND g.hidden_since IS NULL,
			COALESCE(g.id::text, ''), g.id IS NOT NULL AND g.hidden_since IS NULL,
			COALESCE(s.season, 0), t.episode, t.episode_last, t.name
		FROM up JOIN items t ON t.id = up.id
		LEFT JOIN items s ON t.kind = 'episode' AND s.id = t.parent_id
		LEFT JOIN items g ON g.id = s.parent_id
		WHERE up.merged_into IS NULL`, ids)
	if err != nil {
		return nil, err
	}
	found := map[string]Placed{}
	var asked string
	var each Placed
	_, err = pgx.ForEachRow(rows, []any{&asked, &each.Kept, &each.Kind, &each.Listed, &each.ShowID, &each.ShowListed,
		&each.Season, &each.Episode.Number, &each.Episode.Last, &each.Episode.Name}, func() error {
		each.Episode.ID = each.Kept
		found[asked] = each
		each = Placed{}
		return nil
	})
	return found, err
}

// NextEpisode is a show's next listed regular episode, and when it was first
// listed: when its earliest file was first found.
type NextEpisode struct {
	ID          string
	FirstListed time.Time
}

// NextEpisodes are, for each episode ID, the first listed regular episode after
// it in its show's order, read for all of them at once. One after an episode
// has a number above that episode's last in its season, or none, or is in a
// later season. An episode with nothing after it is left out.
//
// shortcut: a renamed file keeps its first time, so its episode can sort lower than its arrival; store a listed time on items if viewers notice.
func NextEpisodes(ctx context.Context, pool *pgxpool.Pool, episodeIDs []string) (map[string]NextEpisode, error) {
	rows, err := pool.Query(ctx, `SELECT a.id::text, next.id::text, next.first_listed
		FROM items a JOIN items s ON s.id = a.parent_id
		CROSS JOIN LATERAL (
			SELECT e.id, (SELECT min(m.added_at) FROM media_sources m WHERE m.item_id = e.id) AS first_listed
			FROM items r JOIN items e ON e.parent_id = r.id
			WHERE r.parent_id = s.parent_id AND r.kind = 'season' AND r.season > 0
				AND r.hidden_since IS NULL AND r.merged_into IS NULL
				AND e.kind = 'episode' AND e.hidden_since IS NULL
				AND (r.season > s.season OR r.season = s.season AND CASE
					WHEN a.episode IS NOT NULL THEN e.episode IS NULL OR e.episode > COALESCE(a.episode_last, a.episode)
					ELSE e.episode IS NULL AND (e.name COLLATE "C", e.id) > (a.name COLLATE "C", a.id) END)
			ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id
			LIMIT 1
		) AS next
		WHERE a.id = ANY($1::uuid[]) AND a.kind = 'episode'`, episodeIDs)
	if err != nil {
		return nil, err
	}
	found := map[string]NextEpisode{}
	var after string
	var next NextEpisode
	_, err = pgx.ForEachRow(rows, []any{&after, &next.ID, &next.FirstListed}, func() error {
		found[after] = next
		return nil
	})
	return found, err
}

// StartLengths are, for each title, the length of the version Play starts on a
// device that plays every version: the read one with a present copy, an HDR
// picture before an SDR one, then the largest picture, the earliest listed
// first. Read for all of them at once. A title with no such version, or whose
// version's length isn't known, is left out.
func StartLengths(ctx context.Context, pool *pgxpool.Pool, titleIDs []string) (map[string]int64, error) {
	rows, err := pool.Query(ctx, `WITH listed AS (
			SELECT DISTINCT ON (item_id, reading_id) item_id, reading_id, added_at, id
			FROM checked_sources WHERE item_id = ANY($1::uuid[]) AND state IN ('present', 'held')
			ORDER BY item_id, reading_id, added_at, id
		), playable AS (
			SELECT DISTINCT ON (item_id, reading_id) item_id, reading_id, length_ms,
				COALESCE(tracks->'picture'->>'transfer' IN ('smpte2084', 'arib-std-b67')
					OR jsonb_typeof(tracks->'picture'->'dolbyVision') = 'object', false) AS hdr,
				COALESCE((tracks->'picture'->>'width')::bigint * (tracks->'picture'->>'height')::bigint, 0) AS pixels
			FROM checked_sources WHERE item_id = ANY($1::uuid[]) AND state = 'present' AND reading_state = 'read'
			ORDER BY item_id, reading_id, added_at, id
		)
		SELECT item_id::text, length_ms FROM (
			SELECT DISTINCT ON (l.item_id) l.item_id, p.length_ms
			FROM listed l JOIN playable p USING (item_id, reading_id)
			ORDER BY l.item_id, p.hdr DESC, p.pixels DESC, l.added_at, l.id
		) AS started WHERE length_ms IS NOT NULL`, titleIDs)
	if err != nil {
		return nil, err
	}
	lengths := map[string]int64{}
	var id string
	var length int64
	_, err = pgx.ForEachRow(rows, []any{&id, &length}, func() error {
		lengths[id] = length
		return nil
	})
	return lengths, err
}
