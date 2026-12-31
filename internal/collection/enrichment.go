package collection

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Facts are what TMDB adds to a locally found title. They never replace a fact
// read from the file or its name; an absent fact is omitted.
type Facts struct {
	Title            *string  `json:"title,omitempty"`
	OriginalTitle    *string  `json:"originalTitle,omitempty"`
	Year             *int     `json:"year,omitempty"`
	RuntimeMs        *int64   `json:"runtimeMs,omitempty"`
	Description      *string  `json:"description,omitempty"`
	Genres           []string `json:"genres,omitempty"`
	Director         *string  `json:"director,omitempty"`
	Creator          *string  `json:"creator,omitempty"`
	Cast             []string `json:"cast,omitempty"`
	Rating           *float64 `json:"rating,omitempty"`
	Studio           *string  `json:"studio,omitempty"`
	OriginalLanguage *string  `json:"originalLanguage,omitempty"`
}

// Enrichment is a title's cached enrichment: the facts TMDB gave, and for an
// episode the still cached in the made location.
type Enrichment struct {
	Facts Facts
	Still PictureFile
}

// EnrichmentOf reads the cached enrichment of a title, zero when it has none.
func EnrichmentOf(ctx context.Context, pool *pgxpool.Pool, itemID string) (Enrichment, error) {
	found, err := EnrichmentsOf(ctx, pool, []string{itemID})
	for _, only := range found { // Keyed as the database writes the id, not as asked.
		return only, err
	}
	return Enrichment{}, err
}

// EnrichmentsOf reads the cached enrichment of many titles in one statement, by
// title id; a title with none has no entry.
func EnrichmentsOf(ctx context.Context, pool *pgxpool.Pool, itemIDs []string) (map[string]Enrichment, error) {
	// The still's version is its content digest, so an unchanged still keeps its
	// link across mtime-only migrations and a changed one always changes it.
	rows, err := pool.Query(ctx, `SELECT item_id::text, facts::text, still_location, still_key, still_sha256
		FROM title_enrichment WHERE item_id = ANY($1::uuid[])`, itemIDs)
	if err != nil {
		return nil, err
	}
	all := map[string]Enrichment{}
	var id string
	var factsText, location, key, version *string
	_, err = pgx.ForEachRow(rows, []any{&id, &factsText, &location, &key, &version}, func() error {
		var found Enrichment
		if factsText != nil && *factsText != "null" {
			if err := json.Unmarshal([]byte(*factsText), &found.Facts); err != nil {
				slog.Warn("a title's stored enrichment facts do not decode", "error", err)
				found.Facts = Facts{}
			}
		}
		if location != nil && key != nil && version != nil {
			found.Still = PictureFile{Location: *location, Key: *key, Version: *version, Immutable: true}
		}
		all[id] = found
		return nil
	})
	return all, err
}
