package playback

import (
	"context"
	"time"

	"jellyscale/internal/db"
)

// databaseBlip is how long a request's read waits for Postgres that went away
// before it fails: a switchover or a restart that is over in a moment passes
// unseen, and an outage that lasts is still answered unavailable.
const databaseBlip = time.Second

// readAgain runs read, and runs it again once Postgres is back for as long as
// it fails because Postgres is away, for no longer than databaseBlip. read keeps
// the caller's own deadline: the wait is short, the read is not.
func (service *Service) readAgain(ctx context.Context, read func() error) error {
	waiting, stop := context.WithTimeout(ctx, databaseBlip)
	defer stop()
	attempts := 0
	err := db.Retry(waiting, service.Pool, func() error {
		if attempts++; attempts > 1 {
			databaseRetries.Inc()
		}
		return read()
	})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
