package transcode

import (
	"context"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// joining is whether capacity that could hold a job of the spec is known to be
// joining: a worker that registered but has not published its capacity yet, a
// worker taking its liveness lock again, or a helper queued for the spec. All
// three are real joins already recorded in Postgres, never an expectation that
// one might happen, and none outlives the lease by which a worker or a queued
// job is counted.
func joining(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string) (bool, error) {
	var known bool
	err := q.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM transcode_nodes WHERE roles = 'worker' AND output_version = $2
			AND seen_at > now() - make_interval(secs => $3)
			AND ((slots = 0 AND cores = 0) OR (locked AND NOT `+lockHeld("id")+`)))
		OR EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND helper AND state = 'queued'
			AND created_at > now() - make_interval(secs => $4))`,
		hash, playback.OutputVersion, liveTiming("counted").Seconds(), queueTimeout.Seconds()).Scan(&known)
	return known, err
}

// JoiningIn is joining in the caller's transaction, so a playback's end
// decision reads the same database snapshot as its fall-behind sample.
func (j *Jobs) JoiningIn(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string) (bool, error) {
	return joining(ctx, q, hash)
}

// waitableAdmission says whether a real join could give this refusal a
// placement. A film no machine can hold, a remembered failure, a slow store and
// a store mismatch are not changed by another worker arriving.
func waitableAdmission(reason string) bool {
	switch reason {
	case playback.NoWorkerRunning, playback.NoWorkerOfThisOutputVersion,
		playback.NoWorkerWithFreeCores, playback.NoWorkerWithFreeMemory,
		playback.NoWorkerWithFreeScratch, playback.WorkersAtCopyBound:
		return true
	}
	return false
}
