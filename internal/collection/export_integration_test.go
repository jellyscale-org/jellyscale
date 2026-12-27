//go:build integration

package collection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ReaderVersion is the reader version, for the checks that store readings as
// this reader or an older one would.
const ReaderVersion = readerVersion

// QueueScheduled exposes queueScheduled to integration tests in collection_test.
func QueueScheduled(ctx context.Context, pool *pgxpool.Pool, interval time.Duration) (bool, time.Time, error) {
	return queueScheduled(ctx, pool, interval)
}
