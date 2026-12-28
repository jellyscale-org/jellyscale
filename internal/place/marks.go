package place

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is an id that names no listed title.
var ErrNotFound = errors.New("title not found")

// State is a person's kept place and watched state for one title.
type State struct {
	PositionMs int64
	Watched    bool
}

// markEntry records a manual watched or unwatched mark for a title.
type markEntry struct {
	titleID    string
	watched    bool
	markedAt   time.Time
	unmarkedAt *time.Time
}

// Mark sets watched or unwatched for a person on a film, episode (regular or
// special), season (its listed episodes), or show (its listed regular episodes,
// never specials). Joined titles resolve to the surviving title. An unknown or
// hidden id returns ErrNotFound.
func Mark(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string, watched bool) error {
	titleID = strings.ToLower(titleID)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // No-op after commit.

	var kept, kind string
	err = tx.QueryRow(ctx, `WITH RECURSIVE up AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		)
		SELECT t.id::text, t.kind
		FROM up JOIN items t ON t.id = up.id
		LEFT JOIN items p ON p.id = t.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		WHERE up.merged_into IS NULL AND t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`,
		titleID).Scan(&kept, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	targets, err := markTargets(ctx, tx, kept, kind, watched)
	if err != nil {
		return err
	}
	if len(targets) > 0 {
		var markedAt time.Time
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&markedAt); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO place_watched_marks (profile_id, title_id, watched, marked_at, unmarked_at)
			SELECT $1::uuid, id, $3, $4::timestamptz, CASE WHEN $3 THEN NULL ELSE $4::timestamptz END
			FROM unnest($2::uuid[]) AS id
			ON CONFLICT (profile_id, title_id) DO UPDATE SET
				watched = EXCLUDED.watched,
				marked_at = GREATEST(place_watched_marks.marked_at, EXCLUDED.marked_at),
				unmarked_at = CASE WHEN EXCLUDED.watched THEN place_watched_marks.unmarked_at
					ELSE GREATEST(place_watched_marks.unmarked_at, EXCLUDED.unmarked_at) END`,
			profileID, targets, watched, markedAt)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func markTargets(ctx context.Context, tx pgx.Tx, kept, kind string, watched bool) ([]string, error) {
	switch kind {
	case "film", "episode":
		return []string{kept}, nil
	case "season":
		rows, err := tx.Query(ctx, `WITH RECURSIVE seasons AS (
				SELECT id FROM items WHERE id = $1::uuid
				UNION
				SELECT i.id FROM items i JOIN seasons s ON i.merged_into = s.id
			)
			SELECT e.id::text FROM items e JOIN seasons s ON e.parent_id = s.id
			WHERE e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL`, kept)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[string])
	case "show":
		rows, err := tx.Query(ctx, `WITH RECURSIVE shows AS (
				SELECT id FROM items WHERE id = $1::uuid
				UNION
				SELECT i.id FROM items i JOIN shows sh ON i.merged_into = sh.id
			), seasons AS (
				SELECT r.id FROM items r JOIN shows sh ON r.parent_id = sh.id
				WHERE r.kind = 'season' AND r.season > 0 AND r.hidden_since IS NULL
				UNION
				SELECT i.id FROM items i JOIN seasons s ON i.merged_into = s.id
			)
			SELECT e.id::text FROM items e JOIN seasons s ON e.parent_id = s.id
			WHERE e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL`, kept)
		if err != nil {
			return nil, err
		}
		targets, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		// Record the show itself on a whole-show unmark so Continue watching
		// drops the show rather than falling back to its last finished episode.
		if !watched {
			targets = append(targets, kept)
		}
		return targets, nil
	default:
		return nil, ErrNotFound
	}
}

// States returns each requested title's kept position and watched state for the
// profile, resolving joined titles as one. Returned map keys are lower-cased
// forms of the requested IDs.
func States(ctx context.Context, pool *pgxpool.Pool, profileID string, titleIDs []string) (map[string]State, error) {
	out := make(map[string]State, len(titleIDs))
	if len(titleIDs) == 0 {
		return out, nil
	}
	asked := make([]string, len(titleIDs))
	for i, id := range titleIDs {
		lower := strings.ToLower(id)
		asked[i] = lower
		out[lower] = State{}
	}
	rows, err := pool.Query(ctx, `WITH RECURSIVE up AS (
			SELECT id AS asked, id, merged_into FROM items WHERE id = ANY($2::uuid[])
			UNION
			SELECT up.asked, i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		), kept AS (
			SELECT asked, id AS kept_id FROM up WHERE merged_into IS NULL
		), down AS (
			SELECT kept.asked, kept.kept_id, kept.kept_id AS id FROM kept
			UNION
			SELECT down.asked, down.kept_id, i.id FROM items i JOIN down ON i.merged_into = down.id
		), mapped AS (
			SELECT asked, kept_id, id FROM down
			UNION
			SELECT a.id AS asked, a.id AS kept_id, a.id FROM unnest($2::uuid[]) AS a(id)
			WHERE NOT EXISTS (SELECT 1 FROM down WHERE down.asked = a.id)
		), best_place AS (
			SELECT DISTINCT ON (m.asked) m.asked, p.position_ms, p.moved_at
			FROM mapped m JOIN places p ON p.profile_id = $1::uuid AND p.title_id = m.id
			ORDER BY m.asked, p.moved_at DESC, (p.title_id = m.kept_id) DESC
		), max_played AS (
			SELECT m.asked, max(p.played_at) AS played_at
			FROM mapped m JOIN places p ON p.profile_id = $1::uuid AND p.title_id = m.id
			WHERE p.played_at IS NOT NULL
			GROUP BY m.asked
		), best_mark AS (
			SELECT DISTINCT ON (m.asked) m.asked, w.watched, w.marked_at
			FROM mapped m JOIN place_watched_marks w ON w.profile_id = $1::uuid AND w.title_id = m.id
			ORDER BY m.asked, w.marked_at DESC, (w.title_id = m.kept_id) DESC
		)
		SELECT a.id::text, bp.position_ms, bp.moved_at, mp.played_at, bm.watched, bm.marked_at
		FROM unnest($2::uuid[]) AS a(id)
		LEFT JOIN best_place bp ON bp.asked = a.id
		LEFT JOIN max_played mp ON mp.asked = a.id
		LEFT JOIN best_mark bm ON bm.asked = a.id`, profileID, asked)
	if err != nil {
		return nil, err
	}
	var (
		id       string
		pos      *int64
		movedAt  *time.Time
		playedAt *time.Time
		watched  *bool
		markedAt *time.Time
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &pos, &movedAt, &playedAt, &watched, &markedAt}, func() error {
		var play *held
		if pos != nil && movedAt != nil {
			play = &held{positionMs: *pos, movedAt: *movedAt}
		}
		var mark *markEntry
		if watched != nil && markedAt != nil {
			mark = &markEntry{watched: *watched, markedAt: *markedAt}
		}
		out[id] = effectiveState(play, playedAt, mark)
		pos, movedAt, playedAt, watched, markedAt = nil, nil, nil, nil, nil
		return nil
	})
	return out, err
}

// effectiveState combines a title's newest play row, latest finish timestamp,
// and newest manual mark. A mark wins over any play move at or before markedAt;
// a play move strictly after markedAt supersedes the mark.
func effectiveState(play *held, maxPlayed *time.Time, mark *markEntry) State {
	if mark == nil {
		var pos int64
		if play != nil {
			pos = play.positionMs
		}
		return State{PositionMs: pos, Watched: maxPlayed != nil}
	}
	if play == nil || !play.movedAt.After(mark.markedAt) {
		return State{PositionMs: 0, Watched: mark.watched}
	}
	if mark.watched {
		return State{PositionMs: play.positionMs, Watched: maxPlayed != nil}
	}
	// After an unwatched mark, only a finish strictly after that mark counts as watched again.
	return State{PositionMs: play.positionMs, Watched: maxPlayed != nil && maxPlayed.After(mark.markedAt)}
}

func marksOf(ctx context.Context, pool *pgxpool.Pool, profileID string) ([]markEntry, error) {
	rows, err := pool.Query(ctx, `SELECT title_id::text, watched, marked_at, unmarked_at FROM place_watched_marks
		WHERE profile_id = $1::uuid`, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (markEntry, error) {
		var entry markEntry
		err := row.Scan(&entry.titleID, &entry.watched, &entry.markedAt, &entry.unmarkedAt)
		return entry, err
	})
}
