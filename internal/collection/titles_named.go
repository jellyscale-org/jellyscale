package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TitlesNamed are the IDs of every title whose folded name matches name: a
// film, show or season by its stored name key, and an episode by its own name
// folded the same way (an episode's key names its show, not it).
func TitlesNamed(ctx context.Context, pool *pgxpool.Pool, name string) ([]string, error) {
	folded := fold(name)
	rows, err := pool.Query(ctx, `SELECT id::text, kind, name FROM items
		WHERE kind = 'episode' OR split_part(name_key, '|', 2) = $1`, folded)
	if err != nil {
		return nil, err
	}
	var ids []string
	var id, kind, storedName string
	// Stream rows and check fold() in Go so episode matching matches the
	// catalogue exactly on every Unicode code point and PostgreSQL version
	// without keeping all episodes in memory.
	_, err = pgx.ForEachRow(rows, []any{&id, &kind, &storedName}, func() error {
		if kind != kindEpisode || fold(storedName) == folded {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}
