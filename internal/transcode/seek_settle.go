package transcode

import (
	"context"
	"time"

	"jellyscale/internal/db"
)

// seekSettle is how long a request that would replace the viewer's own job waits, when Jobs.SeekSettle says no
// other time, for the viewer to stop asking for segments elsewhere: longer than the quarter second between the
// seeks of a key held down.
const seekSettle = 350 * time.Millisecond

// settle holds back a request that would replace the viewer's own running job until the viewer has stopped asking
// for segments elsewhere, so that a viewer who seeks again and again starts one job, where it lands, and not one
// at every stop. It waits only if the viewer has such a job and no live job would make segment n: a first request,
// one that a job reaches or that joins another viewer's, and the init segment never wait. It reports whether it
// waited. It holds no transaction or lock while it waits, so no other viewer waits with it. Whether the viewer has
// moved on is judged where the request is placed, not here: see movedOn.
func (j *Jobs) settle(ctx context.Context, hash string, viewer Viewer, n int) (waited bool, err error) {
	seeking, err := j.wouldReplace(ctx, hash, viewer, n, false)
	if err != nil || !seeking {
		return false, err
	}
	fire, stop := j.timer(orDefault(j.SeekSettle, seekSettle))
	defer stop()
	select {
	case <-fire:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// SupersededError is ErrSuperseded for the request of Viewer for segment N of the spec of Hash, which its caller holds
// back with HoldBack before it tells its client to ask again.
type SupersededError struct {
	Hash   string
	Viewer Viewer
	N      int
}

func (SupersededError) Error() string { return ErrSuperseded.Error() }
func (SupersededError) Unwrap() error { return ErrSuperseded }

// HoldBack holds back a request that Segment answered with left until its client may be told to ask again, which is
// when it returns nil; it returns ctx's error if the client leaves first. The client is not told while the job the
// viewer's later ask started has made no segment: it asks again as it is told to, and that ask is the viewer's last, so
// it replaces that job before it has made anything, the client's other request is left behind in turn, and so on with
// no gesture of the viewer's, so that no job lives to make a segment or to be found without a worker. It looks again
// every pollInterval, and returns once that job has made a segment or ended, or the longest a request may wait for a
// segment has passed. ctx is the request's own: a limit on how long a request waits for a segment would end the hold
// that the job of a viewer who is slow to start needs, and so is no part of it. It holds no transaction or lock, and
// takes nothing a job needs.
func (j *Jobs) HoldBack(ctx context.Context, left SupersededError) error {
	deadline := time.NewTimer(orDefault(j.WaitTimeout, waitTimeout))
	defer deadline.Stop()
	for {
		held, err := j.wouldReplace(ctx, left.Hash, left.Viewer, left.N, true)
		if err != nil || !held {
			return err
		}
		again, stop := j.timer(pollInterval)
		select {
		case <-again:
			continue
		case <-deadline.C:
			err = nil
		case <-ctx.Done():
			err = ctx.Err()
		}
		stop()
		return err
	}
}

// wouldReplace is whether a request for segment n that is placed now would replace a job of the viewer's own: the
// viewer has a live job that is no reservation, which its first request takes wherever it asks, and no live job would
// make n, as ensure looks for one. With unmade the viewer's job must also have made no segment, whose next one is the
// one it started at.
func (j *Jobs) wouldReplace(ctx context.Context, hash string, viewer Viewer, n int, unmade bool) (replaces bool, err error) {
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	live := `(` + queuedLiveSQL("", "$5", "$6") + ` OR (state = 'running' AND lease_expires_at > now()))`
	err = db.Retry(ctx, j.Pool, func() error {
		return j.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND owner = $4 AND NOT reserved
				AND (NOT $7 OR next_segment <= start_segment) AND `+live+`)
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND NOT prepare AND `+live+`
				AND start_segment <= $2 AND $2 < next_segment + $3)`,
			hash, n, catchUpSegments, viewer.PlaySessionID, queue.Seconds(), reserve.Seconds(), unmade).Scan(&replaces)
	})
	return replaces, err
}

// timer is a timer of d on the clock the Jobs has: time.NewTimer's, unless NewTimer says another.
func (j *Jobs) timer(d time.Duration) (fire <-chan time.Time, stop func() bool) {
	if j.NewTimer != nil {
		return j.NewTimer(d)
	}
	timer := time.NewTimer(d)
	return timer.C, timer.Stop
}

// movedOn is whether a viewer whose last ask is asked, or -1 if it has asked for none, has left behind a request for
// segment n: its last ask is before n, or catchUpSegments or more after it, where a job started at n would not be. The
// segments just after n are the next ones of that job's run, which a player asks for in order. Each request records
// the segment it asks for as it arrives, so the last of them is where the viewer is now. A placement judges it under
// the viewer's row, which no later ask can change until the placement is made, so a request left behind replaces no
// job and joins none, however it came to be placed: after a wait, after the job it waited on was replaced, or after a
// look at the store that a seek overtook.
func movedOn(asked, n int) bool {
	return asked >= 0 && (asked < n || asked >= n+catchUpSegments)
}
