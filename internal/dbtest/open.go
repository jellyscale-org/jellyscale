// Package dbtest holds the connection-string handling that only tests need.
// The server takes its settings from its configuration file, never from a DSN.
package dbtest

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
)

// OpenDSN parses the DSN a test was given and opens the same pool and
// migrations as the server's Open. The whole connection is the DSN's: tests use
// its extra parameters to reach Postgres through their proxies. The settings
// only word a refusal.
func OpenDSN(ctx context.Context, dsn string, options ...db.Option) (*pgxpool.Pool, error) {
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	connection := parsed.ConnConfig
	settings := db.Settings{Host: connection.Host, Port: connection.Port, Name: connection.Database, TLS: "disable"}
	fromDSN := func(config *pgxpool.Config) { config.ConnConfig = connection }
	return db.Open(ctx, settings, append([]db.Option{fromDSN}, options...)...)
}
