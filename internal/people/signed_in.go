package people

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DeviceSignedIn is Service.DeviceSignedIn for a role that signs nobody in and
// holds only the database: the same predicate, asked the same way.
func DeviceSignedIn(ctx context.Context, pool *pgxpool.Pool, deviceID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return deviceSignedIn(ctx, pool, deviceID)
}
