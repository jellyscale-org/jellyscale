//go:build integration

package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// openDSN is test code's way in: it parses a test's DSN and reaches the same
// pool and migrator as Open. The server has no DSN at all.
func openDSN(ctx context.Context, dsn string, options ...Option) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	settings := Settings{
		Host:     config.ConnConfig.Host,
		Port:     config.ConnConfig.Port,
		Name:     config.ConnConfig.Database,
		User:     config.ConnConfig.User,
		Password: config.ConnConfig.Password,
		TLS:      "verify-full",
	}
	if config.ConnConfig.TLSConfig == nil {
		settings.TLS = "disable"
	}
	return OpenConfig(ctx, config, settings, options...)
}
