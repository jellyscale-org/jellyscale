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
// furthest of them, it is queued only where a worker has the room free, it
// takes no job of the viewer's and stops when no viewer is left. A viewer who asks
// nothing starts nothing.
//
// Where no worker has the room for the helper and the film made ends within the
// fall-behind window of n (keptSegments), the viewer's own job is queued at the first
// segment instead (startAhead): it takes the room of any helper that keeps no viewer's
// window, and it is running, or waiting for a worker, before the ask for the missing
// piece comes, which a viewer with no film left to wait on cannot afford to start from.
// It is queued only for a viewer with no live job of its own, whose job is making what
// the viewer waits on, and only where Play would admit it, so a cluster whose workers
// are full of other viewers' jobs is not asked for one every queue timeout.
//
// A sound track has no helper. Where its stored pieces end, the viewer's own job is
// queued at once: its reservation, promoted to start there while it is held, which
// takes no room Play did not admit, and after that a new job only where Play would
// admit one.
//
// shortcut: a stored run no job stopped at is in no row, nor is one past the row of a
// job that ended some other way, so the helper after it is queued by the ask for its
// last piece and not a lead before; list the store here if that proves too late.
func (j *Jobs) KeepAhead(ctx context.Context, spec playback.Spec, hash string, generation, version int, layout playback.Layout, viewer Viewer, n int) error {
	if n < 0 {
		return nil
	}
	first, _, err := madeRun(ctx, j.Pool, hash, n+1)
	if err != nil || first >= limitFor(layout, n, defaultLead) {
		return err
	}
	// Most asks end here: queueing takes the placement locks, which an ask inside a made run has no need of.
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	id, live, err := liveJobAtID(ctx, j.Pool, hash, version, first, queue, reserve)
	if err != nil {
		return err
	}
	if live {
		// A reservation covers the pieces near its start and makes none of them until it is promoted, which for sound is here.
		if !spec.AudioOnly {
			return nil
		}
		var own bool
		err := j.Pool.QueryRow(ctx, "SELECT reserved AND owner = $2 FROM transcode_jobs WHERE id = $1", id, viewer.PlaySessionID).Scan(&own)
		if err != nil || !own {
			return err
		}
	}
	// A stored piece that no row records, whose job's rows are gone, is nothing to make.
	if _, err := j.Segments.Stat(ctx, pieceKey(hash, generation, first)); !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if spec.AudioOnly {
		return j.startAhead(ctx, spec, hash, version, viewer, first)
	}
	admitted, _, err := ownerReplacement(ctx, j.Pool, viewer.PlaySessionID, hash)
	if err != nil {
		return err
	}
	desk := helperDesk{Pool: j.Pool, Log: j.log(), Replica: j.Replica, QueueTimeout: j.QueueTimeout, ReserveTimeout: j.ReserveTimeout,
		Idle: defaultIdle, Chunk: defaultChunkSegments}
	_, noRoom, err := desk.try(ctx, claimed{Hash: hash, Spec: spec, OutputVersion: version, Admitted: admitted}, first/defaultChunkSegments, first)
	if err != nil || !noRoom || first-n >= keptSegments {
		return err
	}
	return j.startAhead(ctx, spec, hash, version, viewer, first)
}

// errNothingToStart is what an early start is told where a live job makes the piece, or the viewer's own job is live: it
// starts nothing and stops nothing.
var errNothingToStart = errors.New("a live job makes the piece, or the viewer's own job is live")

// startAhead queues the viewer's own job at segment first, which ensure joins if a job
// covers it, so that the asks of one viewer queue one. What refuses the job (a viewer who
// stopped, a failure the film remembers, no worker to be had) refuses the viewer's own
// ask for the piece too, which says so and is judged by its playback. A viewer starts
// nothing where a job makes the piece, even one that came to since KeepAhead looked, which
// the viewer's ask for the piece joins, or where the viewer's own job is live: that job
// makes what the viewer asks for.
func (j *Jobs) startAhead(ctx context.Context, spec playback.Spec, hash string, version int, viewer Viewer, first int) error {
	id, created, _, err := j.ensureVersion(ctx, spec, hash, version, viewer.PlaySessionID, first, first, true)
	var failed FailedError
	switch {
	case errors.Is(err, ErrStopped), errors.Is(err, ErrNoWorker), errors.Is(err, ErrBusy), errors.Is(err, ErrOtherVersion), errors.Is(err, errNothingToStart), errors.As(err, &failed):
		return nil
	case err != nil:
		return err
	case created:
		earlyStarts.Inc()
		j.log().Info("a viewer's conversion job was queued before its ask: the film made ahead of it ends soon and no helper makes what follows",
			"job", id, "replica", j.Replica, "spec", hash, "item", spec.Item, "playback", viewer.PlaySessionID, "start", first)
	}
	return nil
}
