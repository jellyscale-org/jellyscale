package transcode

import (
	"context"
	"fmt"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

var (
	errViewerPlaysCopy = fmt.Errorf("%w: a viewer is playing from the server", errInterrupted)
	errScanReadsCopy   = fmt.Errorf("%w: a scan is reading the library", errInterrupted)
	errViewerReadsCopy = fmt.Errorf("%w: a viewer's subtitles are being read from the film's location", errInterrupted)
)

// yieldCopy stops a copy made ahead of time, until ctx ends, once a viewer plays
// and its film is on shared storage, or a scan reads, or a viewer waits for a
// pass over a film there, and that storage is shared or limited. What it made
// stays, and a later pass goes on.
func (w *Worker) yieldCopy(ctx context.Context, stop context.CancelCauseFunc, source string) {
	turns, shared := w.turnLocations()
	if len(turns) == 0 {
		return
	}
	ticker := time.NewTicker(collection.YieldEvery)
	defer ticker.Stop()
	for {
		var playing, scanning, asked bool
		err := w.Pool.QueryRow(ctx, `SELECT location = ANY($2::text[]) AND `+collection.PlayingSQL+`,
				location = ANY($3::text[]) AND `+collection.ScanningSQL+`,
				location = ANY($3::text[]) AND `+viewerPassSQL("media_sources.location")+`
			FROM media_sources WHERE id = $1::uuid`, source, shared, turns).Scan(&playing, &scanning, &asked)
		switch {
		case err != nil:
		case playing:
			stop(errViewerPlaysCopy)
			return
		case scanning:
			stop(errScanReadsCopy)
			return
		case asked:
			stop(errViewerReadsCopy)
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
