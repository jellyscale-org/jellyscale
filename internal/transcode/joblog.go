package transcode

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

// The operator follows one conversion through the log by its job: queued names
// the replica that made the row, active the worker that holds it, and a helper
// its parent. No record names a viewer, a device or a link.

// logger is the worker's log, or slog's default for a Worker made without one.
func (w *Worker) logger() *slog.Logger {
	if w.Log == nil {
		return slog.Default()
	}
	return w.Log
}

func (j *Jobs) log() *slog.Logger {
	if j.Log == nil {
		return slog.Default()
	}
	return j.Log
}

// Ways a playback's delivery is had, for the operator's log at Play.
const (
	DeliveryMade       = "made"        // Its start is stored already: no conversion runs for it.
	DeliveryInProgress = "in-progress" // A live job serves its start, and the playback joins it.
	DeliveryNew        = "new"         // A new job is to make it.
)

// Delivery says how a playback of the spec that starts at segment start, of
// want segments in all (0 when its length is not known), gets its pieces now:
// made whole already, from a job in progress, or from a new job. It reads
// Postgres only and decides nothing.
func (j *Jobs) Delivery(ctx context.Context, hash string, start, want int) (string, error) {
	end, made, err := madeRun(ctx, j.Pool, hash, max(start, 0))
	if err != nil || (made && (want == 0 || end >= want)) {
		return DeliveryMade, err
	}
	live, err := liveJobAt(ctx, j.Pool, hash, start)
	if err != nil || !live {
		return DeliveryNew, err
	}
	return DeliveryInProgress, nil
}

// WatchedJobIn is the job the playback's row of the spec last named, or 0.
func (j *Jobs) WatchedJobIn(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, playSessionID, hash string) (int64, error) {
	var job int64
	err := q.QueryRow(ctx, `SELECT COALESCE(max(job_id), 0) FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2`,
		playSessionID, hash).Scan(&job)
	return job, err
}

// jobStateWord is a job's state as the operator reads it.
func jobStateWord(state string) string {
	if state == "running" {
		return "active"
	}
	return state
}
