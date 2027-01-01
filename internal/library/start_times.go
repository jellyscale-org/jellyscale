package library

import (
	"context"

	"jellyscale/internal/store"
)

// ReadStartTimes reads where a film's streams start and the frame rate its
// picture declares, as a scan does, pinned to object.ETag: what a reading made
// before those were stored lacks, and a restart of a conversion otherwise
// probes the film for. It reads no chapters and no index.
func ReadStartTimes(ctx context.Context, films store.Store, object store.Object) (probe Probe, err error) {
	film := Open(films, object)
	err = film.withInput(ctx, func(input string, _ *servedStore, reading *readingInput) error {
		description, _, err := film.ownMP4(ctx)
		if err != nil {
			return err
		}
		var hidden map[uint32]bool
		if description != nil {
			hidden = description.hidden
		}
		probe, _, err = probeInput(ctx, input, true, hidden, reading)
		return err
	})
	return probe, err
}
