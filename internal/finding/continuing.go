package finding

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/place"
)

// Continuing is an entry of Continue watching: a film, or a show and the
// episode to play.
type Continuing struct {
	Film, Show *Entry
	Episode    *Episode
	// PositionMs is where Play with no start begins, from the title's first
	// moment; LengthMs is the length of what it starts, nil when unknown.
	PositionMs int64
	LengthMs   *int64
}

// ContinuingPage is a part of Continue watching.
type ContinuingPage struct {
	Entries []Continuing
	Next    string // The cursor of the first entry after the page, "" at the end.
}

// ContinueWatching is one page of what the viewer can carry on with, newest
// first, filtered by access before paging.
func ContinueWatching(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, from string, limit int) (ContinuingPage, error) {
	if limit < 1 || limit > MaxLimit {
		return ContinuingPage{}, ErrInvalid
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return ContinuingPage{}, err
	}
	if !access.AccountApproved {
		return ContinuingPage{Entries: []Continuing{}}, nil
	}
	var allow func([]string) (map[string]bool, error)
	if access.Limited {
		allow = func(titleIDs []string) (map[string]bool, error) {
			return filterAllowedTitleIDs(ctx, pool, access, titleIDs)
		}
	}
	found, err := place.ContinueWatchingFiltered(ctx, pool, access.ProfileID, from, limit, allow)
	if errors.Is(err, place.ErrNotThisList) {
		return ContinuingPage{}, ErrInvalid
	}
	if err != nil {
		return ContinuingPage{}, err
	}
	var ids []string
	for _, entry := range found.Entries {
		ids = append(ids, entry.TitleID)
	}
	titles, err := continuingTitles(ctx, pool, ids)
	if err != nil {
		return ContinuingPage{}, err
	}
	var ready map[string]bool
	var lengths map[string]int64
	if access.Limited {
		ready, lengths, err = allowedReadyAndLengths(ctx, pool, access, ids)
		if err != nil {
			return ContinuingPage{}, err
		}
	} else {
		ready, err = collection.ReadyTitles(ctx, pool, ids)
		if err != nil {
			return ContinuingPage{}, err
		}
		lengths, err = collection.StartLengths(ctx, pool, ids)
		if err != nil {
			return ContinuingPage{}, err
		}
	}
	states, err := place.States(ctx, pool, access.ProfileID, ids)
	if err != nil {
		return ContinuingPage{}, err
	}
	formats, err := pictureFormats(ctx, pool, access, viewer.MaxPicture, ids)
	if err != nil {
		return ContinuingPage{}, err
	}
	page := ContinuingPage{Entries: []Continuing{}, Next: found.Next}
	for _, entry := range found.Entries {
		watched := states[strings.ToLower(entry.TitleID)].Watched
		title := titles[entry.TitleID]
		title.entry.PictureFormats = formats[entry.TitleID]
		shaped := title.shaped(ready[entry.TitleID], watched)
		shaped.PositionMs = entry.PositionMs
		if length, known := lengths[entry.TitleID]; known {
			// Play holds a place past this version's end to its end.
			shaped.PositionMs, shaped.LengthMs = min(entry.PositionMs, length), &length
		}
		page.Entries = append(page.Entries, shaped)
	}
	return page, nil
}

// RemoveFromContinueWatching takes a film, show, or special off the viewer's
// Continue watching without erasing their saved place. Unknown, hidden, or
// disallowed UUIDs are a no-op (204) matching the published contract.
func RemoveFromContinueWatching(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, titleID string) error {
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return err
	}
	allowed, err := isCanonicalTitleAllowed(ctx, pool, access, titleID, true)
	if err != nil {
		return err
	}
	if !allowed {
		return nil
	}
	return place.Hide(ctx, pool, access.ProfileID, titleID)
}

// SetTitleWatched marks a film, episode (regular or special), season (its
// listed allowed episodes), or show (its listed allowed regular episodes, never
// specials or blocked episodes) as watched or unwatched for the viewer.
func SetTitleWatched(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, titleID string, watched bool) error {
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return err
	}
	allowed, err := isCanonicalTitleAllowed(ctx, pool, access, titleID, true)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrNotFound
	}
	var allowFn func(ctx context.Context, tx pgx.Tx, titleIDs []string) (map[string]bool, error)
	if access.Limited {
		allowFn = func(ctx context.Context, tx pgx.Tx, titleIDs []string) (map[string]bool, error) {
			return filterAllowedTitleIDs(ctx, tx, access, titleIDs)
		}
	}
	err = place.MarkFiltered(ctx, pool, access.ProfileID, titleID, watched, allowFn)
	if errors.Is(err, place.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// continuingTitle is a film, or an episode with its season and show.
type continuingTitle struct {
	entry            Entry
	number, last     *int
	season           int
	seasonName       string
	showID, showName string
	showYear         *int
	episode          bool
	poster           collection.PictureFile // The film's, or the show's for an episode.
	wide             collection.WidePicture // As poster is.
}

func (title continuingTitle) shaped(ready, watched bool) Continuing {
	if !title.episode {
		film := title.entry
		film.Poster, film.Wide = title.poster.Digest(), title.wide
		film.Watched = &watched
		return Continuing{Film: &film}
	}
	return Continuing{
		Show: &Entry{ID: title.showID, Name: title.showName, Year: title.showYear, Poster: title.poster.Digest(), Wide: title.wide},
		Episode: &Episode{ID: title.entry.ID, Number: title.number, LastNumber: lastNumber(title.number, title.last),
			Name: nameOf(title.entry.Name), SeasonNumber: title.season, SeasonName: nameOf(title.seasonName),
			ShowName: title.showName, Ready: ready, Watched: &watched, PictureFormats: title.entry.PictureFormats},
	}
}

// continuingTitles reads the titles at once.
func continuingTitles(ctx context.Context, pool *pgxpool.Pool, ids []string) (map[string]continuingTitle, error) {
	rows, err := pool.Query(ctx, `SELECT t.id::text, t.kind = 'episode', t.name, NULLIF(t.label, ''), t.year,
			t.episode, t.episode_last, COALESCE(s.season, 0), COALESCE(s.name, ''),
			COALESCE(g.id::text, ''), COALESCE(g.name, ''), g.year,
			COALESCE(a.picture_location, ''), COALESCE(a.picture_key, ''), COALESCE(a.picture_version, ''),
			COALESCE(a.wide_location, ''), COALESCE(a.wide_key, ''), COALESCE(a.wide_version, ''),
			COALESCE(a.wide_width, 0), COALESCE(a.wide_height, 0), COALESCE(a.wide_lettering, false)
		FROM items t
		LEFT JOIN items s ON t.kind = 'episode' AND s.id = t.parent_id
		LEFT JOIN items g ON g.id = s.parent_id
		JOIN items a ON a.id = COALESCE(g.id, t.id)
		WHERE t.id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	titles := map[string]continuingTitle{}
	var each continuingTitle
	targets := []any{&each.entry.ID, &each.episode, &each.entry.Name, &each.entry.Label, &each.entry.Year,
		&each.number, &each.last, &each.season, &each.seasonName, &each.showID, &each.showName, &each.showYear,
		&each.poster.Location, &each.poster.Key, &each.poster.Version}
	_, err = pgx.ForEachRow(rows, append(targets, wideTargets(&each.wide)...), func() error {
		titles[each.entry.ID] = each
		each = continuingTitle{}
		return nil
	})
	if err != nil {
		return nil, err
	}
	owners := make([]string, 0, len(titles))
	for _, each := range titles {
		owners = append(owners, each.owner())
	}
	sets, err := providerPictures(ctx, pool, owners)
	if err != nil {
		return nil, err
	}
	for id, each := range titles {
		sets[each.owner()].fill(&each.poster, &each.wide)
		titles[id] = each
	}
	return titles, nil
}

// owner is the title whose pictures these are, as the statement joined them: the
// show of an episode, else the title itself.
func (title continuingTitle) owner() string {
	if title.episode && title.showID != "" {
		return title.showID
	}
	return title.entry.ID
}
