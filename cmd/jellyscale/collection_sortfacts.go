package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
)

// fillSortFacts gives older titles their sort facts, which the api role needs
// before it is ready: lists and letters leave out or misplace a title without.
func fillSortFacts(ctx context.Context, pool *pgxpool.Pool) {
	if err := collection.FillSortFacts(ctx, pool); err != nil {
		if ctx.Err() != nil {
			return
		}
		refuse(fmt.Sprintf("Not started: %s while filling the sort order of titles. Check the database, then start again.",
			db.Cause(err, contract.Location())))
	}
}
