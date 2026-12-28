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
	hidden, err := hiddenOf(ctx, pool, profileID)
	if err != nil {
		return ContinuingPage{}, err
	}
	ids := make([]string, 0, len(places)+len(marks)+len(hidden))
	for _, place := range places {
		ids = append(ids, place.titleID)
	}
	for _, mark := range marks {
		ids = append(ids, mark.titleID)
	}
	for _, hide := range hidden {
		ids = append(ids, hide.titleID)
	}
	titles, err := collection.PlacedTitles(ctx, pool, ids)
	if err != nil {
		return ContinuingPage{}, err
	}
	markByKept := resolvedMarks(marks, titles)
	hiddenAt := resolvedHidden(hidden, titles)
	entries := alone(places, titles, markByKept, hiddenAt)
	shown, err := shows(ctx, pool, places, titles, markByKept, hiddenAt, "")
	if err != nil {
		return ContinuingPage{}, err
	}
	entries = append(entries, shown...)
	slices.SortFunc(entries, func(one, other Continuing) int {
		return cmp.Or(other.At.Compare(one.At), cmp.Compare(one.key, other.key))
	})
	return cut(entries, start, limit)
}

// ShowContinueEpisode returns the regular episode a person can carry on with
// for one listed show (stopped part-way or next after the last finished regular
// episode), ignoring Continue watching removals so a title page still knows
// where the person was. Returns nil when there is no carry-on episode.
func ShowContinueEpisode(ctx context.Context, pool *pgxpool.Pool, profileID, showID string) (*Continuing, error) {
	showID = strings.ToLower(showID)
	places, err := placesOf(ctx, pool, profileID)
	if err != nil {
		return nil, err
	}
	if len(places) == 0 {
		return nil, nil
	}
	marks, err := marksOf(ctx, pool, profileID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(places)+len(marks)+1)
	ids = append(ids, showID)
	for _, place := range places {
		ids = append(ids, place.titleID)
	}
	for _, mark := range marks {
		ids = append(ids, mark.titleID)
	}
	titles, err := collection.PlacedTitles(ctx, pool, ids)
	if err != nil {
		return nil, err
	}
	keptShow := showID
	if placed, ok := titles[showID]; ok {
		keptShow = placed.Kept
	}
	markByKept := resolvedMarks(marks, titles)
	shown, err := shows(ctx, pool, places, titles, markByKept, nil, keptShow)
	if err != nil || len(shown) == 0 {
		return nil, err
	}
	entry := shown[0]
	return &entry, nil
}

func placesOf(ctx context.Context, pool *pgxpool.Pool, profileID string) ([]held, error) {
	rows, err := pool.Query(ctx, `SELECT title_id::text, position_ms, moved_at, played_at FROM places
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

func hiddenOf(ctx context.Context, pool *pgxpool.Pool, profileID string) ([]hiddenEntry, error) {
	rows, err := pool.Query(ctx, `SELECT title_id::text, hidden_at FROM continue_watching_hidden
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
// keeping the newest marked_at (and the kept title's own row on a tie) while
// preserving the latest unmarked_at across the joined chain.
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
		before, seen := resolved[kept]
		if !seen {
			resolved[kept] = row
			continue
		}
		unmarked := before.unmarkedAt
		if row.unmarkedAt != nil && (unmarked == nil || row.unmarkedAt.After(*unmarked)) {
			unmarked = row.unmarkedAt
		}
		if row.markedAt.After(before.markedAt) || row.markedAt.Equal(before.markedAt) && row.titleID == kept {
			row.unmarkedAt = unmarked
			resolved[kept] = row
		} else {
			before.unmarkedAt = unmarked
			resolved[kept] = before
		}
	}
	return resolved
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

// shows are each listed show at its regular episode whose place moved last:
// that episode when it is listed and stopped part-way, else the next one. A
// show with no next episode is caught up and not listed.
func shows(ctx context.Context, pool *pgxpool.Pool, places []held, titles map[string]collection.Placed,
	marks map[string]markEntry, hiddenAt map[string]time.Time, onlyShow string) ([]Continuing, error) {
	last := map[string]held{}
	latestPlace := map[string]held{}
	maxPlayed := map[string]time.Time{}
	for _, place := range places {
		title, known := titles[place.titleID]
		kept := place.titleID
		if known {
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
		// A watched title taken back to its start still counts as finished, as
		// of when it was finished.
		if place.positionMs == 0 && place.playedAt != nil {
			place.movedAt = *place.playedAt
		}
		if !known || title.Kind != "episode" || title.Season == 0 || !title.ShowListed || !place.partWay() && !place.finish() {
			continue
		}
		if onlyShow != "" && title.ShowID != onlyShow {
			continue
		}
		before, seen := last[title.ShowID]
		if !seen || place.movedAt.After(before.movedAt) ||
			place.movedAt.Equal(before.movedAt) && laterInShow(title, titles[before.titleID]) {
			last[title.ShowID] = place
		}
	}

	effState := func(kept string) State {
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

	type advanceReq struct {
		afterID string
		showID  string
		at      time.Time
	}
	var entries []Continuing
	var after []advanceReq
	var advancePast []advanceReq

	for showID, place := range last {
		if hidden, ok := hiddenAt[showID]; ok && !place.movedAt.After(hidden) {
			continue
		}
		if sm, ok := marks[showID]; ok && !sm.watched && !place.movedAt.After(sm.markedAt) {
			continue
		}
		kept := titles[place.titleID].Kept
		mark, hasMark := marks[kept]
		if place.partWay() {
			if hasMark && !place.movedAt.After(mark.markedAt) {
				if mark.watched {
					advancePast = append(advancePast, advanceReq{afterID: kept, showID: showID, at: place.movedAt})
				}
				continue
			}
			if titles[place.titleID].Listed {
				entries = append(entries, Continuing{TitleID: kept, PositionMs: place.positionMs, At: place.movedAt, key: showID})
				continue
			}
			after = append(after, advanceReq{afterID: kept, showID: showID, at: place.movedAt})
			continue
		}
		// Finish: unmarking the last finished episode moves the entry back to
		// that episode, unstarted; subsequently marking that moved-back episode
		// watched covers it and advances to the first later unwatched regular
		// episode.
		if hasMark && mark.unmarkedAt != nil && !place.movedAt.After(*mark.unmarkedAt) {
			if !mark.watched {
				if titles[place.titleID].Listed {
					entries = append(entries, Continuing{TitleID: kept, PositionMs: 0, At: place.movedAt, key: showID})
					continue
				}
			} else {
				advancePast = append(advancePast, advanceReq{afterID: kept, showID: showID, at: place.movedAt})
				continue
			}
		}
		after = append(after, advanceReq{afterID: kept, showID: showID, at: place.movedAt})
	}

	if len(after) > 0 {
		afterIDs := make([]string, len(after))
		for i, req := range after {
			afterIDs[i] = req.afterID
		}
		nexts, err := collection.NextEpisodes(ctx, pool, afterIDs)
		if err != nil {
			return nil, err
		}
		for _, req := range after {
			next, found := nexts[req.afterID]
			if !found {
				continue
			}
			// A watched mark recorded at or after the finish that offered this
			// next episode covers it and advances past it; an older mark leaves
			// what playing derives unchanged.
			if nm, ok := marks[next.ID]; ok && nm.watched && !req.at.After(nm.markedAt) {
				advancePast = append(advancePast, advanceReq{afterID: next.ID, showID: req.showID, at: req.at})
				continue
			}
			at := req.at
			if next.FirstListed.After(at) {
				at = next.FirstListed
			}
			entries = append(entries, Continuing{TitleID: next.ID, PositionMs: effState(next.ID).PositionMs, At: at, key: req.showID})
		}
	}

	if len(advancePast) > 0 {
		ids := make([]string, len(advancePast))
		for i, req := range advancePast {
			ids[i] = req.afterID
		}
		later, err := laterRegularEpisodes(ctx, pool, ids)
		if err != nil {
			return nil, err
		}
		for _, req := range advancePast {
			for _, cand := range later[req.afterID] {
				state := effState(cand.ID)
				if state.Watched {
					continue
				}
				at := req.at
				if cand.FirstListed.After(at) {
					at = cand.FirstListed
				}
				entries = append(entries, Continuing{TitleID: cand.ID, PositionMs: state.PositionMs, At: at, key: req.showID})
				break
			}
		}
	}
	return entries, nil
}

// laterRegularEpisodes returns, for each episode ID, all listed regular
// episodes after it in its show's order.
func laterRegularEpisodes(ctx context.Context, pool *pgxpool.Pool, episodeIDs []string) (map[string][]collection.NextEpisode, error) {
	rows, err := pool.Query(ctx, `SELECT a.id::text, e.id::text,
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
