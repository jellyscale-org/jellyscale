package transcode

import (
	"context"

	playback "jellyscale/internal/spec"
)

// SegmentKey names segment n of a spec at generation 0 in the transcode store, n -1 being the init segment.
func SegmentKey(hash string, n int) string { return pieceKey(hash, 0, n) }

// Watch records that the viewer asked for something on the spec. It returns
// ErrStopped if the viewer was stopped, so a request still in flight when
// playback ended can't start work again. segment is the one asked for, or
// negative for a request that names none (a playlist, the init segment, or a
// wait that goes on); the worker bounds a job by the segment each viewer asked
// for last, so it rides on the write that was made anyway.
func (j *Jobs) Watch(ctx context.Context, v Viewer, hash string, segment int) error {
	_, _, err := j.WatchFirst(ctx, v, hash, segment)
	return err
}

// Segment returns segment n of a spec (-1 is the init segment): from the
// store if it's there, else once the active job that will make it has, else
// after starting a job at n. It gives up with an error rather than hang.
// Any job's first segment brings the init segment with it, so a request for
// the init joins a live job, or starts one at startAt, where the viewer
// starts.
// The caller sends the segment and closes it; the wait is over when it is found.
// It records no segment asked for, as a replica that records none: a caller that bounds the job calls Watch first.
func (j *Jobs) Segment(ctx context.Context, spec playback.Spec, hash string, viewer Viewer, n, startAt int) (*StoredSegment, error) {
	_, generation, err := j.WatchFirst(ctx, viewer, hash, -1)
	if err != nil {
		return nil, err
	}
	return j.PlanSegment(ctx, spec, hash, generation, playback.OutputVersion, viewer, n, startAt)
}

// MadeRun is the end, as a segment number, of the contiguous run of stored
// pieces from segment from: a piece counts as stored if any job of the spec
// recorded it (start_segment up to next_segment, or on to stored_to where the job
// stopped at a run of pieces already stored; the film's own job and its helpers
// alike), and the first gap ends the run. A job that made no segment recorded
// nothing, whatever its stored_to says. ok is false when nothing covers from. It
// reads no film and no store.
func (j *Jobs) MadeRun(ctx context.Context, hash string, from int) (end int, ok bool, err error) {
	return madeRun(ctx, j.Pool, hash, from)
}

// ensure returns the active job that will produce segment n, starting one at
// start if there is none. The advisory lock makes check-then-insert atomic per
// spec, so concurrent requests for one missing segment start one job. A
// request replaces the same viewer's previous job, whether it joins another
// viewer's job or starts its own; that one stops at its next heartbeat. Other
// viewers' jobs, and any a viewer has lately used, are left running.
func (j *Jobs) ensure(ctx context.Context, spec playback.Spec, hash, owner string, n, start int) (int64, bool, error) {
	id, created, _, err := j.ensureVersion(ctx, spec, hash, playback.OutputVersion, owner, n, start, false)
	return id, created, err
}

func (w *Worker) claim(ctx context.Context) (claimed, bool, error) {
	return w.claimIn(ctx, "")
}

// insertHelper queues a helper that starts at segment start of the chunk. done
// is false if the chunk is taken, so the next may be tried, and true if the
// helper was queued or nothing more should be: no viewer, or no cores to spare.
// Under the lock that serializes every decision to take cores for a helper, as
// ensure's serializes a spec's jobs.
func (w *Worker) insertHelper(ctx context.Context, job claimed, chunk, start int) (done bool, err error) {
	done, _, err = w.tryHelper(ctx, job, chunk, start)
	return done, err
}

// tryHelper is insertHelper that also says whether the helper was not queued for want of room.
func (w *Worker) tryHelper(ctx context.Context, job claimed, chunk, start int) (done, noRoom bool, err error) {
	return w.tryHelperWith(ctx, job, chunk, start, false)
}

// room says whether a job of the cost fits on some worker, and if not, why, in
// the words of a refusal.
func (l *ledger) room(job capJob) (string, bool) {
	_, text, _ := l.why(job)
	return text, text == ""
}
