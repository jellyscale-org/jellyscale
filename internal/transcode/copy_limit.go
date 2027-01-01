package transcode

import (
	"context"
	"fmt"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

var errViewerPlaysCopy = fmt.Errorf("%w: a viewer is playing from the server", errInterrupted)

// yieldCopy stops a copy made ahead of time once a viewer plays and its film is
// on shared storage, until ctx ends. What it made stays, and a later pass goes on.
func (w *Worker) yieldCopy(ctx context.Context, stop context.CancelCauseFunc, source string) {
	_, shared := w.turnLocations()
	if len(shared) == 0 {
		return
	}
	ticker := time.NewTicker(collection.YieldEvery)
	defer ticker.Stop()
	for {
		var needs bool
		err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_sources
			WHERE id = $1::uuid AND location = ANY($2::text[])) AND `+collection.PlayingSQL, source, shared).Scan(&needs)
		if err == nil && needs {
			stop(errViewerPlaysCopy)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// filmsFor is films as the job reads them. A copy made ahead of time is held to
// its location's read limit; a conversion a viewer waits for is not.
func (w *Worker) filmsFor(job claimed, location string, films store.Store) store.Store {
	if limit := w.ReadLimits[location]; job.Prepare && limit > 0 {
		return store.Paced(films, store.NewPace(limit))
	}
	return films
}

// stallAfter is how long the job may make no segment. A copy held to a limit is
// given time on top to read eight times an average segment's share of the film:
// segments vary that much, and waiting longer costs a copy nothing.
func (w *Worker) stallAfter(job claimed, location string, size int64, segments int) time.Duration {
	after := orDefault(w.Stall, 30*time.Second)
	if job.Prepare {
		after += store.SlowReadAllowance(4*size/int64(segments), w.ReadLimits[location])
	}
	return after
}
