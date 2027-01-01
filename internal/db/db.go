// Package db opens the Postgres pool, applies embedded migrations under one
// lock, and names a database it cannot start on in the operator's words.
package db

import (
	"context"
	"embed"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

// startupWait bounds a connection that is accepted but never answers.
const startupWait = 5 * time.Second

// sessionSettings are run on each new connection, as statements and not startup
// parameters, which a pooler refuses.
//
// The idle timeout has Postgres end a session left idle in a transaction, so
// that a frozen or cut-off process can't keep its locks. JIT is off because the
// planner prices a limited profile's access checks far above its threshold, and
// compiling then takes longer than running them.
const sessionSettings = "SET idle_in_transaction_session_timeout = '5s'; SET jit = off"

// Option changes how Open sets up the pool.
type Option func(*pgxpool.Config)

// WithMaxConns sets the most connections the pool opens.
func WithMaxConns(count int32) Option {
	return func(config *pgxpool.Config) { config.MaxConns = count }
}

// Open connects with the server's settings and brings the schema up to date.
func Open(ctx context.Context, settings Settings, options ...Option) (*pgxpool.Pool, error) {
	return open(ctx, settings, migrate, options)
}

// open connects with the server's settings, and has setUp bring the schema up
// to date or refuse it.
func open(ctx context.Context, settings Settings, setUp func(context.Context, *pgxpool.Pool, string) error, options []Option) (*pgxpool.Pool, error) {
	if err := checkMigrations(); err != nil {
		return nil, err
	}
	config, err := configFrom(settings)
	if err != nil {
		return nil, tlsRefusal(settings)
	}
	config.MaxConns = DefaultMaxConns
	for _, option := range options {
		option(config)
	}
	outage := &Outage{probe: config.ConnConfig.Copy()}
	config.ConnConfig.Tracer = outage
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, connectRefusal(err, settings)
	}
	outage.pool = pool
	outages.Store(pool, outage)
	// Only connecting and the first answer have a time limit. A wait for another
	// replica's migration, and a migration, take as long as they take.
	firstAnswer, cancel := context.WithTimeout(ctx, startupWait)
	defer cancel()
	if err := pool.Ping(firstAnswer); err != nil {
		pool.Close()
		return nil, connectRefusal(err, settings)
	}
	if err := setUp(ctx, pool, settings.Name); err != nil {
		pool.Close()
		return nil, migrationRefusal(err, settings)
	}
	outage.opened.Store(true)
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
	connection.AfterConnect = func(ctx context.Context, conn *pgconn.PgConn) error {
		_, err := conn.Exec(ctx, sessionSettings).ReadAll()
		return err
	}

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
