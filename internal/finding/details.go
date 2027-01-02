package finding

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	"jellyscale/internal/spec"
)

// ErrNotFound is an id that names no listed title.
var ErrNotFound = errors.New("title not found")

// Details are one title's: the field of its kind is set, and no other.
type Details struct {
	Film    *Film
	Show    *Show
	Season  *SeasonDetails
	Episode *EpisodeDetails
}

// Film is a film, cut or part with its versions.
type Film struct {
	Entry
	Ready      bool // A version was read.
	PositionMs int64
	LengthMs   *int64
	Versions   []collection.Version
	Enrichment collection.Enrichment
}

// Show is a show with its listed seasons.
type Show struct {
	Entry
	Seasons         []Season
	ContinueEpisode *ShowContinueEpisode
	Enrichment      collection.Enrichment
}

// ShowContinueEpisode is the regular episode a person can carry on with for a
// show, whether or not the show is in Continue watching.
type ShowContinueEpisode struct {
	Episode    Episode
	PositionMs int64
	LengthMs   *int64
}

// Season is a season with its listed episodes.
type Season struct {
	ID       string
	Number   int     // 0 for specials.
	Name     *string // The collection's own name for it, nil for none.
	Episodes []Episode
}

// Episode is an episode as its season lists it.
type Episode struct {
	ID           string
	Number       *int
	LastNumber   *int // Set for a file of several episodes.
	Name         *string
	SeasonNumber int
	SeasonName   *string
	ShowName     string
	Ready        bool
	Watched      *bool
	// Read where a season lists the episode, and for its own details.
	Enrichment collection.Enrichment
	LengthMs   *int64 // Of the version Play would start, nil when unknown.
	// PictureFormats is set where a list holds the episode, nil when none is known.
	PictureFormats []PictureFormat
}

// SeasonDetails are a season's own.
type SeasonDetails struct {
	Season
	ShowID, ShowName string
}

// EpisodeDetails are an episode's own.
type EpisodeDetails struct {
	Episode
	ShowID, SeasonID string
	PositionMs       int64
	Versions         []collection.Version
}

// uuid.Parse also takes forms no answer gives.
var idShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// titleSQL reads a listed title with what is above it: a season's show, or an
// episode's season and show. A title joined into another reads as that one, and
// one under a hidden season or show is not listed.
const titleSQL = `WITH RECURSIVE joined AS (
		SELECT id, merged_into FROM items WHERE id = $1::uuid
		UNION
		SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
	)
	SELECT t.id::text, t.kind, t.name, NULLIF(t.label, ''), t.year, COALESCE(t.season, 0), t.episode, t.episode_last,
		COALESCE(t.picture_location, ''), COALESCE(t.picture_key, ''), COALESCE(t.picture_version, ''),
		COALESCE(t.wide_location, ''), COALESCE(t.wide_key, ''), COALESCE(t.wide_version, ''),
		COALESCE(t.wide_width, 0), COALESCE(t.wide_height, 0), COALESCE(t.wide_lettering, false),
		COALESCE(p.id::text, ''), COALESCE(p.name, ''), COALESCE(p.season, 0),
		COALESCE(g.id::text, ''), COALESCE(g.name, '')
	FROM joined j JOIN items t ON t.id = j.id
	LEFT JOIN items p ON p.id = t.parent_id
	LEFT JOIN items g ON g.id = p.parent_id
	WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND p.hidden_since IS NULL AND g.hidden_since IS NULL`

// title is a row of titleSQL. What a title has no parent or grandparent for is
// empty.
type title struct {
	id, kind, name                 string
	label                          *string
	year                           *int
	season                         int
	number, last                   *int
	poster                         collection.PictureFile
	wide                           collection.WidePicture
	parentID, parentName           string
	parentSeason                   int
	grandparentID, grandparentName string
}

// Title is the details of the viewer's title with the id.
func Title(ctx context.Context, pool *pgxpool.Pool, viewer Viewer, id string) (Details, error) {
	if !idShape.MatchString(id) {
		return Details{}, ErrNotFound
	}
	access, err := resolveAccess(ctx, pool, viewer)
	if err != nil {
		return Details{}, err
	}
	if !access.AccountApproved {
		return Details{}, ErrNotFound
	}
	var found title
	targets := []any{&found.id, &found.kind, &found.name, &found.label, &found.year, &found.season, &found.number, &found.last,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}
	targets = append(targets, wideTargets(&found.wide)...)
	targets = append(targets, &found.parentID, &found.parentName, &found.parentSeason, &found.grandparentID, &found.grandparentName)
	err = pool.QueryRow(ctx, titleSQL, id).Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Details{}, ErrNotFound
	}
	if err != nil {
		return Details{}, err
	}
	allowed, err := titleAllowed(ctx, pool, access, found, true)
	if err != nil {
		return Details{}, err
	}
	if !allowed {
		return Details{}, ErrNotFound
	}
	if found.kind == "film" || found.kind == "show" {
		sets, err := providerPictures(ctx, pool, []string{found.id})
		if err != nil {
			return Details{}, err
		}
		sets[found.id].fill(&found.poster, &found.wide)
	}
	switch found.kind {
	case "show":
		return showDetails(ctx, pool, access, viewer.MaxPicture, found)
	case "season":
		return seasonDetails(ctx, pool, access, viewer.MaxPicture, found)
	case "episode":
		return episodeDetails(ctx, pool, access, viewer.MaxPicture, found)
	}
	return filmDetails(ctx, pool, access, viewer.MaxPicture, found)
}

func (found title) entry() Entry {
	return Entry{ID: found.id, Name: found.name, Label: found.label, Year: found.year, Poster: found.poster.Digest(), Wide: found.wide}
}

func titleState(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, titleID string) (place.State, error) {
	if access.ProfileID == "" {
		return place.State{}, nil
	}
	states, err := place.States(ctx, pool, access.ProfileID, []string{titleID})
	if err != nil {
		return place.State{}, err
	}
	return states[strings.ToLower(titleID)], nil
}

func clampedPosition(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, titleID string, pos int64) (int64, *int64, error) {
	var lengths map[string]int64
	var err error
	if access.Limited {
		_, lengths, err = allowedReadyAndLengths(ctx, pool, access, []string{titleID})
	} else {
		lengths, err = collection.StartLengths(ctx, pool, []string{titleID})
	}
	if err != nil {
		return 0, nil, err
	}
	if length, known := lengths[titleID]; known {
		return min(pos, length), &length, nil
	}
	return pos, nil, nil
}

func filmDetails(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, largest spec.Box, found title) (Details, error) {
	versions, err := collection.Versions(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	versions, err = filterVersionsForAccess(ctx, pool, access, found, versions)
	if err != nil {
		return Details{}, err
	}
	markOverServerLimit(versions, largest)
	if err := addChapterPictures(ctx, pool, found.id, versions); err != nil {
		return Details{}, err
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	entry := found.entry()
	var pos int64
	var length *int64
	if access.ProfileID != "" {
		state, err := titleState(ctx, pool, access, found.id)
		if err != nil {
			return Details{}, err
		}
		pos, length, err = clampedPosition(ctx, pool, access, found.id, state.PositionMs)
		if err != nil {
			return Details{}, err
		}
		watched := state.Watched
		entry.Watched = &watched
	}
	return Details{Film: &Film{Entry: entry, Ready: anyRead(versions), PositionMs: pos, LengthMs: length, Versions: versions,
		Enrichment: enrichment}}, nil
}

func markOverServerLimit(versions []collection.Version, largest spec.Box) {
	for at, version := range versions {
		versions[at].OverServerLimit = !largest.Holds(version.Picture.Width, version.Picture.Height)
	}
}

func anyRead(versions []collection.Version) bool {
	return slices.ContainsFunc(versions, func(version collection.Version) bool { return version.State == "read" })
}

func showDetails(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, largest spec.Box, found title) (Details, error) {
	seasonQuery := `SELECT id::text, season, NULLIF(name, '') FROM items
		WHERE parent_id = $1::uuid AND kind = 'season' AND hidden_since IS NULL AND merged_into IS NULL`
	args := []any{found.id}
	if access.Limited {
		args = append(args, access.ProfileID)
		seasonQuery += ` AND ` + seasonVisibleSQL("items.id", "COALESCE(items.season, 0)", "$1::uuid", "$2")
	}
	seasonQuery += ` ORDER BY season = 0, season, id`
	rows, err := pool.Query(ctx, seasonQuery, args...)
	if err != nil {
		return Details{}, err
	}
	seasons, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Season, error) {
		var season Season
		err := row.Scan(&season.ID, &season.Number, &season.Name)
		return season, err
	})
	if err != nil {
		return Details{}, err
	}
	if err := addEpisodes(ctx, pool, access, largest, found.id, found.name, seasons); err != nil {
		return Details{}, err
	}
	var continueEpisode *ShowContinueEpisode
	if access.ProfileID != "" {
		cont, err := place.ShowContinueEpisode(ctx, pool, access.ProfileID, found.id)
		if err != nil {
			return Details{}, err
		}
		if cont != nil {
			if ep, ok := findEpisode(seasons, cont.TitleID); ok {
				pos, length, err := clampedPosition(ctx, pool, access, cont.TitleID, cont.PositionMs)
				if err != nil {
					return Details{}, err
				}
				continueEpisode = &ShowContinueEpisode{Episode: ep, PositionMs: pos, LengthMs: length}
			}
		}
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	return Details{Show: &Show{Entry: found.entry(), Seasons: seasons, ContinueEpisode: continueEpisode, Enrichment: enrichment}}, nil
}

func findEpisode(seasons []Season, id string) (Episode, bool) {
	for _, season := range seasons {
		for _, ep := range season.Episodes {
			if ep.ID == id {
				return ep, true
			}
		}
	}
	return Episode{}, false
}

// addEpisodes gives each season its listed episodes. All seasons are read at
// once, and then what is known of their episodes.
func addEpisodes(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, largest spec.Box, showID, showName string, seasons []Season) error {
	if len(seasons) == 0 {
		return nil
	}
	var seasonIDs []string
	places := map[string]int{}
	for place, season := range seasons {
		seasonIDs = append(seasonIDs, season.ID)
		places[season.ID] = place
		seasons[place].Episodes = []Episode{}
	}
	epQuery := `SELECT e.parent_id::text, e.id::text, e.episode, e.episode_last, NULLIF(e.name, '')
		FROM items e
		JOIN items s ON s.id = e.parent_id
		WHERE e.parent_id = ANY($1::uuid[]) AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL`
	args := []any{seasonIDs}
	if access.Limited {
		args = append(args, access.ProfileID, showID)
		epQuery += ` AND ` + episodeAllowedSQL("e.id", "s.id", "COALESCE(s.season, 0)", "$3::uuid", "$2")
	}
	epQuery += ` ORDER BY e.episode, e.episode_last, e.name COLLATE "C", e.id`
	rows, err := pool.Query(ctx, epQuery, args...)
	if err != nil {
		return err
	}
	var seasonID string
	var next Episode
	var last *int
	var episodeIDs []string
	_, err = pgx.ForEachRow(rows, []any{&seasonID, &next.ID, &next.Number, &last, &next.Name}, func() error {
		place := places[seasonID]
		episode := next
		episode.LastNumber = lastNumber(next.Number, last)
		episode.SeasonNumber, episode.SeasonName, episode.ShowName = seasons[place].Number, seasons[place].Name, showName
		seasons[place].Episodes = append(seasons[place].Episodes, episode)
		episodeIDs = append(episodeIDs, episode.ID)
		return nil
	})
	if err != nil {
		return err
	}
	var ready map[string]bool
	var lengths map[string]int64
	if access.Limited {
		ready, lengths, err = allowedReadyAndLengths(ctx, pool, access, episodeIDs)
	} else if ready, err = collection.ReadyTitles(ctx, pool, episodeIDs); err == nil {
		lengths, err = collection.StartLengths(ctx, pool, episodeIDs)
	}
	if err != nil {
		return err
	}
	enrichments, err := collection.EnrichmentsOf(ctx, pool, episodeIDs)
	if err != nil {
		return err
	}
	var states map[string]place.State
	if access.ProfileID != "" && len(episodeIDs) > 0 {
		states, err = place.States(ctx, pool, access.ProfileID, episodeIDs)
		if err != nil {
			return err
		}
	}
	formats, err := pictureFormats(ctx, pool, access, largest, episodeIDs)
	if err != nil {
		return err
	}
	for _, season := range seasons {
		for index, episode := range season.Episodes {
			season.Episodes[index].PictureFormats = formats[episode.ID]
			season.Episodes[index].Ready = ready[episode.ID]
			season.Episodes[index].Enrichment = enrichments[episode.ID]
			if length, known := lengths[episode.ID]; known {
				season.Episodes[index].LengthMs = &length
			}
			if states != nil {
				watched := states[strings.ToLower(episode.ID)].Watched
				season.Episodes[index].Watched = &watched
			}
		}
	}
	return nil
}

// lastNumber is a file's last episode where it holds more than its first.
func lastNumber(first, last *int) *int {
	if first == nil || last == nil || *last <= *first {
		return nil
	}
	return last
}

// nameOf is a stored name, nil for none.
func nameOf(name string) *string {
	if name == "" {
		return nil
	}
	return &name
}

func seasonDetails(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, largest spec.Box, found title) (Details, error) {
	seasons := []Season{{ID: found.id, Number: found.season, Name: nameOf(found.name)}}
	if err := addEpisodes(ctx, pool, access, largest, found.parentID, found.parentName, seasons); err != nil {
		return Details{}, err
	}
	return Details{Season: &SeasonDetails{Season: seasons[0], ShowID: found.parentID, ShowName: found.parentName}}, nil
}

func episodeDetails(ctx context.Context, pool *pgxpool.Pool, access people.AccessState, largest spec.Box, found title) (Details, error) {
	versions, err := collection.Versions(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	versions, err = filterVersionsForAccess(ctx, pool, access, found, versions)
	if err != nil {
		return Details{}, err
	}
	markOverServerLimit(versions, largest)
	if err := addChapterPictures(ctx, pool, found.id, versions); err != nil {
		return Details{}, err
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	var pos int64
	var length *int64
	var watched *bool
	if access.ProfileID != "" {
		state, err := titleState(ctx, pool, access, found.id)
		if err != nil {
			return Details{}, err
		}
		pos, length, err = clampedPosition(ctx, pool, access, found.id, state.PositionMs)
		if err != nil {
			return Details{}, err
		}
		w := state.Watched
		watched = &w
	}
	return Details{Episode: &EpisodeDetails{
		Episode: Episode{
			ID: found.id, Number: found.number, LastNumber: lastNumber(found.number, found.last), Name: nameOf(found.name),
			SeasonNumber: found.parentSeason, SeasonName: nameOf(found.parentName),
			ShowName: found.grandparentName, Ready: anyRead(versions), Watched: watched,
			Enrichment: enrichment, LengthMs: length,
		},
		ShowID: found.grandparentID, SeasonID: found.parentID, PositionMs: pos, Versions: versions,
	}}, nil
}
