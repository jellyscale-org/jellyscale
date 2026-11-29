package db

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenMigrated connects as Open does, for an operator command: it changes no
// schema, and refuses a database no role has brought to this release.
func OpenMigrated(ctx context.Context, settings Settings) (*pgxpool.Pool, error) {
	return open(ctx, settings, requireMigrated, nil)
}

func requireMigrated(ctx context.Context, pool *pgxpool.Pool, database string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	tables, err := publicTables(ctx, conn)
	if err != nil {
		return err
	}
	latest, err := latestRevision()
	if err != nil {
		return err
	}
	notSetUp := named(fmt.Sprintf("database %s is not set up for this release. Start the worker role, then run this again", database))
	if !slices.Contains(tables, markTable) {
		return notSetUp
	}
	var revision, minimum int
	if err := conn.QueryRow(ctx, "SELECT revision, minimum_revision FROM "+markTable).Scan(&revision, &minimum); err != nil {
		return err
	}
	if latest < minimum {
		return named(fmt.Sprintf("database %s needs schema revision %d or newer; this jellyscale is at %d", database, minimum, latest))
	}
	if revision < latest {
		return notSetUp
	}
	return nil
}
