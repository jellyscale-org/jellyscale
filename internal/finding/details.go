package finding

import (
	"context"
	"errors"
	"regexp"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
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
	Versions   []collection.Version
	Enrichment collection.Enrichment
}

// Show is a show with its listed seasons.
type Show struct {
	Entry
	Seasons    []Season
	Enrichment collection.Enrichment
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
	Versions         []collection.Version
	Enrichment       collection.Enrichment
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
func Title(ctx context.Context, pool *pgxpool.Pool, _ Viewer, id string) (Details, error) {
	if !idShape.MatchString(id) {
		return Details{}, ErrNotFound
	}
	var found title
	targets := []any{&found.id, &found.kind, &found.name, &found.label, &found.year, &found.season, &found.number, &found.last,
		&found.poster.Location, &found.poster.Key, &found.poster.Version}
	targets = append(targets, wideTargets(&found.wide)...)
	targets = append(targets, &found.parentID, &found.parentName, &found.parentSeason, &found.grandparentID, &found.grandparentName)
	err := pool.QueryRow(ctx, titleSQL, id).Scan(targets...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Details{}, ErrNotFound
	}
	if err != nil {
		return Details{}, err
	}
	if (found.kind == "film" || found.kind == "show") && (found.poster.Key == "" || found.wide.Key == "") {
		sets, err := providerPictures(ctx, pool, []string{found.id})
		if err != nil {
			return Details{}, err
		}
		sets[found.id].fill(&found.poster, &found.wide)
	}
	switch found.kind {
	case "show":
		return showDetails(ctx, pool, found)
	case "season":
		return seasonDetails(ctx, pool, found)
	case "episode":
		return episodeDetails(ctx, pool, found)
	}
	return filmDetails(ctx, pool, found)
}

func (found title) entry() Entry {
	return Entry{ID: found.id, Name: found.name, Label: found.label, Year: found.year, Poster: found.poster.Digest(), Wide: found.wide}
}

func filmDetails(ctx context.Context, pool *pgxpool.Pool, found title) (Details, error) {
	versions, err := collection.Versions(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	return Details{Film: &Film{Entry: found.entry(), Ready: anyRead(versions), Versions: versions,
		Enrichment: enrichment}}, nil
}

func anyRead(versions []collection.Version) bool {
	return slices.ContainsFunc(versions, func(version collection.Version) bool { return version.State == "read" })
}

func showDetails(ctx context.Context, pool *pgxpool.Pool, found title) (Details, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, season, NULLIF(name, '') FROM items
		WHERE parent_id = $1::uuid AND kind = 'season' AND hidden_since IS NULL AND merged_into IS NULL
		ORDER BY season = 0, season, id`, found.id)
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
	if err := addEpisodes(ctx, pool, found.name, seasons); err != nil {
		return Details{}, err
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	return Details{Show: &Show{Entry: found.entry(), Seasons: seasons, Enrichment: enrichment}}, nil
}

// addEpisodes gives each season its listed episodes. All seasons are read at
// once, and then which episodes are ready.
func addEpisodes(ctx context.Context, pool *pgxpool.Pool, showName string, seasons []Season) error {
	var seasonIDs []string
	places := map[string]int{}
	for place, season := range seasons {
		seasonIDs = append(seasonIDs, season.ID)
		places[season.ID] = place
		seasons[place].Episodes = []Episode{}
	}
	rows, err := pool.Query(ctx, `SELECT parent_id::text, id::text, episode, episode_last, NULLIF(name, '') FROM items
		WHERE parent_id = ANY($1::uuid[]) AND kind = 'episode' AND hidden_since IS NULL
		ORDER BY episode, episode_last, name COLLATE "C", id`, seasonIDs)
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
	ready, err := collection.ReadyTitles(ctx, pool, episodeIDs)
	if err != nil {
		return err
	}
	for _, season := range seasons {
		for place, episode := range season.Episodes {
			season.Episodes[place].Ready = ready[episode.ID]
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

func seasonDetails(ctx context.Context, pool *pgxpool.Pool, found title) (Details, error) {
	seasons := []Season{{ID: found.id, Number: found.season, Name: nameOf(found.name)}}
	if err := addEpisodes(ctx, pool, found.parentName, seasons); err != nil {
		return Details{}, err
	}
	return Details{Season: &SeasonDetails{Season: seasons[0], ShowID: found.parentID, ShowName: found.parentName}}, nil
}

func episodeDetails(ctx context.Context, pool *pgxpool.Pool, found title) (Details, error) {
	versions, err := collection.Versions(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	enrichment, err := collection.EnrichmentOf(ctx, pool, found.id)
	if err != nil {
		return Details{}, err
	}
	return Details{Episode: &EpisodeDetails{
		Episode: Episode{
			ID: found.id, Number: found.number, LastNumber: lastNumber(found.number, found.last), Name: nameOf(found.name),
			SeasonNumber: found.parentSeason, SeasonName: nameOf(found.parentName),
			ShowName: found.grandparentName, Ready: anyRead(versions),
		},
		ShowID: found.grandparentID, SeasonID: found.parentID, Versions: versions, Enrichment: enrichment,
	}}, nil
}
