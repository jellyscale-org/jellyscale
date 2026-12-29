package transcode

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// joining is whether capacity that could hold a job of the spec is known to be
// joining the caller's output version: a worker that registered but has not
// taken its liveness lock and published its capacity yet, or, when helpers are
// asked for, a helper queued for the spec. Only a row that never took its lock
// and has no capacity yet is a worker with figures still coming: a stopped,
// stale, lockless, zero-capacity or no-store worker row has none. Both signals
// are real joins already recorded in Postgres, never an expectation that one
// might happen, and neither outlives the lease by which a worker or a queued
// job is counted. Admission asks for workers only: a queued helper claimed
// elsewhere frees no room for a new viewer and so is not incoming capacity.
func joining(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, version int, queue time.Duration, helpers bool) (bool, error) {
	var known bool
	err := q.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM transcode_nodes WHERE roles = 'worker' AND output_version = $2
			AND seen_at > now() - make_interval(secs => $3)
			AND slots = 0 AND cores = 0 AND NOT locked AND NOT draining)
		OR ($5::boolean AND EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND helper AND NOT prepare AND state = 'queued'
			AND created_at > now() - make_interval(secs => $4)))`,
		hash, version, liveTiming("counted").Seconds(), queue.Seconds(), helpers).Scan(&known)
	return known, err
}

// JoiningIn is joining in the caller's transaction, for the plan's output
// version. A falling-behind playback's end decision counts a queued helper too:
// that helper is making film the playback still needs.
func (j *Jobs) JoiningIn(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, version int) (bool, error) {
	return joining(ctx, q, hash, version, orDefault(j.QueueTimeout, queueTimeout), true)
}

// WaitableAdmission says whether a real join could change this refusal now:
// the workers counted can hold the job, so room or another worker arriving can
// give it a placement. A film no current machine can hold, a remembered
// failure, a slow store, a store mismatch and a budget no worker has are not
// a reason to wait for one.
func WaitableAdmission(reason string) bool {
	switch reason {
	case playback.NoWorkerRunning, playback.NoWorkerOfThisOutputVersion,
		playback.NoWorkerWithFreeCores, playback.NoWorkerWithFreeMemory,
		playback.NoWorkerWithFreeScratch, playback.WorkersAtCopyBound:
		return true
	}
	return false
}
