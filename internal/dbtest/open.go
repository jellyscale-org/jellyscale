// Package dbtest holds the connection-string handling that only tests need.
// The server takes its settings from its configuration file, never from a DSN.
package dbtest

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
)

// OpenDSN parses the DSN a test was given and opens the same pool and
// migrations as the server's Open. Extra parameters in a DSN stay in the
// config: tests use them to reach Postgres through their proxies.
func OpenDSN(ctx context.Context, dsn string, options ...db.Option) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	settings := db.Settings{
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
	return db.OpenConfig(ctx, config, settings, options...)
}
