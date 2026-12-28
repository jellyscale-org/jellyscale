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
			SELECT id AS asked, id, merged_into FROM items WHERE id = ANY($1::uuid[])
			UNION
			SELECT up.asked, i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		), kept AS (
			SELECT asked, id AS kept_id FROM up WHERE merged_into IS NULL
		), down AS (
			SELECT kept.asked, kept.kept_id, kept.kept_id AS id FROM kept
			UNION
			SELECT down.asked, down.kept_id, i.id FROM items i JOIN down ON i.merged_into = down.id
		)
		SELECT asked::text, kept_id::text, id::text FROM down`, asked)
	if err != nil {
		return nil, err
	}
	type link struct{ asked, kept, id string }
	keptByAsked := map[string]string{}
	keptByID := map[string]string{}
	allIDs := make([]string, 0, len(asked))
	seenID := map[string]bool{}
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (link, error) {
		var l link
		err := row.Scan(&l.asked, &l.kept, &l.id)
		return l, err
	})
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		keptByAsked[l.asked] = l.kept
		keptByID[l.id] = l.kept
		if !seenID[l.id] {
			seenID[l.id] = true
			allIDs = append(allIDs, l.id)
		}
	}
	// Fall back to direct lookup for IDs not present in items.
	for _, id := range asked {
		if _, ok := keptByAsked[id]; !ok {
			keptByAsked[id] = id
			keptByID[id] = id
			if !seenID[id] {
				seenID[id] = true
				allIDs = append(allIDs, id)
			}
		}
	}

	pRows, err := pool.Query(ctx, `SELECT title_id::text, position_ms, moved_at, played_at FROM places
		WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[])`, profileID, allIDs)
	if err != nil {
		return nil, err
	}
	places, err := pgx.CollectRows(pRows, func(row pgx.CollectableRow) (held, error) {
		var p held
		err := row.Scan(&p.titleID, &p.positionMs, &p.movedAt, &p.playedAt)
		return p, err
	})
	if err != nil {
		return nil, err
	}

	mRows, err := pool.Query(ctx, `SELECT title_id::text, watched, marked_at FROM place_watched_marks
		WHERE profile_id = $1::uuid AND title_id = ANY($2::uuid[])`, profileID, allIDs)
	if err != nil {
		return nil, err
	}
	marks, err := pgx.CollectRows(mRows, func(row pgx.CollectableRow) (markEntry, error) {
		var m markEntry
		err := row.Scan(&m.titleID, &m.watched, &m.markedAt)
		return m, err
	})
	if err != nil {
		return nil, err
	}

	latestPlace := map[string]held{}
	maxPlayed := map[string]time.Time{}
	for _, p := range places {
		kept := keptByID[p.titleID]
		if before, seen := latestPlace[kept]; !seen || p.movedAt.After(before.movedAt) ||
			p.movedAt.Equal(before.movedAt) && p.titleID == kept {
			latestPlace[kept] = p
		}
		if p.playedAt != nil {
			if before, seen := maxPlayed[kept]; !seen || p.playedAt.After(before) {
				maxPlayed[kept] = *p.playedAt
			}
		}
	}
	latestMark := map[string]markEntry{}
	for _, m := range marks {
		kept := keptByID[m.titleID]
		if before, seen := latestMark[kept]; !seen || m.markedAt.After(before.markedAt) ||
			m.markedAt.Equal(before.markedAt) && m.titleID == kept {
			latestMark[kept] = m
		}
	}

	for _, id := range asked {
		kept := keptByAsked[id]
		var play *held
		if p, ok := latestPlace[kept]; ok {
			cp := p
			play = &cp
		}
		var played *time.Time
		if t, ok := maxPlayed[kept]; ok {
			cp := t
			played = &cp
		}
		var mark *markEntry
		if m, ok := latestMark[kept]; ok {
			cp := m
			mark = &cp
		}
		out[id] = effectiveState(play, played, mark)
	}
	return out, nil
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
