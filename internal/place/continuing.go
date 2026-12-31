package place

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// ErrNotThisList is a cursor this list didn't give.
var ErrNotThisList = errors.New("not a cursor of Continue watching")

// querier is satisfied by both *pgxpool.Pool and pgx.Tx.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Continuing is a title a person can carry on with.
type Continuing struct {
	// TitleID is what plays: the film, or the show's episode or special.
	TitleID string
	// PositionMs is the person's place in TitleID, 0 for none.
	PositionMs int64
	// At orders the list, newest first.
	At time.Time
	// key breaks ties of At: the film, the show for a show's episode, the
	// special itself.
	key string
}

// ContinuingPage is a part of a person's Continue watching.
type ContinuingPage struct {
	Entries []Continuing
	Next    string // The cursor of the first entry after the page, "" at the end.
}

// held is a person's place in one title.
type held struct {
	titleID    string
	positionMs int64
	movedAt    time.Time
	playedAt   *time.Time
}

// hiddenEntry records when a person removed a title from Continue watching.
type hiddenEntry struct {
	titleID  string
	hiddenAt time.Time
}

// showEntry describes a show's current Continue watching entry for transition
// decisions inside Mark.
type showEntry struct {
	hasEntry        bool
	episodeID       string
	positionMs      int64
	at              time.Time
	partWay         bool
	fromOverride    bool
	lastFinishedID  string
	caughtUpAfterID string
}

// partWay is stopped part-way since the title was last watched to its end.
func (place held) partWay() bool {
	return place.positionMs > 0 && (place.playedAt == nil || !place.playedAt.After(place.movedAt))
}

// finish is a place that a watch to the end set.
func (place held) finish() bool {
	return place.positionMs == 0 && place.playedAt != nil && place.playedAt.Equal(place.movedAt)
}

// Hide removes a film, show, or special episode from the person's Continue
// watching without changing their saved place. A regular episode resolves to
// its show so removing either a part-way episode or a next-episode entry hides
// the whole show; a special stays separate. Unknown ids and seasons change
// nothing.
func Hide(ctx context.Context, pool *pgxpool.Pool, profileID, titleID string) error {
	titleID = strings.ToLower(titleID)
	titles, err := collection.PlacedTitles(ctx, pool, []string{titleID})
	if err != nil {
		return err
	}
	target := hideTarget(titles, titleID)
	if target == "" {
		return nil
	}
	_, err = pool.Exec(ctx, `INSERT INTO continue_watching_hidden (profile_id, title_id, hidden_at)
		VALUES ($1::uuid, $2::uuid, clock_timestamp())
		ON CONFLICT (profile_id, title_id) DO UPDATE SET
			hidden_at = GREATEST(continue_watching_hidden.hidden_at, EXCLUDED.hidden_at)`,
		profileID, target)
	return err
}

func hideTarget(titles map[string]collection.Placed, titleID string) string {
	placed, known := titles[strings.ToLower(titleID)]
	if !known {
		return ""
	}
	switch placed.Kind {
	case "film", "show":
		return placed.Kept
	case "episode":
		if placed.Season == 0 {
			return placed.Kept
		}
		return placed.ShowID
	default:
		return ""
	}
}

// ContinueWatching is one page of what the person can carry on with: each film
// and special stopped part-way, and each show at the regular episode stopped
// part-way or the next one, newest first. Only listed titles are named, and
// the page is cut after they are chosen.
func ContinueWatching(ctx context.Context, pool *pgxpool.Pool, profileID, from string, limit int) (ContinuingPage, error) {
	return ContinueWatchingFiltered(ctx, pool, profileID, from, limit, nil)
}

// ContinueWatchingFiltered is ContinueWatching filtered by allow before paging
// when allow is non-nil. allow receives all candidate TitleIDs once and returns
// the set allowed to remain before cursor and limit are applied.
func ContinueWatchingFiltered(ctx context.Context, pool *pgxpool.Pool, profileID, from string, limit int, allow func(titleIDs []string) (map[string]bool, error)) (ContinuingPage, error) {
	var start cursor
	if from != "" {
		var err error
		if start, err = decodeCursor(from); err != nil {
			return ContinuingPage{}, err
		}
	}
	places, err := placesOf(ctx, pool, profileID)
	if err != nil {
		return ContinuingPage{}, err
	}
	if len(places) == 0 {
		return ContinuingPage{}, nil
	}
	marks, err := marksOf(ctx, pool, profileID)
	if err != nil {
		return ContinuingPage{}, err
	}
	overrides, err := overridesOf(ctx, pool, profileID)
	if err != nil {
		return ContinuingPage{}, err
	}
	hidden, err := hiddenOf(ctx, pool, profileID)
	if err != nil {
		return ContinuingPage{}, err
	}
	ids := collectIDs(places, marks, overrides, hidden)
	titles, err := queryPlacedTitles(ctx, pool, ids)
	if err != nil {
		return ContinuingPage{}, err
	}
	markByKept := resolvedMarks(marks, titles)
	ovByShow := resolvedOverrides(overrides, titles)
	hiddenAt := resolvedHidden(hidden, titles)
	entries := alone(places, titles, markByKept, hiddenAt)
	shown, _, err := resolveShows(ctx, pool, places, titles, markByKept, ovByShow, hiddenAt, "")
	if err != nil {
		return ContinuingPage{}, err
	}
	entries = append(entries, shown...)
	if allow != nil && len(entries) > 0 {
		candidateIDs := make([]string, len(entries))
		for i, entry := range entries {
			candidateIDs[i] = entry.TitleID
		}
		allowed, err := allow(candidateIDs)
		if err != nil {
			return ContinuingPage{}, err
		}
		filtered := make([]Continuing, 0, len(entries))
		for _, entry := range entries {
			if allowed[strings.ToLower(entry.TitleID)] {
				filtered = append(filtered, entry)
			}
		}
		entries = filtered
	}
	slices.SortFunc(entries, func(one, other Continuing) int {
		return cmp.Or(other.At.Compare(one.At), cmp.Compare(one.key, other.key))
	})
	return cut(entries, start, limit)
}

// ShowContinueEpisode returns the regular episode a person can carry on with
// for one listed show (stopped part-way or next after the last finished or
// watched regular episode), ignoring Continue watching removals so a title page
// still knows where the person was. Returns nil when there is no carry-on
// episode.
func ShowContinueEpisode(ctx context.Context, pool *pgxpool.Pool, profileID, showID string) (*Continuing, error) {
	showID = strings.ToLower(showID)
	places, err := placesOf(ctx, pool, profileID)
	if err != nil {
		return nil, err
	}
	marks, err := marksOf(ctx, pool, profileID)
	if err != nil {
		return nil, err
	}
	overrides, err := overridesOf(ctx, pool, profileID)
	if err != nil {
		return nil, err
	}
	if len(places) == 0 && len(marks) == 0 && len(overrides) == 0 {
		return nil, nil
	}
	ids := collectIDs(places, marks, overrides, nil)
	ids = append(ids, showID)
	titles, err := queryPlacedTitles(ctx, pool, ids)
	if err != nil {
		return nil, err
	}
	keptShow := showID
	if placed, ok := titles[showID]; ok {
		keptShow = placed.Kept
	}
	markByKept := resolvedMarks(marks, titles)
	ovByShow := resolvedOverrides(overrides, titles)
	shown, effState, err := resolveShows(ctx, pool, places, titles, markByKept, ovByShow, nil, keptShow)
	if err != nil {
		return nil, err
	}
	if len(shown) > 0 {
		entry := shown[0]
		return &entry, nil
	}
	return fallbackShowEpisode(ctx, pool, keptShow, effState)
}

func currentShowEntry(ctx context.Context, tx pgx.Tx, profileID, showID string) (showEntry, func(string) State, error) {
	places, err := placesOf(ctx, tx, profileID)
	if err != nil || len(places) == 0 {
		return showEntry{}, nil, err
	}
	marks, err := marksOf(ctx, tx, profileID)
	if err != nil {
		return showEntry{}, nil, err
	}
	overrides, err := overridesOf(ctx, tx, profileID)
	if err != nil {
		return showEntry{}, nil, err
	}
	hidden, err := hiddenOf(ctx, tx, profileID)
	if err != nil {
		return showEntry{}, nil, err
	}
	ids := collectIDs(places, marks, overrides, hidden)
	ids = append(ids, showID)
	titles, err := queryPlacedTitles(ctx, tx, ids)
	if err != nil {
		return showEntry{}, nil, err
	}
	keptShow := showID
	if placed, ok := titles[showID]; ok {
		keptShow = placed.Kept
	}
	markByKept := resolvedMarks(marks, titles)
	ovByShow := resolvedOverrides(overrides, titles)
	hiddenAt := resolvedHidden(hidden, titles)
	_, effState, meta, err := resolveShowsWithMeta(ctx, tx, places, titles, markByKept, ovByShow, hiddenAt, keptShow)
	if err != nil {
		return showEntry{}, nil, err
	}
	return meta[keptShow], effState, nil
}

// fallbackShowEpisode finds the first unwatched regular episode after the last
// watched regular episode when the show has play history but no active Continue
// watching entry (for example after unmarking a part-way episode).
func fallbackShowEpisode(ctx context.Context, q querier, showID string, effState func(string) State) (*Continuing, error) {
	rows, err := q.Query(ctx, `SELECT e.id::text
		FROM items r JOIN items e ON e.parent_id = r.id
		WHERE r.parent_id = $1::uuid AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
			AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id`, showID)
	if err != nil {
		return nil, err
	}
	eps, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	lastWatched := -1
	for i, epID := range eps {
		if effState(epID).Watched {
			lastWatched = i
		}
	}
	if lastWatched < 0 || lastWatched+1 >= len(eps) {
		return nil, nil
	}
	nextID := eps[lastWatched+1]
	return &Continuing{TitleID: nextID, PositionMs: effState(nextID).PositionMs, key: showID}, nil
}

// showWatchedSummary reports whether every listed regular episode of showID is
// effectively watched, along with the last listed regular episode id in show
// order.
func showWatchedSummary(ctx context.Context, tx pgx.Tx, profileID, showID string) (allWatched bool, lastRegularID string, err error) {
	rows, err := tx.Query(ctx, `SELECT e.id::text
		FROM items r JOIN items e ON e.parent_id = r.id
		WHERE r.parent_id = $1::uuid AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
			AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id`, showID)
	if err != nil {
		return false, "", err
	}
	eps, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(eps) == 0 {
		return false, "", err
	}
	places, err := placesOf(ctx, tx, profileID)
	if err != nil {
		return false, "", err
	}
	marks, err := marksOf(ctx, tx, profileID)
	if err != nil {
		return false, "", err
	}
	titles, err := queryPlacedTitles(ctx, tx, collectIDs(places, marks, nil, nil))
	if err != nil {
		return false, "", err
	}
	markByKept := resolvedMarks(marks, titles)
	latestPlace, maxPlayed := indexPlaces(places, titles)
	allWatched = true
	for _, epID := range eps {
		if !lookupState(epID, latestPlace, maxPlayed, markByKept).Watched {
			allWatched = false
			break
		}
	}
	return allWatched, eps[len(eps)-1], nil
}

// previousRegularEpisode returns the listed regular episode immediately before
// episodeID in its show's order, or "" when episodeID is the first.
func previousRegularEpisode(ctx context.Context, tx pgx.Tx, episodeID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT e.id::text
		FROM items a
		JOIN items s ON s.id = a.parent_id
		JOIN items r ON r.parent_id = s.parent_id AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
		JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		WHERE a.id = $1::uuid AND a.kind = 'episode'
			AND (r.season < s.season OR r.season = s.season AND CASE
				WHEN a.episode IS NOT NULL THEN e.episode IS NOT NULL AND COALESCE(e.episode_last, e.episode) < a.episode
				ELSE e.episode IS NOT NULL OR (e.name COLLATE "C", e.id) < (a.name COLLATE "C", a.id) END)
		ORDER BY r.season DESC, e.episode DESC NULLS FIRST, e.episode_last DESC NULLS FIRST, e.name COLLATE "C" DESC, e.id DESC
		LIMIT 1`, episodeID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// laterListedEpisodes returns all listed regular episodes after each episodeID
// in its show's order.
func laterListedEpisodes(ctx context.Context, q querier, episodeIDs []string) (map[string][]collection.NextEpisode, error) {
	if len(episodeIDs) == 0 {
		return map[string][]collection.NextEpisode{}, nil
	}
	rows, err := q.Query(ctx, `SELECT a.id::text, e.id::text,
			(SELECT min(m.added_at) FROM media_sources m WHERE m.item_id = e.id) AS first_listed
		FROM items a
		JOIN items s ON s.id = a.parent_id
		JOIN items r ON r.parent_id = s.parent_id AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
		JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		WHERE a.id = ANY($1::uuid[]) AND a.kind = 'episode'
			AND (r.season > s.season OR r.season = s.season AND CASE
				WHEN a.episode IS NOT NULL THEN e.episode IS NULL OR e.episode > COALESCE(a.episode_last, a.episode)
				ELSE e.episode IS NULL AND (e.name COLLATE "C", e.id) > (a.name COLLATE "C", a.id) END)
		ORDER BY a.id, r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id`, episodeIDs)
	if err != nil {
		return nil, err
	}
	found := map[string][]collection.NextEpisode{}
	var after string
	var next collection.NextEpisode
	_, err = pgx.ForEachRow(rows, []any{&after, &next.ID, &next.FirstListed}, func() error {
		found[after] = append(found[after], next)
		next = collection.NextEpisode{}
		return nil
	})
	return found, err
}

// lastRegularEpisode returns the last listed regular episode of showID in show
// order, or "" when the show has none.
func lastRegularEpisode(ctx context.Context, q querier, showID string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT e.id::text
		FROM items r JOIN items e ON e.parent_id = r.id
		WHERE r.parent_id = $1::uuid AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
			AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		ORDER BY r.season DESC, e.episode DESC NULLS FIRST, e.episode_last DESC NULLS FIRST, e.name COLLATE "C" DESC, e.id DESC
		LIMIT 1`, showID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// lastWatchedAndNext returns the last effectively watched regular episode in
// showID and the regular episode immediately following it (if any).
func lastWatchedAndNext(ctx context.Context, tx pgx.Tx, profileID, showID string) (lastWatchedID, nextID string, err error) {
	rows, err := tx.Query(ctx, `SELECT e.id::text
		FROM items r JOIN items e ON e.parent_id = r.id
		WHERE r.parent_id = $1::uuid AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
			AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id`, showID)
	if err != nil {
		return "", "", err
	}
	eps, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(eps) == 0 {
		return "", "", err
	}
	places, err := placesOf(ctx, tx, profileID)
	if err != nil {
		return "", "", err
	}
	marks, err := marksOf(ctx, tx, profileID)
	if err != nil {
		return "", "", err
	}
	titles, err := queryPlacedTitles(ctx, tx, collectIDs(places, marks, nil, nil))
	if err != nil {
		return "", "", err
	}
	markByKept := resolvedMarks(marks, titles)
	latestPlace, maxPlayed := indexPlaces(places, titles)
	lastIdx := -1
	for i, epID := range eps {
		if lookupState(epID, latestPlace, maxPlayed, markByKept).Watched {
			lastIdx = i
		}
	}
	if lastIdx < 0 {
		return "", "", nil
	}
	lastWatchedID = eps[lastIdx]
	if lastIdx+1 < len(eps) {
		nextID = eps[lastIdx+1]
	}
	return lastWatchedID, nextID, nil
}

// firstLaterUnwatched returns the first listed regular episode after episodeID
// in show order that is currently unwatched for profileID (using the post-mark
// state inside Mark's transaction).
func firstLaterUnwatched(ctx context.Context, tx pgx.Tx, profileID, episodeID string) (string, error) {
	rows, err := tx.Query(ctx, `SELECT e.id::text
		FROM items a
		JOIN items s ON s.id = a.parent_id
		JOIN items r ON r.parent_id = s.parent_id AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
		JOIN items e ON e.parent_id = r.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		WHERE a.id = $1::uuid AND a.kind = 'episode'
			AND (r.season > s.season OR r.season = s.season AND CASE
				WHEN a.episode IS NOT NULL THEN e.episode IS NULL OR e.episode > COALESCE(a.episode_last, a.episode)
				ELSE e.episode IS NULL AND (e.name COLLATE "C", e.id) > (a.name COLLATE "C", a.id) END)
		ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id`, episodeID)
	if err != nil {
		return "", err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(candidates) == 0 {
		return "", err
	}
	places, err := placesOf(ctx, tx, profileID)
	if err != nil {
		return "", err
	}
	marks, err := marksOf(ctx, tx, profileID)
	if err != nil {
		return "", err
	}
	ids := collectIDs(places, marks, nil, nil)
	titles, err := queryPlacedTitles(ctx, tx, ids)
	if err != nil {
		return "", err
	}
	markByKept := resolvedMarks(marks, titles)
	latestPlace, maxPlayed := indexPlaces(places, titles)
	for _, candID := range candidates {
		if !lookupState(candID, latestPlace, maxPlayed, markByKept).Watched {
			return candID, nil
		}
	}
	return "", nil
}

func collectIDs(places []held, marks []markEntry, overrides []continueOverride, hidden []hiddenEntry) []string {
	ids := make([]string, 0, len(places)+len(marks)+len(overrides)*2+len(hidden))
	for _, p := range places {
		ids = append(ids, p.titleID)
	}
	for _, m := range marks {
		ids = append(ids, m.titleID)
	}
	for _, ov := range overrides {
		ids = append(ids, ov.showID)
		if ov.episodeID != "" {
			ids = append(ids, ov.episodeID)
		}
		if ov.caughtUpAfter != "" {
			ids = append(ids, ov.caughtUpAfter)
		}
	}
	for _, h := range hidden {
		ids = append(ids, h.titleID)
	}
	return ids
}

func placesOf(ctx context.Context, q querier, profileID string) ([]held, error) {
	rows, err := q.Query(ctx, `SELECT title_id::text, position_ms, moved_at, played_at FROM places
		WHERE profile_id = $1::uuid`, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var place held
		err := row.Scan(&place.titleID, &place.positionMs, &place.movedAt, &place.playedAt)
		return place, err
	})
}

func hiddenOf(ctx context.Context, q querier, profileID string) ([]hiddenEntry, error) {
	rows, err := q.Query(ctx, `SELECT title_id::text, hidden_at FROM continue_watching_hidden
		WHERE profile_id = $1::uuid`, profileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (hiddenEntry, error) {
		var entry hiddenEntry
		err := row.Scan(&entry.titleID, &entry.hiddenAt)
		return entry, err
	})
}

func queryPlacedTitles(ctx context.Context, q querier, ids []string) (map[string]collection.Placed, error) {
	if len(ids) == 0 {
		return map[string]collection.Placed{}, nil
	}
	rows, err := q.Query(ctx, `WITH RECURSIVE up AS (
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
	found := map[string]collection.Placed{}
	var asked string
	var each collection.Placed
	_, err = pgx.ForEachRow(rows, []any{&asked, &each.Kept, &each.Kind, &each.Listed, &each.ShowID, &each.ShowListed,
		&each.Season, &each.Episode.Number, &each.Episode.Last, &each.Episode.Name}, func() error {
		each.Episode.ID = each.Kept
		found[asked] = each
		each = collection.Placed{}
		return nil
	})
	return found, err
}

func queryNextEpisodes(ctx context.Context, q querier, episodeIDs []string) (map[string]collection.NextEpisode, error) {
	if len(episodeIDs) == 0 {
		return map[string]collection.NextEpisode{}, nil
	}
	rows, err := q.Query(ctx, `SELECT a.id::text, next.id::text, next.first_listed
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
	found := map[string]collection.NextEpisode{}
	var after string
	var next collection.NextEpisode
	_, err = pgx.ForEachRow(rows, []any{&after, &next.ID, &next.FirstListed}, func() error {
		found[after] = next
		next = collection.NextEpisode{}
		return nil
	})
	return found, err
}

// resolvedHidden maps each removal to the title it resolves to after joins,
// keeping the latest hidden_at when joined titles each have one.
func resolvedHidden(rows []hiddenEntry, titles map[string]collection.Placed) map[string]time.Time {
	if len(rows) == 0 {
		return nil
	}
	resolved := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		kept := row.titleID
		if title, known := titles[row.titleID]; known {
			kept = title.Kept
		}
		if before, seen := resolved[kept]; !seen || row.hiddenAt.After(before) {
			resolved[kept] = row.hiddenAt
		}
	}
	return resolved
}

// resolvedMarks maps each manual mark to the title it resolves to after joins,
// keeping the newest marked_at (and the kept title's own row on a tie).
func resolvedMarks(rows []markEntry, titles map[string]collection.Placed) map[string]markEntry {
	if len(rows) == 0 {
		return nil
	}
	resolved := make(map[string]markEntry, len(rows))
	for _, row := range rows {
		kept := row.titleID
		if title, known := titles[row.titleID]; known {
			kept = title.Kept
		}
		if before, seen := resolved[kept]; !seen || row.markedAt.After(before.markedAt) ||
			row.markedAt.Equal(before.markedAt) && row.titleID == kept {
			resolved[kept] = row
		}
	}
	return resolved
}

// resolvedOverrides maps each show Continue watching override to the kept show
// id after joins, keeping the newest marked_at (and the kept show's own row on
// a tie), and resolves any non-empty episodeID to its kept episode id.
func resolvedOverrides(rows []continueOverride, titles map[string]collection.Placed) map[string]continueOverride {
	if len(rows) == 0 {
		return nil
	}
	resolved := make(map[string]continueOverride, len(rows))
	for _, row := range rows {
		keptShow := row.showID
		if title, known := titles[row.showID]; known {
			keptShow = title.Kept
		}
		if row.episodeID != "" {
			if ep, known := titles[row.episodeID]; known {
				row.episodeID = ep.Kept
			}
		}
		if row.caughtUpAfter != "" {
			if ep, known := titles[row.caughtUpAfter]; known {
				row.caughtUpAfter = ep.Kept
			}
		}
		if before, seen := resolved[keptShow]; !seen || row.markedAt.After(before.markedAt) ||
			row.markedAt.Equal(before.markedAt) && row.showID == keptShow {
			resolved[keptShow] = row
		}
	}
	return resolved
}

func indexPlaces(places []held, titles map[string]collection.Placed) (map[string]held, map[string]time.Time) {
	latestPlace := map[string]held{}
	maxPlayed := map[string]time.Time{}
	for _, place := range places {
		kept := place.titleID
		if title, known := titles[place.titleID]; known {
			kept = title.Kept
		}
		if before, seen := latestPlace[kept]; !seen || place.movedAt.After(before.movedAt) ||
			place.movedAt.Equal(before.movedAt) && place.titleID == kept {
			latestPlace[kept] = place
		}
		if place.playedAt != nil {
			if before, seen := maxPlayed[kept]; !seen || place.playedAt.After(before) {
				maxPlayed[kept] = *place.playedAt
			}
		}
	}
	return latestPlace, maxPlayed
}

func lookupState(kept string, latestPlace map[string]held, maxPlayed map[string]time.Time, marks map[string]markEntry) State {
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
	if m, ok := marks[kept]; ok {
		cp := m
		mark = &cp
	}
	return effectiveState(play, played, mark)
}

// alone are the films and specials listed on their own. Places under titles
// joined into one count as that title's: the newest, its own on a tie, as Play
// reads them. A manual mark at or after the move clears the entry.
func alone(places []held, titles map[string]collection.Placed, marks map[string]markEntry, hiddenAt map[string]time.Time) []Continuing {
	newest := map[string]held{}
	for _, place := range places {
		title, known := titles[place.titleID]
		if !known || !title.Listed || title.Kind == "episode" && title.Season != 0 {
			continue
		}
		kept := title.Kept
		before, seen := newest[kept]
		if !seen || place.movedAt.After(before.movedAt) || place.movedAt.Equal(before.movedAt) && place.titleID == kept {
			newest[kept] = place
		}
	}
	var entries []Continuing
	for kept, place := range newest {
		if !place.partWay() {
			continue
		}
		if mark, ok := marks[kept]; ok && !place.movedAt.After(mark.markedAt) {
			continue
		}
		if hidden, ok := hiddenAt[kept]; ok && !place.movedAt.After(hidden) {
			continue
		}
		entries = append(entries, Continuing{TitleID: kept, PositionMs: place.positionMs, At: place.movedAt, key: kept})
	}
	return entries
}

func resolveShows(ctx context.Context, q querier, places []held, titles map[string]collection.Placed,
	marks map[string]markEntry, overrides map[string]continueOverride, hiddenAt map[string]time.Time,
	onlyShow string) ([]Continuing, func(string) State, error) {
	entries, effState, _, err := resolveShowsWithMeta(ctx, q, places, titles, marks, overrides, hiddenAt, onlyShow)
	return entries, effState, err
}

// resolveShowsWithMeta computes each listed show's Continue watching entry. An
// active override written by Mark governs while no regular episode place in the
// show is strictly newer than override.markedAt; otherwise the entry is derived
// from places as before.
func resolveShowsWithMeta(ctx context.Context, q querier, places []held, titles map[string]collection.Placed,
	marks map[string]markEntry, overrides map[string]continueOverride, hiddenAt map[string]time.Time,
	onlyShow string) ([]Continuing, func(string) State, map[string]showEntry, error) {
	latestPlace, maxPlayed := indexPlaces(places, titles)
	effState := func(kept string) State {
		return lookupState(kept, latestPlace, maxPlayed, marks)
	}
	last := map[string]held{}
	rawLastAt := map[string]time.Time{}
	for _, place := range places {
		// A watched title taken back to its start still counts as finished, as
		// of when it was finished.
		if place.positionMs == 0 && place.playedAt != nil {
			place.movedAt = *place.playedAt
		}
		title, known := titles[place.titleID]
		if !known || title.Kind != "episode" || title.Season == 0 || !title.ShowListed || !place.partWay() && !place.finish() {
			continue
		}
		if onlyShow != "" && title.ShowID != onlyShow {
			continue
		}
		if before, seen := rawLastAt[title.ShowID]; !seen || place.movedAt.After(before) {
			rawLastAt[title.ShowID] = place.movedAt
		}
		// Never let a part-way position cleared by a later mark resurface as a
		// Continue watching anchor. Finish rows remain anchored so unmarking a
		// caught-up show's last episode never falls back to an earlier finish.
		if mark, ok := marks[title.Kept]; ok && !place.movedAt.After(mark.markedAt) && place.partWay() {
			continue
		}
		before, seen := last[title.ShowID]
		if !seen || place.movedAt.After(before.movedAt) ||
			place.movedAt.Equal(before.movedAt) && laterInShow(title, titles[before.titleID]) {
			last[title.ShowID] = place
		}
	}

	var entries []Continuing
	meta := map[string]showEntry{}
	var after []string
	var skipWatchedIDs []string
	afterShow := map[string]string{}
	afterAt := map[string]time.Time{}
	afterFromOv := map[string]bool{}
	skipWatchedShow := map[string]string{}
	skipWatchedAt := map[string]time.Time{}

	for showID, ov := range overrides {
		if onlyShow != "" && showID != onlyShow {
			continue
		}
		if _, hasPlace := rawLastAt[showID]; !hasPlace && ov.episodeID == "" {
			meta[showID] = showEntry{caughtUpAfterID: ov.caughtUpAfter}
		}
	}

	for showID, rawAt := range rawLastAt {
		if ov, ok := overrides[showID]; ok && !rawAt.After(ov.markedAt) && ov.episodeID == "" {
			meta[showID] = showEntry{caughtUpAfterID: ov.caughtUpAfter}
		}
		if hidden, ok := hiddenAt[showID]; ok && !rawAt.After(hidden) {
			continue
		}
		if ov, ok := overrides[showID]; ok && !rawAt.After(ov.markedAt) {
			if ov.episodeID == "" {
				// Caught up by marking: come back if a newer regular episode is
				// listed after caughtUpAfter and the anchor is still watched.
				// Unmarked/cleared stays off.
				if ov.caughtUpAfter != "" && effState(ov.caughtUpAfter).Watched {
					after = append(after, ov.caughtUpAfter)
					afterShow[ov.caughtUpAfter] = showID
					afterAt[ov.caughtUpAfter] = ov.at
					afterFromOv[showID] = true
				}
				continue
			}
			epTitle, known := titles[ov.episodeID]
			if !known || !epTitle.Listed {
				// Episode lost its file: advance to the first later unwatched
				// available episode rather than dropping the show.
				skipWatchedIDs = append(skipWatchedIDs, ov.episodeID)
				skipWatchedShow[ov.episodeID] = showID
				skipWatchedAt[ov.episodeID] = ov.at
				continue
			}
			pos := effState(epTitle.Kept).PositionMs
			entries = append(entries, Continuing{TitleID: epTitle.Kept, PositionMs: pos, At: ov.at, key: showID})
			meta[showID] = showEntry{hasEntry: true, episodeID: epTitle.Kept, positionMs: pos, at: ov.at, partWay: pos > 0, fromOverride: true}
			continue
		}
		place, hasPlace := last[showID]
		if !hasPlace {
			continue
		}
		kept := titles[place.titleID].Kept
		if place.partWay() && titles[place.titleID].Listed {
			entries = append(entries, Continuing{TitleID: kept, PositionMs: place.positionMs, At: place.movedAt, key: showID})
			meta[showID] = showEntry{hasEntry: true, episodeID: kept, positionMs: place.positionMs, at: place.movedAt, partWay: true}
			continue
		}
		// Never offer a newly arrived episode past a finish that has since been unmarked.
		if place.finish() && !effState(kept).Watched {
			continue
		}
		after = append(after, kept)
		afterShow[kept] = showID
		afterAt[kept] = place.movedAt
	}

	if len(after) > 0 {
		nexts, err := queryNextEpisodes(ctx, q, after)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, kept := range after {
			next, found := nexts[kept]
			if !found {
				continue
			}
			showID := afterShow[kept]
			at := afterAt[kept]
			if next.FirstListed.After(at) {
				at = next.FirstListed
			}
			pos := effState(next.ID).PositionMs
			fromOv := afterFromOv[showID]
			lastFinished := kept
			if fromOv {
				lastFinished = ""
			}
			entries = append(entries, Continuing{TitleID: next.ID, PositionMs: pos, At: at, key: showID})
			meta[showID] = showEntry{hasEntry: true, episodeID: next.ID, positionMs: pos, at: at, partWay: pos > 0, fromOverride: fromOv, lastFinishedID: lastFinished}
		}
	}

	if len(skipWatchedIDs) > 0 {
		later, err := laterListedEpisodes(ctx, q, skipWatchedIDs)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, lostID := range skipWatchedIDs {
			for _, cand := range later[lostID] {
				state := effState(cand.ID)
				if state.Watched {
					continue
				}
				showID := skipWatchedShow[lostID]
				at := skipWatchedAt[lostID]
				if cand.FirstListed.After(at) {
					at = cand.FirstListed
				}
				entries = append(entries, Continuing{TitleID: cand.ID, PositionMs: state.PositionMs, At: at, key: showID})
				meta[showID] = showEntry{hasEntry: true, episodeID: cand.ID, positionMs: state.PositionMs, at: at, partWay: state.PositionMs > 0, fromOverride: true}
				break
			}
		}
	}
	return entries, effState, meta, nil
}

// laterInShow says that one episode comes after the other in their show's order.
func laterInShow(one, other collection.Placed) bool {
	if one.Season != other.Season {
		return one.Season > other.Season
	}
	return compareEpisodes(one.Episode, other.Episode) > 0
}

// compareEpisodes orders two episodes of a season as the season lists them.
func compareEpisodes(one, other collection.EpisodeOrder) int {
	return cmp.Or(compareNumbers(one.Number, other.Number), compareNumbers(one.Last, other.Last),
		cmp.Compare(one.Name, other.Name), cmp.Compare(one.ID, other.ID))
}

// compareNumbers puts none after any number.
func compareNumbers(one, other *int) int {
	switch {
	case one == nil && other == nil:
		return 0
	case one == nil:
		return 1
	case other == nil:
		return -1
	}
	return cmp.Compare(*one, *other)
}

// cursor names an entry of this list by what orders it.
type cursor struct {
	List string `json:"list"`
	At   int64  `json:"at"` // Microseconds since 1970, the database's precision.
	Key  string `json:"key"`
}

const listName = "continue-watching"

// maxCursor is the longest cursor taken; none given is longer.
const maxCursor = 1024

func decodeCursor(from string) (cursor, error) {
	var at cursor
	content, err := base64.RawURLEncoding.DecodeString(from)
	if len(from) > maxCursor || err != nil || json.Unmarshal(content, &at) != nil || at.List != listName {
		return cursor{}, ErrNotThisList
	}
	if _, err := uuid.Parse(at.Key); err != nil {
		return cursor{}, ErrNotThisList
	}
	return at, nil
}

func (entry Continuing) cursor() (string, error) {
	content, err := json.Marshal(cursor{List: listName, At: entry.At.UnixMicro(), Key: entry.key})
	return base64.RawURLEncoding.EncodeToString(content), err
}

// cut is the page that starts at the cursor, inclusive.
func cut(entries []Continuing, start cursor, limit int) (ContinuingPage, error) {
	if start.List != "" {
		first := slices.IndexFunc(entries, func(entry Continuing) bool {
			at := entry.At.UnixMicro()
			return at < start.At || at == start.At && entry.key >= start.Key
		})
		if first < 0 {
			first = len(entries)
		}
		entries = entries[first:]
	}
	page := ContinuingPage{Entries: entries}
	if len(entries) <= limit {
		return page, nil
	}
	page.Entries = entries[:limit]
	next, err := entries[limit].cursor()
	page.Next = next
	return page, err
}
