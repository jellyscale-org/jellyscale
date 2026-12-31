package place

import (
	"context"
	"errors"
	"slices"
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
	titleID  string
	watched  bool
	markedAt time.Time
}

// continueOverride records the Continue watching entry decided by Mark for a
// show at markedAt. When episodeID is empty, caughtUpAfter differentiates a
// show caught up by marking (comes back when a later episode arrives) from one
// cleared/unmarked (stays off until a regular episode's place moves strictly
// after markedAt).
type continueOverride struct {
	showID        string
	episodeID     string
	caughtUpAfter string
	at            time.Time
	markedAt      time.Time
}

// Mark sets watched or unwatched for a person on a film, episode (regular or
// special), regular season (its listed regular episodes), or show (its listed
// regular episodes, never specials). Naming the specials season (season 0)
// leaves specials untouched and answers nil. Joined titles resolve to the
// surviving title. An unknown or hidden id returns ErrNotFound.
func Mark(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string, watched bool) error {
	return MarkFiltered(ctx, pool, profileID, titleID, watched, nil)
}

// MarkFiltered is Mark with an optional per-episode access filter applied inside
// the transaction before writing marks or computing Continue watching
// transitions. When allow is non-nil, only episodes returned as true in its map
// are marked, and blocked/unapproved episodes are never modified or exposed.
func MarkFiltered(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string, watched bool,
	allow func(ctx context.Context, tx pgx.Tx, titleIDs []string) (map[string]bool, error)) error {
	titleID = strings.ToLower(titleID)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // No-op after commit.

	var kept, kind, showID string
	var seasonNum int
	err = tx.QueryRow(ctx, `WITH RECURSIVE up AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		)
		SELECT t.id::text, t.kind,
			COALESCE(CASE WHEN t.kind = 'show' THEN t.id
				WHEN t.kind = 'season' THEN p.id
				WHEN t.kind = 'episode' THEN g.id END::text, ''),
			COALESCE(CASE WHEN t.kind = 'season' THEN t.season
				WHEN t.kind = 'episode' THEN p.season ELSE 0 END, 0)
		FROM up JOIN items t ON t.id = up.id
		LEFT JOIN items p ON p.id = t.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		WHERE up.merged_into IS NULL AND t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`,
		titleID).Scan(&kept, &kind, &showID, &seasonNum)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	targets, err := markTargets(ctx, tx, kept, kind)
	if err != nil {
		return err
	}
	if allow != nil && len(targets) > 0 {
		allowed, err := allow(ctx, tx, targets)
		if err != nil {
			return err
		}
		filtered := make([]string, 0, len(targets))
		for _, id := range targets {
			if allowed[strings.ToLower(id)] {
				filtered = append(filtered, id)
			}
		}
		targets = filtered
	}
	if len(targets) == 0 {
		return nil
	}
	slices.Sort(targets)
	covered := make(map[string]bool, len(targets))
	for _, id := range targets {
		covered[id] = true
	}

	affectsShow := showID != "" && (kind == "show" || seasonNum > 0)
	var before showEntry
	var beforeState func(string) State
	if affectsShow {
		// Serialize concurrent marks on the same (profile, show) so each
		// Continue watching transition reads the previous committed decision.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || ':' || $2, 0))`,
			profileID, showID); err != nil {
			return err
		}
		before, beforeState, err = currentShowEntry(ctx, tx, profileID, showID)
		if err != nil {
			return err
		}
	}

	var markedAt time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&markedAt); err != nil {
		return err
	}
	// targets are sorted so overlapping multi-row upserts always lock in the
	// same order and cannot deadlock.
	_, err = tx.Exec(ctx, `INSERT INTO place_watched_marks (profile_id, title_id, watched, marked_at)
		SELECT $1::uuid, id, $3, $4::timestamptz
		FROM unnest($2::uuid[]) AS id
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			watched = EXCLUDED.watched,
			marked_at = GREATEST(place_watched_marks.marked_at, EXCLUDED.marked_at)`,
		profileID, targets, watched, markedAt)
	if err != nil {
		return err
	}

	if affectsShow && allow == nil {
		if err := applyShowTransition(ctx, tx, profileID, showID, kind, watched, covered, before, beforeState, markedAt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func markTargets(ctx context.Context, tx pgx.Tx, kept, kind string) ([]string, error) {
	switch kind {
	case "film", "episode":
		return []string{kept}, nil
	case "season":
		// Regular seasons only: season 0 (specials) follows the same rule as shows.
		rows, err := tx.Query(ctx, `WITH RECURSIVE seasons AS (
				SELECT id FROM items WHERE id = $1::uuid AND season > 0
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
		return pgx.CollectRows(rows, pgx.RowTo[string])
	default:
		return nil, ErrNotFound
	}
}

func applyShowTransition(ctx context.Context, tx pgx.Tx, profileID, showID, kind string,
	watched bool, covered map[string]bool, before showEntry, beforeState func(string) State, markedAt time.Time) error {
	at := before.at
	if at.IsZero() {
		at = markedAt
	}
	writeOverride := func(episodeID, caughtUpAfter *string) error {
		_, err := tx.Exec(ctx, `INSERT INTO place_continue_overrides (profile_id, show_id, episode_id, caught_up_after_episode_id, at, marked_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::timestamptz, $6::timestamptz)
			ON CONFLICT (profile_id, show_id) DO UPDATE SET
				episode_id = EXCLUDED.episode_id,
				caught_up_after_episode_id = EXCLUDED.caught_up_after_episode_id,
				at = EXCLUDED.at,
				marked_at = GREATEST(place_continue_overrides.marked_at, EXCLUDED.marked_at)`,
			profileID, showID, episodeID, caughtUpAfter, at, markedAt)
		return err
	}
	if !watched && kind == "show" {
		return writeOverride(nil, nil)
	}
	if !before.hasEntry {
		// Record a caught-up anchor once every regular episode is watched (also
		// lifting any prior stay-off override). Write stay-off only when this
		// request unmarks the stored caught-up anchor itself; partial marks and
		// unrelated unmarks must not overwrite or hide a show's kept place.
		allWatched, lastRegularID, err := showWatchedSummary(ctx, tx, profileID, showID)
		if err != nil {
			return err
		}
		if allWatched && lastRegularID != "" {
			return writeOverride(nil, &lastRegularID)
		}
		if !watched && before.caughtUpAfterID != "" && covered[before.caughtUpAfterID] {
			return writeOverride(nil, nil)
		}
		return nil
	}
	if watched {
		if !covered[before.episodeID] {
			return nil
		}
		nextID, err := firstLaterUnwatched(ctx, tx, profileID, before.episodeID)
		if err != nil {
			return err
		}
		if nextID == "" {
			lastID, err := lastRegularEpisode(ctx, tx, showID)
			if err != nil {
				return err
			}
			if lastID == "" {
				return writeOverride(nil, nil)
			}
			return writeOverride(nil, &lastID)
		}
		return writeOverride(&nextID, nil)
	}
	if before.partWay {
		if covered[before.episodeID] {
			return writeOverride(nil, nil)
		}
		return nil
	}
	if before.lastFinishedID != "" && covered[before.lastFinishedID] {
		ep := before.lastFinishedID
		return writeOverride(&ep, nil)
	}
	if before.fromOverride {
		// Only recompute when the unmark covers the episode this entry follows
		// and that episode was watched before this request; unmarking an
		// unrelated or never-watched episode leaves the entry as is.
		prevID, err := previousRegularEpisode(ctx, tx, before.episodeID)
		if err != nil {
			return err
		}
		if prevID == "" || !covered[prevID] || beforeState == nil || !beforeState(prevID).Watched {
			return nil
		}
		lastWatchedID, _, err := lastWatchedAndNext(ctx, tx, profileID, showID)
		if err != nil {
			return err
		}
		if lastWatchedID == "" {
			return writeOverride(nil, nil)
		}
		return writeOverride(&prevID, nil)
	}
	return nil
}

// States returns each requested title's kept position and watched state for the
// profile in a single query, resolving joined titles as one. Returned map keys
// are lower-cased forms of the requested IDs.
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

// WatchedTitleIDs returns the canonical IDs of all titles effectively watched
// by the profile (finished by playing or marked watched, and not since marked
// unwatched), resolving joined titles identically to States.
func WatchedTitleIDs(ctx context.Context, pool *pgxpool.Pool, profileID string) ([]string, error) {
	if profileID == "" {
		return nil, nil
	}
	rows, err := pool.Query(ctx, `WITH RECURSIVE touched AS (
			SELECT title_id FROM places WHERE profile_id = $1::uuid
			UNION
			SELECT title_id FROM place_watched_marks WHERE profile_id = $1::uuid
		), up AS (
			SELECT t.title_id AS orig, i.id, i.merged_into
			FROM touched t
			JOIN items i ON i.id = t.title_id
			UNION
			SELECT up.orig, i.id, i.merged_into
			FROM items i JOIN up ON i.id = up.merged_into
		), mapped AS (
			SELECT t.title_id AS orig, COALESCE(u.id, t.title_id) AS kept_id
			FROM touched t
			LEFT JOIN up u ON u.orig = t.title_id AND u.merged_into IS NULL
		), best_place AS (
			SELECT DISTINCT ON (m.kept_id) m.kept_id, p.position_ms, p.moved_at
			FROM mapped m JOIN places p ON p.profile_id = $1::uuid AND p.title_id = m.orig
			ORDER BY m.kept_id, p.moved_at DESC, (p.title_id = m.kept_id) DESC
		), max_played AS (
			SELECT m.kept_id, max(p.played_at) AS played_at
			FROM mapped m JOIN places p ON p.profile_id = $1::uuid AND p.title_id = m.orig
			WHERE p.played_at IS NOT NULL
			GROUP BY m.kept_id
		), best_mark AS (
			SELECT DISTINCT ON (m.kept_id) m.kept_id, w.watched, w.marked_at
			FROM mapped m JOIN place_watched_marks w ON w.profile_id = $1::uuid AND w.title_id = m.orig
			ORDER BY m.kept_id, w.marked_at DESC, (w.title_id = m.kept_id) DESC
		), ids AS (
			SELECT DISTINCT kept_id FROM mapped
		)
		SELECT ids.kept_id::text, bp.position_ms, bp.moved_at, mp.played_at, bm.watched, bm.marked_at
		FROM ids
		LEFT JOIN best_place bp ON bp.kept_id = ids.kept_id
		LEFT JOIN max_played mp ON mp.kept_id = ids.kept_id
		LEFT JOIN best_mark bm ON bm.kept_id = ids.kept_id`, profileID)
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
		out      []string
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
		if effectiveState(play, playedAt, mark).Watched {
			out = append(out, id)
		}
		pos, movedAt, playedAt, watched, markedAt = nil, nil, nil, nil, nil
		return nil
	})
	return out, err
}

// effectiveState combines a title's newest play row, latest finish timestamp,
// and newest manual mark. A mark wins over any play move at or before markedAt;
// a play move strictly after markedAt supersedes a mark's position, while a
// watched mark keeps watched=true until explicitly marked unwatched (matching a
// film finished by playing and later rewatched part-way).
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
		return State{PositionMs: play.positionMs, Watched: true}
	}
	// After an unwatched mark, only a finish strictly after that mark counts as watched again.
	return State{PositionMs: play.positionMs, Watched: maxPlayed != nil && maxPlayed.After(mark.markedAt)}
}

func marksOf(ctx context.Context, q querier, profileID string) ([]markEntry, error) {
	rows, err := q.Query(ctx, `SELECT title_id::text, watched, marked_at FROM place_watched_marks
		WHERE profile_id = $1::uuid`, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (markEntry, error) {
		var entry markEntry
		err := row.Scan(&entry.titleID, &entry.watched, &entry.markedAt)
		return entry, err
	})
}

func overridesOf(ctx context.Context, q querier, profileID string) ([]continueOverride, error) {
	rows, err := q.Query(ctx, `SELECT show_id::text, COALESCE(episode_id::text, ''), COALESCE(caught_up_after_episode_id::text, ''), at, marked_at
		FROM place_continue_overrides WHERE profile_id = $1::uuid`, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (continueOverride, error) {
		var entry continueOverride
		err := row.Scan(&entry.showID, &entry.episodeID, &entry.caughtUpAfter, &entry.at, &entry.markedAt)
		return entry, err
	})
}
