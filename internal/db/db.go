// Package db opens the Postgres pool, applies embedded migrations under one
// lock, and names a database it cannot start on in the operator's words.
package db

import (
	"context"
	"embed"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Settings are the explicit connection settings a role reads from its
// configuration. Nothing is taken from PG* or a libpq default.
type Settings struct {
	Host     string
	Port     uint16
	Name     string
	User     string
	Password string
	TLS      string
	CAFile   string
}

// DefaultMaxConns is the pool size when none is asked for. pgx's own default is
// the CPU count, at least 4, which the control-plane stress run found too few
// for a process running every role (docs/engine/scale.md).
const DefaultMaxConns = 16

// startupWait bounds a connection that is accepted but never answers, and the
// checks that follow it.
const startupWait = 5 * time.Second

// Option changes how Open sets up the pool.
type Option func(*pgxpool.Config)

// WithMaxConns sets the most connections the pool opens.
func WithMaxConns(count int32) Option {
	return func(config *pgxpool.Config) { config.MaxConns = count }
}

// Open connects with the server's settings and brings the schema up to date.
func Open(ctx context.Context, settings Settings, options ...Option) (*pgxpool.Pool, error) {
	config, err := configFrom(settings)
	if err != nil {
		return nil, tlsRefusal(settings)
	}
	return OpenConfig(ctx, config, settings, options...)
}

// OpenConfig opens a pool from a config a caller already made, and applies the
// same migration checks as Open. It exists so test code can own its DSN.
func OpenConfig(ctx context.Context, config *pgxpool.Config, settings Settings, options ...Option) (*pgxpool.Pool, error) {
	if err := checkMigrations(); err != nil {
		return nil, err
	}
	config.MaxConns = DefaultMaxConns
	for _, option := range options {
		option(config)
	}
	outage := &Outage{probe: config.ConnConfig.Copy()}
	// No v1 operation reads the database, and a start-up failure is named by
	// its refusal, so the tracer has nothing to say yet. A domain sets its own
	// logger when it begins to read.
	outage.SetLog(slogDiscard())
	config.ConnConfig.Tracer = outage
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, connectRefusal(err, settings)
	}
	outage.pool = pool
	outages.Store(pool, outage)
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, connectRefusal(err, settings)
	}
	if err := migrate(ctx, pool, settings.Name); err != nil {
		pool.Close()
		return nil, migrationRefusal(err, settings)
	}
	return pool, nil
}

func configFrom(settings Settings) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	// ParseConfig reads libpq defaults and builds a plaintext fallback from
	// them. Keep only what the configuration file and its secret say.
	connection := config.ConnConfig
	connection.Host = settings.Host
	connection.Port = settings.Port
	connection.User = settings.User
	connection.Password = settings.Password
	connection.Database = settings.Name
	connection.Fallbacks = nil
	connection.RuntimeParams = map[string]string{}
	connection.SSLCertMode = "disable"
	connection.SSLNegotiation = ""
	connection.KerberosSrvName = ""
	connection.KerberosSpn = ""
	connection.ConnectTimeout = startupWait
	connection.DialFunc = (&net.Dialer{Timeout: startupWait}).DialContext

	tlsConfig, err := buildTLS(settings.TLS, settings.Host, settings.CAFile)
	if err != nil {
		return nil, err
	}
	connection.TLSConfig = tlsConfig
	return config, nil
}

// CompactID writes a Postgres uuid without dashes, the form a spec names a film
// in.
func CompactID(id string) string {
	return strings.ReplaceAll(id, "-", "")
}
