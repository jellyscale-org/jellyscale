package collection

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AnsweredTo is the title a title ID resolves to after joins, and every ID that
// resolves to it, following chains, that title's own among them.
func AnsweredTo(ctx context.Context, pool *pgxpool.Pool, titleID string) (kept string, ids []string, err error) {
	rows, err := pool.Query(ctx, `WITH RECURSIVE up AS (
			SELECT id, merged_into FROM items WHERE id = $1::uuid
			UNION
			SELECT i.id, i.merged_into FROM items i JOIN up ON i.id = up.merged_into
		), down AS (
			SELECT id, id AS kept FROM up WHERE merged_into IS NULL
			UNION
			SELECT i.id, down.kept FROM items i JOIN down ON i.merged_into = down.id
		)
		SELECT id::text, kept::text FROM down`, titleID)
	if err != nil {
		return "", nil, err
	}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id, &kept}, func() error {
		ids = append(ids, id)
		return nil
	})
	return kept, ids, err
}
