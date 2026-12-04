package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
)

// fillSortFacts gives older titles their sort facts, which the api role needs
// before it is ready: lists and letters leave out or misplace a title without.
func fillSortFacts(ctx context.Context, cfg config.Config, pool *pgxpool.Pool) {
	if err := collection.FillSortFacts(ctx, pool); err != nil {
		logStartDetail(cfg, "could not fill the sort order of titles", err)
		refuse(db.StepRefusal(err, "filling the sort order of titles", contract.Location()))
	}
}
