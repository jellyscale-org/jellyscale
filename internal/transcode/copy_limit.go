package transcode

import (
	"time"

	"jellyscale/internal/store"
)

// filmsFor is films as the job reads them. A copy made ahead of time is held to
// its location's read limit; a conversion a viewer waits for is not.
func (w *Worker) filmsFor(job claimed, location string, films store.Store) store.Store {
	if limit := w.ReadLimits[location]; job.Prepare && limit > 0 {
		return store.Paced(films, store.NewPace(limit))
	}
	return films
}

// stallAfter is how long the job may make no segment. A copy held to a limit is
// given the time to read a segment's share of the film on top, or a low limit
// would stop it at every try.
func (w *Worker) stallAfter(job claimed, location string, size int64, segments int) time.Duration {
	after := orDefault(w.Stall, 30*time.Second)
	if job.Prepare {
		after += store.SlowReadAllowance(size/int64(segments), w.ReadLimits[location])
	}
	return after
}
