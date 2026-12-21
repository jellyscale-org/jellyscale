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
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	live := `(` + queuedLiveSQL("", "$5", "$6") + ` OR (state = 'running' AND lease_expires_at > now()))`
	var seeking bool
	// The viewer's own job is not a reservation, which its first request takes wherever it asks; the job that would
	// make n is looked for as ensure looks.
	err = db.Retry(ctx, j.Pool, func() error {
		return j.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND owner = $4 AND NOT reserved AND `+live+`)
			AND NOT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND NOT prepare AND `+live+`
				AND start_segment <= $2 AND $2 < next_segment + $3)`,
			hash, n, catchUpSegments, viewer.PlaySessionID, queue.Seconds(), reserve.Seconds()).Scan(&seeking)
	})
	if err != nil || !seeking {
		return false, err
	}

	newTimer := j.NewTimer
	if newTimer == nil {
		newTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
			timer := time.NewTimer(d)
			return timer.C, timer.Stop
		}
	}
	fire, stop := newTimer(orDefault(j.SeekSettle, seekSettle))
	defer stop()
	select {
	case <-fire:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	}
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
