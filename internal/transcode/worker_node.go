package transcode

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	playback "jellyscale/internal/spec"
)

const (
	// nodeLiveSeconds is how long after its last report a worker counts as
	// running.
	nodeLiveSeconds = 20
	runningWorkers  = `FROM transcode_nodes WHERE roles = 'worker' AND seen_at > now() - make_interval(secs => $1)`
)

// ErrOtherMadeLocation refuses a worker that would make things where a running
// worker would not find them.
var ErrOtherMadeLocation = errors.New("Not started: a running worker declares a different made location. Moving the made location means stopping every worker.")

type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// WorkerNode is a worker's row in transcode_nodes: the fingerprints of the made
// location and of the films locations it declares.
type WorkerNode struct {
	ID, Made, Films string
}

// Register records the worker, unless a running worker declares another made
// location. Workers that register at the same instant take turns.
func (node WorkerNode) Register(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('worker:register', 0))"); err != nil {
			return err
		}
		var other bool
		query := "SELECT EXISTS (SELECT 1 " + runningWorkers + " AND store NOT IN ('', $2))"
		if err := tx.QueryRow(ctx, query, nodeLiveSeconds, node.Made).Scan(&other); err != nil {
			return err
		}
		if other {
			return ErrOtherMadeLocation
		}
		return node.report(ctx, tx)
	})
}

// Renew says the worker is still running.
func (node WorkerNode) Renew(ctx context.Context, pool *pgxpool.Pool) error {
	return node.report(ctx, pool)
}

func (node WorkerNode) report(ctx context.Context, conn execer) error {
	_, err := conn.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, locations, output_version) VALUES ($1, 'worker', $2, $3, $4)
		ON CONFLICT (id) DO UPDATE SET seen_at = now()`, node.ID, node.Made, node.Films, playback.OutputVersion)
	return err
}

// Remove takes a worker that is stopping out, so that its going is seen at once.
func (node WorkerNode) Remove(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, "DELETE FROM transcode_nodes WHERE id = $1", node.ID)
	return err
}

// FilmsDisagree says whether running workers declare different films locations,
// from one another or, when films is not empty, from films.
func FilmsDisagree(ctx context.Context, conn rowQuerier, films string) (disagree bool, err error) {
	query := `SELECT count(DISTINCT declared) > 1 FROM (SELECT locations AS declared ` + runningWorkers + ` AND locations <> ''
		UNION ALL SELECT $2 WHERE $2 <> '') AS running`
	err = conn.QueryRow(ctx, query, nodeLiveSeconds, films).Scan(&disagree)
	return disagree, err
}
