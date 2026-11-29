//go:build integration

package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// openDSN is dbtest.OpenDSN for this package's own tests, which can't import
// it without a cycle.
func openDSN(ctx context.Context, dsn string, options ...Option) (*pgxpool.Pool, error) {
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	fromDSN := func(config *pgxpool.Config) { config.ConnConfig = parsed.ConnConfig }
	return Open(ctx, Settings{Name: parsed.ConnConfig.Database, TLS: "disable"}, append([]Option{fromDSN}, options...)...)
}
