package transcode

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// A film that fell behind is remembered on its spec's record: the workers that
// were running it, and whether the machines or the made location looked like the
// cause. Play reads it so an unchanged arrangement is not admitted again at
// once, and a made location that could not keep up is answered as such.

// storeFailureWindow is how long a store-caused record refuses Play: the same 20 s a playback's made location is
// judged failing over (playback.StoreFailing, set from the same value by the role that builds both).
const storeFailureWindow = 20 * time.Second

func (j *Jobs) storeFailing() time.Duration {
	if j.StoreFailing > 0 {
		return j.StoreFailing
	}
	return storeFailureWindow
}

// recordSlow writes the spec's record in one statement: the workers of its running jobs, and the cause. cause says
// what the caller knows (store, of a made location that failed); "" decides from the jobs' own slow_cause, a store on
// any of them making it store and otherwise machine. It returns the cause written and the workers it named.
func recordSlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash, cause string) (string, []string, error) {
	var written string
	var workers []string
	err := q.QueryRow(ctx, `INSERT INTO spec_generations AS g (spec_hash, generation, slow_workers, slow_cause, slow_at)
		VALUES ($1, 0,
			ARRAY(SELECT DISTINCT worker FROM transcode_jobs WHERE spec_hash = $1 AND state = 'running' AND worker IS NOT NULL),
			CASE WHEN $2 <> '' THEN $2
				WHEN EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND state = 'running' AND slow_cause = 'store') THEN 'store'
				ELSE 'machine' END,
			now())
		ON CONFLICT (spec_hash) DO UPDATE SET slow_workers = EXCLUDED.slow_workers,
			slow_cause = EXCLUDED.slow_cause, slow_at = now()
		RETURNING slow_cause, slow_workers`, hash, cause).Scan(&written, &workers)
	return written, workers, err
}

// MakeSlow records that a playback of the spec ended because it fell behind. cause is store when the made location was
// the cause, and "" when the spec's running jobs say; the cause written and the workers it named are returned for the
// operator's line.
func (j *Jobs) MakeSlow(ctx context.Context, hash, cause string) (string, []string, error) {
	return recordSlow(ctx, j.Pool, hash, cause)
}

// MakeSlowIn is MakeSlow in the caller's transaction, so a report's end and its record land together.
func (j *Jobs) MakeSlowIn(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash, cause string) (string, []string, error) {
	return recordSlow(ctx, q, hash, cause)
}

// MadeRun is the end, as a segment number, of the run of stored pieces from segment from: a piece counts as stored if
// any job of the spec recorded it (start_segment up to next_segment, the film's own job and its helpers alike), and the
// first gap ends the run. ok is false when nothing covers from. It reads no film and no store.
func (j *Jobs) MadeRun(ctx context.Context, hash string, from int) (end int, ok bool, err error) {
	rows, err := j.Pool.Query(ctx, `SELECT start_segment, next_segment FROM transcode_jobs
		WHERE spec_hash = $1 AND next_segment > start_segment`, hash)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	type piece struct{ start, next int }
	var pieces []piece
	for rows.Next() {
		var at piece
		if err := rows.Scan(&at.start, &at.next); err != nil {
			return 0, false, err
		}
		pieces = append(pieces, at)
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	end, covered := from, false
	for {
		extended := false
		for _, at := range pieces {
			if at.start <= end && end < at.next {
				end, covered, extended = at.next, true, true
			}
		}
		if !extended {
			return end, covered, nil
		}
	}
}

// slowRecord is the spec's last fall-behind, as Play reads it.
type slowRecord struct {
	workers []string
	cause   string
	at      time.Time
}

// readSlow reads the spec's record of a film that fell behind.
func readSlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string) (slowRecord, error) {
	var record slowRecord
	err := q.QueryRow(ctx, `SELECT slow_workers, slow_cause, COALESCE(slow_at, now()) FROM spec_generations WHERE spec_hash = $1`, hash).
		Scan(&record.workers, &record.cause, &record.at)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return record, err
	}
	return record, nil
}

// applySlow refuses a play the spec's record says should not be tried again yet: a made location that could not keep up
// is cannot-convert-now within its window; a machine-caused end refuses only a shared arrangement whose workers are all
// the record's and still hold the jobs they held when it fell behind.
func (j *Jobs) applySlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, admission Admission, jobs []capJob) Admission {
	record, err := readSlow(ctx, q, hash)
	if err != nil || record.cause == "" {
		return admission
	}
	switch record.cause {
	case "store":
		if time.Since(record.at) < j.storeFailing() {
			admission.Reason = playback.StoreCannotKeepUp
			admission.Text = "the made location could not keep up with this film's last playback, and is given time to recover"
		}
		return admission
	case "machine":
		if admission.Reason != "" || admission.How != AdmittedShared {
			return admission
		}
		if slices.ContainsFunc(admission.Workers, func(worker string) bool { return !slices.Contains(record.workers, worker) }) {
			return admission // A worker the record does not name may help: one that joined, or one with room again.
		}
		if sharesFreed(record.workers, jobs) {
			return admission // The film's own jobs have let a share go, so the viewer's place can be tried again.
		}
		admission.Reason = playback.NoPairFastEnough
		admission.Text = "the workers that held this film's last playback could not keep up, so the same pair is not tried again until a worker joins or a share frees"
		return admission
	}
	return admission
}

// sharesFreed says a worker the record named no longer runs a job: the arrangement that fell behind has given a share
// back, so it is no longer the arrangement Play is refused on.
func sharesFreed(recorded []string, jobs []capJob) bool {
	for _, worker := range recorded {
		if !slices.ContainsFunc(jobs, func(job capJob) bool { return job.Worker == worker }) {
			return true
		}
	}
	return false
}
