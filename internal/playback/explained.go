package playback

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
)

// ExplainedPlay is why a Play of a title was chosen, or would be, as an
// operator is shown it.
type ExplainedPlay struct {
	Title     string      `json:"title"`
	Year      *int        `json:"year,omitempty"`
	Playback  string      `json:"playback,omitempty"` // "" for a dry run.
	StartedAt *time.Time  `json:"startedAt,omitempty"`
	Explain   Explanation `json:"explain"`
}

// keptListed bounds what one look at the kept explanations lists.
const keptListed = 10

// KeptExplanations are the newest Plays still on record of the titles named
// title, each with why it was chosen.
func KeptExplanations(ctx context.Context, pool *pgxpool.Pool, title string) ([]ExplainedPlay, error) {
	ids, err := collection.TitlesNamed(ctx, pool, title)
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `SELECT i.name, i.year, p.id::text, p.started_at, p.plan->'explain'
		FROM playbacks p JOIN items i ON i.id = p.title_id
		WHERE p.title_id = ANY($1::uuid[]) AND jsonb_typeof(p.plan->'explain') = 'object'
		ORDER BY p.started_at DESC, p.id LIMIT $2`, ids, keptListed)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ExplainedPlay, error) {
		var play ExplainedPlay
		var explain []byte
		var started time.Time
		if err := row.Scan(&play.Title, &play.Year, &play.Playback, &started, &explain); err != nil {
			return play, err
		}
		started = started.UTC()
		play.StartedAt = &started
		return play, json.Unmarshal(explain, &play.Explain)
	})
}

// SimulateNamed weighs a Play of each film and episode named title, as
// Simulate does. A version named by the request narrows it to that version's
// title.
func (service *Service) SimulateNamed(ctx context.Context, title string, request Request) ([]ExplainedPlay, error) {
	ids, err := collection.TitlesNamed(ctx, service.Pool, title)
	if err != nil {
		return nil, err
	}
	asked := func(version collection.Version) bool {
		return request.VersionID == "" || strings.EqualFold(version.ID, request.VersionID)
	}
	var plays []ExplainedPlay
	for _, id := range ids {
		versions, err := collection.Versions(ctx, service.Pool, id)
		if err != nil {
			return nil, err
		}
		// A show has no version of its own to play.
		if !slices.ContainsFunc(versions, asked) {
			continue
		}
		var play ExplainedPlay
		if err := service.Pool.QueryRow(ctx, `SELECT name, year FROM items WHERE id = $1::uuid`, id).Scan(&play.Title, &play.Year); err != nil {
			return nil, err
		}
		request.TitleID, request.Versions = id, versions
		if play.Explain, err = service.Simulate(ctx, request); err != nil {
			return nil, err
		}
		plays = append(plays, play)
	}
	return plays, nil
}
