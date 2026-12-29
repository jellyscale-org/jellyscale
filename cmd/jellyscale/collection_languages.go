package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
)

// fillTrackLanguages converts older readings, which a role needs before it is
// ready: the api answers with them, and a worker compares rereads with them.
func fillTrackLanguages(ctx context.Context, pool *pgxpool.Pool) {
	if err := collection.FillTrackLanguages(ctx, pool); err != nil {
		if ctx.Err() != nil {
			return
		}
		refuse(fmt.Sprintf("Not started: %s while converting the stored track languages. Check the database, then start again.",
			db.Cause(err, contract.Location())))
	}
}
