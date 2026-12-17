package transcode

import (
	"context"
	"errors"
	"log/slog"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A viewer can play on through pieces no job of its play made: ones an earlier
// play left stored. A job that reaches such a run stops, for the run is made, and
// two things then keep the conversion ahead of the viewer: the job's row says how
// far the run goes (recordStoredRun), and the viewer's asks start the job that
// goes on past it once the lead reaches the run's end (KeepAhead).

// recordStoredRun gives the row of a job that stops at a stored piece the run of
// stored pieces it stops at that no other row accounts for. The fall-behind rule
// counts how far a film is made from rows alone: a run left out reads as a
// conversion that stands still while the viewer plays through it, and ends the
// playback when the viewer comes near its end. A piece another job made is in
// that job's row, and stays in that row alone, so the run ends where a row of
// another job covers it, has made pieces past it, or is live and starts at or
// past it: a helper stopping at the chunk of the next one records nothing. A
// listing or a write that fails leaves the row as it was: what is stored stays
// stored.
func (w *Worker) recordStoredRun(ctx context.Context, job claimed, log *slog.Logger, from, count int) {
	listed, _, err := w.Segments.List(ctx, "segments/"+job.Hash)
	if err == nil {
		stored := make(map[string]bool, len(listed))
		for _, object := range listed {
			stored[object.Key] = true
		}
		end := from
		for end < count && stored[pieceKey(job.Hash, job.Generation, end)] {
			end++
		}
		_, err = w.Pool.Exec(ctx, `UPDATE transcode_jobs j SET next_segment = claim.at
			FROM (SELECT LEAST($2::int, COALESCE(min(GREATEST(o.start_segment, $4::int)), $2::int)) AS at
				FROM transcode_jobs o WHERE o.spec_hash = $5 AND o.id <> $1
				AND (o.next_segment > GREATEST(o.start_segment, $4::int)
					OR o.start_segment >= $4::int AND `+live("o")+`)) claim
			WHERE j.id = $1 AND j.worker = $3 AND j.state = 'running' AND j.next_segment < claim.at`,
			job.ID, end, w.ID, from, job.Hash)
	}
	if err != nil {
		log.Warn("recording the stored segments a job caught up with failed; the playback is judged without them", "error", err)
	}
}

// KeepAhead starts the viewer's job at the first segment past n that no row, no
// live job and no stored piece covers, once the lead of n reaches it. n is the
// segment the viewer asked for last, and the lead is the one a job's own limit
// keeps to, so nothing starts further ahead than a running job would run: where a
// run of stored pieces ends, the job that makes what follows is already running
// when the viewer comes to it, and not started by the ask that finds the piece
// missing. A viewer who asks nothing starts nothing.
//
// shortcut: a stored run no job stopped at is in no row (nor is one past the row of
// a job that ended some other way), so the job after it starts at the ask for its
// last piece and not a lead before; list the store here if that proves too late.
func (j *Jobs) KeepAhead(ctx context.Context, spec playback.Spec, hash string, generation, version int, viewer Viewer, layout playback.Layout, n int) error {
	if n < 0 {
		return nil
	}
	first, _, err := madeRun(ctx, j.Pool, hash, n+1)
	if err != nil || first >= limitFor(layout, n, defaultLead) {
		return err
	}
	// Most asks end here: ensure takes the placement locks, which an ask inside a made run has no need of.
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	if _, live, err := liveJobAtID(ctx, j.Pool, hash, first, queue, reserve); live || err != nil {
		return err
	}
	// A stored piece that no row records, whose job's rows are gone, is nothing to make.
	if _, err := j.Segments.Stat(ctx, pieceKey(hash, generation, first)); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, _, _, err = j.ensureVersion(ctx, spec, hash, version, viewer.PlaySessionID, first, first)
	return err
}
