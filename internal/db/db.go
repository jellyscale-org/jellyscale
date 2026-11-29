// Package db opens the Postgres pool, applies embedded migrations under one
// lock, and names a database it cannot start on in the operator's words.
package db

import (
	"context"
	"embed"
	"strings"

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

// Option changes how Open sets up the pool.
type Option func(*pgxpool.Config)

// WithMaxConns sets the most connections the pool opens.
func WithMaxConns(n int32) Option {
	return func(cfg *pgxpool.Config) { cfg.MaxConns = n }
}

// Open connects with the server's settings and brings the schema up to date.
func Open(ctx context.Context, settings Settings, options ...Option) (*pgxpool.Pool, error) {
	cfg, err := configFrom(settings)
	if err != nil {
		return nil, tlsRefusal(settings)
	}
	return open(ctx, cfg, settings, options...)
}

// OpenDSN is the test's way in: it takes a connection string with the extra
// parameters tests use, and reaches the same pool and migrator as Open.
func OpenDSN(ctx context.Context, dsn string, options ...Option) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	settings := Settings{
		Host:     cfg.ConnConfig.Host,
		Port:     cfg.ConnConfig.Port,
		Name:     cfg.ConnConfig.Database,
		User:     cfg.ConnConfig.User,
		Password: cfg.ConnConfig.Password,
		TLS:      "verify-full",
	}
	if cfg.ConnConfig.TLSConfig == nil {
		settings.TLS = "disable"
	}
	return open(ctx, cfg, settings, options...)
}

func configFrom(settings Settings) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.Host = settings.Host
	cfg.ConnConfig.Port = settings.Port
	cfg.ConnConfig.User = settings.User
	cfg.ConnConfig.Password = settings.Password
	cfg.ConnConfig.Database = settings.Name
	tlsConfig, err := buildTLS(settings.TLS, settings.Host, settings.CAFile)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.TLSConfig = tlsConfig
	return cfg, nil
}

func open(ctx context.Context, cfg *pgxpool.Config, settings Settings, options ...Option) (*pgxpool.Pool, error) {
	cfg.MaxConns = DefaultMaxConns
	for _, option := range options {
		option(cfg)
	}
	outage := &Outage{probe: cfg.ConnConfig.Copy()}
	cfg.ConnConfig.Tracer = outage
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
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

// CompactID writes a Postgres uuid without dashes, the form a spec names a film
// in.
func CompactID(id string) string {
	return strings.ReplaceAll(id, "-", "")
}
