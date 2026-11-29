package db

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Replicas start together, so migrations run under one advisory lock.
const migrationLock = 2000000000

const markTable = "jellyscale_schema"

// migrate brings the database to this release's revision. The lock is taken
// before the mark or any table is read and held until the checks end.
func migrate(ctx context.Context, pool *pgxpool.Pool, database string) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	fmt.Println("Waiting for another replica to finish migrating the database.")
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLock); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLock) //nolint:errcheck

	tables, err := publicTables(ctx, conn)
	if err != nil {
		return err
	}
	latest, err := latestRevision()
	if err != nil {
		return err
	}

	if len(tables) == 0 {
		fmt.Printf("Migrating the database from revision 0 to %d.\n", latest)
		return apply(ctx, conn, 1, latest)
	}
	if !slices.Contains(tables, markTable) {
		return named(fmt.Sprintf("database %s holds data jellyscale did not set up. Point database.name at an empty database", database))
	}

	var revision, minimum int
	if err := conn.QueryRow(ctx, "SELECT revision, minimum_revision FROM "+markTable).Scan(&revision, &minimum); err != nil {
		return err
	}
	if latest < minimum {
		return named(fmt.Sprintf("database %s needs schema revision %d or newer; this jellyscale is at %d", database, minimum, latest))
	}
	if revision < latest {
		fmt.Printf("Migrating the database from revision %d to %d.\n", revision, latest)
		return apply(ctx, conn, revision+1, latest)
	}
	return nil
}

func publicTables(ctx context.Context, conn *pgxpool.Conn) ([]string, error) {
	rows, err := conn.Query(ctx, "SELECT tablename FROM pg_tables WHERE schemaname = 'public'")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// apply runs each migration and its update to the mark in one transaction, so a
// stop partway leaves the database at the revision before it.
func apply(ctx context.Context, conn *pgxpool.Conn, from, to int) error {
	for revision := from; revision <= to; revision++ {
		body, err := migrationBody(revision)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "UPDATE "+markTable+" SET revision = $1", revision)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func migrationBody(revision int) ([]byte, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		number, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		found, err := strconv.Atoi(number)
		if err == nil && found == revision {
			return migrations.ReadFile("migrations/" + entry.Name())
		}
	}
	return nil, fmt.Errorf("migration %d is missing", revision)
}

func latestRevision() (int, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return 0, err
	}
	latest := 0
	for _, entry := range entries {
		number, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		found, err := strconv.Atoi(number)
		if err != nil {
			return 0, fmt.Errorf("migration file %s is not numbered", entry.Name())
		}
		if found > latest {
			latest = found
		}
	}
	return latest, nil
}
