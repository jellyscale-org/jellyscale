package transcode

import (
	"context"
	"errors"
	"log/slog"
	"path"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A viewer can play on through pieces no job of its play made: ones an earlier
// play left stored. A job that reaches such a run stops, for the run is made, and
// two things then keep the conversion ahead of the viewer: the job's row says how
// far the run goes (recordStoredRun), and the viewer's asks queue the helper that
// goes on past it once the lead reaches the run's end (KeepAhead).

// recordStoredRun says in the row of a job that stops at a stored piece where the
// run of stored pieces it stops at ends. The fall-behind rule counts how far a
// film is made from rows alone: a run left out reads as a conversion that stands
// still while the viewer plays through it, and ends the playback when the viewer
// comes near its end. The run goes in stored_to, not next_segment: that is what
// the job made, in no other row, and a helper's chunk may lie inside the run. A
// listing or a write that fails leaves the row as it was: what is stored stays
// stored.
func (w *Worker) recordStoredRun(ctx context.Context, job claimed, log *slog.Logger, from, count int) {
	listed, _, err := w.Segments.List(ctx, path.Dir(pieceKey(job.Hash, job.Generation, 0)))
	if err == nil {
		stored := make(map[string]bool, len(listed))
		for _, object := range listed {
			stored[object.Key] = true
		}
		end := from
		for end < count && stored[pieceKey(job.Hash, job.Generation, end)] {
			end++
		}
		_, err = w.Pool.Exec(ctx, `UPDATE transcode_jobs SET stored_to = $2
			WHERE id = $1 AND worker = $3 AND state = 'running' AND stored_to < $2`, job.ID, end, w.ID)
	}
	if err != nil {
		log.Warn("recording the stored segments a job caught up with failed; the playback is judged without them", "error", err)
	}
}

// KeepAhead queues a helper at the first segment past n that no row, no live job
// and no stored piece covers, once the lead of n reaches it. n is the segment the
// viewer asked for last, and the lead is the one a job's own limit keeps to, so
// nothing is made further ahead than a running job would run: where a run of stored
// pieces ends, the helper that makes what follows is running when the viewer comes
// to it, and not started by the ask that finds the piece missing. The helper is
// every other helper's kind: it belongs to the spec's viewers and follows the
// furthest of them, it is queued only where a worker has the room free (D-046), it
// takes no job of the viewer's and stops when no viewer is left. A viewer who asks
// nothing starts nothing.
//
// shortcut: where no worker has the room for the helper, the viewer's job starts at the
// ask for the missing piece, and a viewer within the fall-behind window of the made
// film's end before that ask is judged as for any conversion that stands still; start the
// viewer's job here once the viewer is that near, if full machines make that common.
//
// shortcut: a stored run no job stopped at is in no row, nor is one past the row of a
// job that ended some other way, so the helper after it is queued by the ask for its
// last piece and not a lead before; list the store here if that proves too late.
func (j *Jobs) KeepAhead(ctx context.Context, spec playback.Spec, hash string, generation, version int, layout playback.Layout, n int) error {
	if n < 0 {
		return nil
	}
	first, _, err := madeRun(ctx, j.Pool, hash, n+1)
	if err != nil || first >= limitFor(layout, n, defaultLead) {
		return err
	}
	// Most asks end here: queueing takes the placement locks, which an ask inside a made run has no need of.
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	if _, live, err := liveJobAtID(ctx, j.Pool, hash, first, queue, reserve); live || err != nil {
		return err
	}
	// A stored piece that no row records, whose job's rows are gone, is nothing to make.
	if _, err := j.Segments.Stat(ctx, pieceKey(hash, generation, first)); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	desk := helperDesk{Pool: j.Pool, Log: j.log(), Replica: j.Replica, QueueTimeout: j.QueueTimeout, ReserveTimeout: j.ReserveTimeout,
		Idle: defaultIdle, Chunk: defaultChunkSegments}
	_, _, err = desk.try(ctx, claimed{Hash: hash, Spec: spec, OutputVersion: version}, first/defaultChunkSegments, first)
	return err
}
