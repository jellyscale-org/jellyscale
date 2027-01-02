package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

const (
	// A job whose next segment is within this many of the one asked for is
	// worth waiting on; further ahead, a restart gets there sooner.
	catchUpSegments = 3
	pollInterval    = 250 * time.Millisecond
	maxRestarts     = 3
)

// Errors a waiting request can end with.
var (
	// ErrStopped: the viewer was told to stop, or isn't the one who started it.
	ErrStopped = errors.New("playback session ended")
	// ErrNoWorker: a job sat in the queue and no worker is running.
	ErrNoWorker = errors.New("no transcode worker is running")
	// ErrBusy: a job sat in the queue and no worker had the cores it costs.
	ErrBusy = errors.New("no worker had the cores the transcode job costs")
	// ErrOtherVersion: a job sat in the queue and only workers of another output
	// version run, which may not take it.
	ErrOtherVersion = errors.New("no transcode worker of the job's output version is running")
	// ErrTimeout: the segment didn't appear in time.
	ErrTimeout = errors.New("timed out waiting for the segment")
	// ErrLockWaitExpired: a worker's liveness lock was not retaken within the grace Reserve waits.
	ErrLockWaitExpired = errors.New("a worker's lock was not retaken within the wait")
	// ErrSuperseded: the viewer's last ask is for a segment this request's job would not reach, so no job was
	// started or joined for this request. It is not a cancellation: the client may still be waiting. A request is
	// answered with it at once, as a SupersededError, and its caller holds it back with HoldBack.
	ErrSuperseded = errors.New("the viewer asked for another segment")
)

// OtherVersionError reports that live workers are running, but none matches
// the job's output version. It satisfies errors.Is(err, ErrOtherVersion).
type OtherVersionError struct {
	JobVersion     int
	WorkerVersions []int
}

func (e OtherVersionError) Error() string {
	if len(e.WorkerVersions) == 0 {
		return ErrOtherVersion.Error()
	}
	return fmt.Sprintf("no transcode worker of output version %d is running (live worker output versions: %v)", e.JobVersion, e.WorkerVersions)
}

func (e OtherVersionError) Is(target error) bool { return target == ErrOtherVersion }

func intsFromInt32(in []int32) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, len(in))
	for i, v := range in {
		out[i] = int(v)
	}
	return out
}

// FailedError carries why a transcode job failed.
type FailedError struct{ Reason string }

func (e FailedError) Error() string { return "transcode failed: " + e.Reason }

// Viewer is one playback session watching a spec.
type Viewer struct {
	PlaySessionID, DeviceID, UserID string
	// Item is the compact item ID, for a Stopped report that has no session.
	Item string
}

// Jobs is the stream replica's side of transcoding: it records who watches,
// finds or starts the job that will make a segment, and waits for it.
type Jobs struct {
	Pool     *pgxpool.Pool
	Segments store.Store
	// SegmentsURI is the name of Segments' location, for an error to name.
	SegmentsURI string
	// Replica names this process in the log of a job it queues.
	Replica string
	Hub     *Hub
	// QueueTimeout is how long a job may wait for a worker. ReserveTimeout is
	// how long an unfetched Play's reserved job holds its room without a segment
	// request or live Report refreshing it. WaitTimeout bounds a request, and the
	// hold of one the viewer left behind. Zero means the defaults: 6, 30, and 90 seconds.
	QueueTimeout, ReserveTimeout, WaitTimeout time.Duration
	// StoreFailing is how long a store-caused fall-behind refuses Play: 20 s
	// unless a role or check sets another. GPUSlowCooldown is how long a single
	// GPU worker that fell behind on a GPU-encoded job cools down before
	// admission retries it (default defaultGPUCooldown, 5 m).
	StoreFailing    time.Duration
	GPUSlowCooldown time.Duration
	// SeekSettle is how long a request that would replace the viewer's own job waits for the viewer to stop
	// seeking: 350 ms when zero. NewTimer makes the timers of that wait and of the looks a request the viewer has left
	// behind takes while it is held back, time.NewTimer's channel and Stop when nil.
	SeekSettle time.Duration
	NewTimer   func(time.Duration) (<-chan time.Time, func() bool)

	Log *slog.Logger // Optional.

}

// Rendition kinds stored in transcode_jobs.kind.
const (
	jobKindMuxed = playback.RenditionMuxed
	jobKindAudio = playback.RenditionAudio
)

// knownJobKinds lists the transcode_jobs.kind values this build understands
// and may claim.
var knownJobKinds = []string{jobKindMuxed, jobKindAudio}

// knownJobKind reports whether this build understands and may claim kind.
func knownJobKind(kind string) bool {
	return slices.Contains(knownJobKinds, kind)
}

// jobKindOf returns the transcode_jobs.kind value for spec.
func jobKindOf(spec playback.Spec) string {
	if spec.AudioOnly {
		return jobKindAudio
	}
	return jobKindMuxed
}

// queueTimeout is the default for a job's wait in the queue, which workers
// and replicas must agree on: older jobs are not started and do not count as
// live.
const queueTimeout = collection.QueueTimeout

// queueExpiredError is written when a queued unreserved job passes queueTimeout,
// by expireQueued (sweep, Reserve, place) or by a waiting request
// (queuedTooLong), so every waiter treats queue expiry identically regardless of
// which path cancelled the row first.
const queueExpiredError = "no worker took the job"

// waitTimeout is the default for the longest a request waits for a segment.
const waitTimeout = 90 * time.Second

// reserveTimeout is how long an unfetched Play's reserved job row holds its
// room without a segment request or live Report refreshing it. It outlives a
// segment Hold (7 s), ReportEvery (10 s), and StoreFailing (20 s), and matches
// Retry-After (30 s) so an abandoned Play frees its room without dropping a
// live viewer delayed by a transient store failure.
const reserveTimeout = 30 * time.Second

// sqlPrefix returns alias followed by a dot, or empty when alias is empty.
func sqlPrefix(alias string) string {
	if alias == "" {
		return ""
	}
	return alias + "."
}

// liveJobSQL is SQL true for a transcode_jobs row that is either queued without
// timing out (queueExpr seconds unreserved, reserveExpr seconds reserved,
// refreshed by WatchFirst and live Reports) or running with an unexpired lease.
func liveJobSQL(alias, queueExpr, reserveExpr string) string {
	p := sqlPrefix(alias)
	return `((` + p + `state = 'queued' AND ((NOT ` + p + `reserved AND ` + p + `created_at > now() - make_interval(secs => ` + queueExpr + `))
		OR (` + p + `reserved AND ` + p + `created_at > now() - make_interval(secs => ` + reserveExpr + `))))
		OR (` + p + `state = 'running' AND ` + p + `lease_expires_at > now()))`
}

// liveJobWindowSQL is SQL true when a transcode_jobs row's segment window
// covers segment segExpr (within catchUpSegments past next_segment).
func liveJobWindowSQL(alias, segExpr string) string {
	p := sqlPrefix(alias)
	return `(` + p + `start_segment <= ` + segExpr + ` AND ` + segExpr + ` < ` + p + `next_segment + ` + fmt.Sprint(catchUpSegments) + `)`
}

// expireQueued cancels queued jobs that reached queue waiting for a worker
// or reserved jobs that reached reserve without a media request or live report.
func expireQueued(ctx context.Context, pool *pgxpool.Pool, queue, reserve time.Duration) error {
	_, err := pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'cancelled',
		error = CASE WHEN reserved THEN 'reservation expired' ELSE $3 END,
		ended_at = now()
		WHERE state = 'queued' AND (
			(NOT reserved AND created_at <= now() - make_interval(secs => $1))
			OR (reserved AND created_at <= now() - make_interval(secs => $2)))`, queue.Seconds(), reserve.Seconds(), queueExpiredError)
	return err
}

// expireStale is expireQueued for a request that is not to write when there is
// nothing to cancel, which is nearly always.
func expireStale(ctx context.Context, pool *pgxpool.Pool, queue, reserve time.Duration) error {
	var stale bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs
		WHERE state = 'queued' AND (
			(NOT reserved AND created_at <= now() - make_interval(secs => $1))
			OR (reserved AND created_at <= now() - make_interval(secs => $2))))`, queue.Seconds(), reserve.Seconds()).Scan(&stale)
	if err != nil || !stale {
		return err
	}
	return expireQueued(ctx, pool, queue, reserve)
}

// storeMismatch says why the running processes can't share segments, or
// returns "" if they can. Its reason is playback.TranscodeStoreMismatch. Every process records its roles and transcodeStore in
// transcode_nodes, and this compares them, so a missing store and a different
// one are found the same way. What a process records identifies where its store is and
// holds no secret and no target, so it can be named. A process that is only a worker and has no store just extracts
// subtitles: it shares no segments, so it doesn't count.
func storeMismatch(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) (string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (store) roles, store FROM transcode_nodes
		WHERE seen_at > now() - make_interval(secs => $1) AND NOT (store = '' AND roles = 'worker')
		ORDER BY store, id LIMIT 2`, liveTiming("counted").Seconds())
	if err != nil {
		return "", err
	}
	type node struct{ Roles, Store string }
	nodes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[node])
	if err != nil || len(nodes) < 2 {
		return "", err
	}
	show := func(n node) string {
		if n.Store == "" {
			return n.Roles + " has no transcodeStore"
		}
		return fmt.Sprintf("%s has transcodeStore %q", n.Roles, n.Store)
	}
	return fmt.Sprintf("transcodeStore differs between roles: %s, but %s; it must be the same on every role", show(nodes[0]), show(nodes[1])), nil
}

// LiveWorkerVersions returns the count of live non-draining workers (holding
// their advisory lock when locked), how many run output version version, and
// the sorted distinct output versions they advertise.
func (j *Jobs) LiveWorkerVersions(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, version int) (workers, versionWorkers int, workerVersions []int, err error) {
	var raw []int32
	err = q.QueryRow(ctx, `SELECT count(*),
			count(*) FILTER (WHERE output_version = $2),
			COALESCE(array_agg(DISTINCT output_version ORDER BY output_version), '{}')
		FROM transcode_nodes
		WHERE (slots > 0 OR cores > 0) AND NOT draining AND seen_at > now() - make_interval(secs => $1)
			AND (NOT locked OR `+lockHeld("id")+`)`,
		liveTiming("counted").Seconds(), version).Scan(&workers, &versionWorkers, &raw)
	if err != nil {
		return 0, 0, nil, err
	}
	return workers, versionWorkers, intsFromInt32(raw), nil
}

// liveJobAt reports whether a job of the spec that serves segment start is
// running, or queued and not yet past queueTimeout, as a request for it would
// join; a negative start is any job.
func liveJobAt(ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, start int) (live bool, err error) {
	_, live, err = liveJobAtID(ctx, pool, hash, playback.OutputVersion, start, queueTimeout, reserveTimeout)
	return live, err
}

// liveJobAtID is liveJobAt returning the matched job's ID, preferring a
// viewer's job over a helper.
func liveJobAtID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, version, start int, queue, reserve time.Duration) (int64, bool, error) {
	id, _, _, _, live, err := liveJobAtInfo(ctx, q, hash, version, start, queue, reserve)
	return id, live, err
}

// liveJobAtInfo is liveJobAtID returning the matched job's ID, start segment,
// and any carried admitted baseline for the requested output version.
func liveJobAtInfo(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, version, start int, queue, reserve time.Duration) (int64, int, *AdmittedBasis, bool, bool, error) {
	if version == 0 {
		version = playback.OutputVersion
	}
	var id int64
	var jobStart int
	var admitted []byte
	var helper bool // Only a helper makes it: no viewer's job of the spec is live.
	err := q.QueryRow(ctx, `SELECT id, start_segment, admitted, helper FROM transcode_jobs WHERE spec_hash = $1
		AND output_version = $5
		AND NOT prepare
		AND `+liveJobSQL("", "$2", "$4")+`
		AND ($3 < 0 OR `+liveJobWindowSQL("", "$3")+`)
		ORDER BY helper ASC, id LIMIT 1`,
		hash, queue.Seconds(), start, reserve.Seconds(), version).Scan(&id, &jobStart, &admitted, &helper)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil, false, false, nil
	}
	return id, jobStart, unmarshalAdmittedBasis(admitted), helper, err == nil, err
}

// Register records this process in transcode_nodes until ctx ends, and then
// removes it, so a graceful stop is seen at once. slots is 0 unless it runs a
// worker.
func Register(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, id, roles, store string, slots int, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, output_version) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET seen_at = now()`, id, roles, store, slots, playback.OutputVersion); err != nil && ctx.Err() == nil {
			log.Warn("registering with the transcode nodes failed", "error", err)
		}
		select {
		case <-ctx.Done():
			gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveTiming("deleteBound"))
			defer cancel()
			pool.Exec(gone, "DELETE FROM transcode_nodes WHERE id = $1", id) //nolint:errcheck
			return
		case <-ticker.C:
		}
	}
}

// StreamReplica names one stream replica that is running, or "" when none is.
func StreamReplica(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `SELECT id FROM transcode_nodes WHERE roles = 'stream' AND seen_at > now() - make_interval(secs => $1)
		ORDER BY random() LIMIT 1`, liveTiming("counted").Seconds()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// pieceKey names segment n of a spec at a generation (spec_generations). Generation 0 has the keys pieces had
// before generations, so what was stored before them is its own.
func pieceKey(hash string, generation, n int) string {
	folder := "segments/" + hash + "/"
	if generation > 0 {
		folder += strconv.Itoa(generation) + "/"
	}
	if n < 0 {
		return folder + "init.mp4"
	}
	return folder + strconv.Itoa(n) + ".mp4"
}

// currentGeneration is the SQL of a spec's generation, the spec's hash being the parameter named.
func currentGeneration(hash string) string {
	return "COALESCE((SELECT generation FROM spec_generations WHERE spec_hash = " + hash + "), 0)"
}

// WatchFirst records that the viewer asked for something on the spec, returning
// ErrStopped if the viewer was stopped, so a request still in flight when
// playback ended can't start work again. segment is the one asked for, or
// negative for a request that names none (a playlist, the init segment, or a
// wait that goes on); the worker bounds a job by the segment each viewer asked
// for last, so it rides on the write that was made anyway.
// It also says whether the viewer's first request for the spec is this one, so that
// something is counted once for a stream and not once for each of its requests. It gives the spec's
// generation, the one whose pieces the request reads, under the spec's lock: shared with other viewers and
// taken whole by a removal, so a removal that moves the spec on either sees this request and leaves the spec,
// or has moved it and this request reads the new generation.
func (j *Jobs) WatchFirst(ctx context.Context, v Viewer, hash string, segment int) (first bool, generation int, err error) {
	stopped := false
	err = db.Retry(ctx, j.Pool, func() error {
		return pgx.BeginFunc(ctx, j.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))", hash); err != nil {
				return err
			}
			// xmax is 0 in the row an insert wrote, and a conflict's update sets it.
			var watchedJob int64
			err := tx.QueryRow(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, item_id, segment)
				VALUES ($1, $2, $3::uuid, $4, $5, $6)
				ON CONFLICT (play_session_id, spec_hash) DO UPDATE SET last_seen_at = now(),
					segment = CASE WHEN EXCLUDED.segment >= 0 THEN EXCLUDED.segment ELSE transcode_viewers.segment END
					WHERE NOT transcode_viewers.stopped AND transcode_viewers.user_id = EXCLUDED.user_id
				RETURNING xmax = 0, job_id, `+currentGeneration("$2"), v.PlaySessionID, hash, v.UserID, v.DeviceID, v.Item, segment).Scan(&first, &watchedJob, &generation)
			stopped = errors.Is(err, pgx.ErrNoRows)
			if stopped {
				return nil
			}
			if err != nil {
				return err
			}
			// Keep a still-live reserved Play alive while the viewer is actively
			// requesting or retrying segments (e.g., during a transient store failure).
			// Never revive a reservation that already lapsed past ReserveTimeout.
			_, err = tx.Exec(ctx, `UPDATE transcode_jobs SET created_at = now()
				WHERE spec_hash = $1 AND state = 'queued' AND reserved
					AND created_at > now() - make_interval(secs => $4)
					AND (owner = $2 OR ($3 > 0 AND id = $3))`,
				hash, v.PlaySessionID, watchedJob, orDefault(j.ReserveTimeout, reserveTimeout).Seconds())
			return err
		})
	})
	if err == nil && stopped {
		return false, 0, refusedAsStopped(ctx)
	}
	return first, generation, err
}

// TouchReservation refreshes the reservation timestamp for a live playback that
// is still reporting before its first media request arrives. When no live
// reserved job exists for the playback it writes nothing and never revives a
// reservation that already lapsed past ReserveTimeout.
func (j *Jobs) TouchReservation(ctx context.Context, playSessionID string) error {
	if playSessionID == "" {
		return nil
	}
	tag, err := j.Pool.Exec(ctx, `UPDATE transcode_jobs j SET created_at = now()
		WHERE j.state = 'queued' AND j.reserved
			AND j.created_at > now() - make_interval(secs => $2)
			AND (j.owner = $1 OR EXISTS (
				SELECT 1 FROM transcode_viewers v
				WHERE v.play_session_id = $1 AND v.spec_hash = j.spec_hash AND NOT v.stopped AND v.job_id = j.id
			))`, playSessionID, orDefault(j.ReserveTimeout, reserveTimeout).Seconds())
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = j.Pool.Exec(ctx, `UPDATE transcode_viewers SET last_seen_at = now()
		WHERE play_session_id = $1 AND NOT stopped`, playSessionID)
	return err
}

// defaultIdle is how long a spec may go without a request before its jobs stop.
const defaultIdle = 60 * time.Second

// failureMemory is how long a failed transcode keeps PlaybackInfo from
// offering the same one again.
const failureMemory = 30 * time.Second

// workerFaultMemory is how long a job failed by its worker's own fault counts
// against the playback it was made for, and no one else: a playback ends once
// maxRestarts+1 of its jobs have failed so within it. A job that runs for a
// quarter of it before it fails has moved its viewer on by as much.
const workerFaultMemory = 5 * time.Minute

// Replacement describes a live conversion on the same viewer's device that
// this reservation replaces. PlaySessionID and SpecHash exclude the replaced
// playback's own unshared jobs from counting as busy; Admitted (non-nil only
// when the new conversion is no heavier than the replaced one) carries the
// unchanged-worker capacity baseline that admitted the replaced playback.
type Replacement struct {
	PlaySessionID string
	SpecHash      string
	Admitted      *AdmittedBasis
}

// Reservation describes a playback asking Making to admit and transactionally
// reserve capacity for its conversion before Play answers.
type Reservation struct {
	Spec playback.Spec
	// Start is the segment where playback starts (< 0 matches any live job).
	Start int
	// Segments is the total number of segments in the stream's layout (0 when unknown).
	Segments int
	Viewer   Viewer
	// UserID and DeviceID name whose own jobs do not count as busy (empty
	// DeviceID when each playback counts on its own).
	UserID, DeviceID string
	// Replacement names a live playback of the same title on the same viewer's
	// device that this Play replaces, if any.
	Replacement *Replacement
	// GraceUntil is the absolute end of the lockless-worker grace shared by one
	// Play decision. Zero starts a fresh grace of AdmissionGrace.
	GraceUntil time.Time
}

// priceCapJob builds the ledger representation of spec at segment start, or
// returns the JobNotPriced refusal preserving cost, memory, and scratch.
func priceCapJob(spec playback.Spec, start int) (capJob, Admission) {
	job, err := capOf(spec)
	job.Start = start
	if err != nil {
		return job, Admission{
			Reason:  playback.JobNotPriced,
			Text:    "the job cannot be priced: " + err.Error(),
			Cost:    job.Cost,
			Memory:  job.Memory,
			Scratch: job.Scratch,
		}
	}
	return job, Admission{Cost: job.Cost, Memory: job.Memory, Scratch: job.Scratch}
}

// judgeVerdict translates judgeInTx's raw counts and capacity judgement into
// one Admission verdict, keeping job's cost/memory/scratch when no worker of
// version was judged.
func judgeVerdict(job capJob, judged Admission, workers, versionWorkers, version int, failure *string) Admission {
	switch {
	case failure != nil:
		return Admission{
			Reason:  playback.RememberedFailure,
			Text:    "the last attempt failed: " + *failure,
			Cost:    job.Cost,
			Memory:  job.Memory,
			Scratch: job.Scratch,
		}
	case workers == 0:
		return Admission{
			Reason:  playback.NoWorkerRunning,
			Text:    "no transcode worker is running",
			Cost:    job.Cost,
			Memory:  job.Memory,
			Scratch: job.Scratch,
		}
	case versionWorkers == 0:
		return Admission{
			Reason:  playback.NoWorkerOfThisOutputVersion,
			Text:    fmt.Sprintf("no transcode worker of output version %d is running", version),
			Cost:    job.Cost,
			Memory:  job.Memory,
			Scratch: job.Scratch,
		}
	default:
		return judged
	}
}

// waitsForLockless says whether a refusal should wait for a worker whose row
// exists but whose liveness lock is momentarily absent. Remembered failures and
// output-version mismatches are not changed by waiting on another worker's lock.
func waitsForLockless(reason string) bool {
	return reason != "" && reason != playback.RememberedFailure && reason != playback.NoWorkerOfThisOutputVersion
}

// finalizeAdmission checks store agreement and joining capacity for a
// judgeInTx verdict inside the same transaction snapshot.
func (j *Jobs) finalizeAdmission(ctx context.Context, tx pgx.Tx, hash string, version int, queue time.Duration, job capJob, verdict Admission) (Admission, error) {
	if text, err := storeMismatch(ctx, tx); err != nil || text != "" {
		return Admission{
			Reason:  playback.TranscodeStoreMismatch,
			Text:    text,
			Cost:    job.Cost,
			Memory:  job.Memory,
			Scratch: job.Scratch,
		}, err
	}
	if verdict.Reason != "" && verdict.Reason != playback.RememberedFailure {
		joiningNow, err := joining(ctx, tx, hash, version, queue, false)
		if err != nil {
			return Admission{Cost: job.Cost, Memory: job.Memory, Scratch: job.Scratch}, err
		}
		verdict.Joining = joiningNow
	}
	return verdict, nil
}

// ensureVerdictError maps an admission verdict to the error place
// returns when refusing to insert a job. While a lockless worker may still
// retake its lock, only remembered failures and a slow store refuse.
func ensureVerdictError(verdict Admission, lockless int) error {
	switch verdict.Reason {
	case "":
		return nil
	case playback.RememberedFailure, playback.StoreCannotKeepUp:
		return FailedError{verdict.Text}
	case playback.NoWorkerRunning:
		if lockless == 0 {
			return ErrNoWorker
		}
	case playback.NoWorkerOfThisOutputVersion:
		if lockless == 0 {
			return ErrOtherVersion
		}
	default:
		if lockless == 0 {
			return ErrBusy
		}
	}
	return nil
}

// judgeInTx evaluates cluster workers, remembered failures, and capacity for
// job of output version version within an open transaction and returns the
// translated Admission verdict. rehearseRestart applies the restart GPU price
// to tone-map rehearsal checks (true for Play, looks, and expired-reservation
// re-admission; false for early starts).
func (j *Jobs) judgeInTx(ctx context.Context, tx pgx.Tx, hash string, version int, queue, reserve time.Duration, userID, deviceID string, job capJob, replace *Replacement, rehearseRestart bool, extra ...capJob) (verdict Admission, nodes []capNode, usedBasis bool, lockless int, err error) {
	if version == 0 {
		version = playback.OutputVersion
	}
	// Only the cores of this output version count: a worker of another version
	// may not take the job. With no worker of the version at all the job is
	// refused: it would wait queueTimeout and fail.
	var workers, versionWorkers int
	var failure *string
	err = tx.QueryRow(ctx, `WITH counted AS (
			SELECT id, output_version FROM transcode_nodes WHERE seen_at > now() - make_interval(secs => $2)
				AND (slots > 0 OR cores > 0) AND NOT draining AND (NOT locked OR `+lockHeld("id")+`))
		SELECT
			(SELECT count(*) FROM counted),
			(SELECT count(*) FROM counted WHERE output_version = $4),
			-- Only a failure that is nobody's is remembered here: a worker's own fault never refuses a play, and a
			-- film's is counted against the film (copy_failures).
			(SELECT error FROM transcode_jobs WHERE spec_hash = $1 AND state = 'failed' AND NOT helper AND fault IS NULL
				AND (NOT again OR (SELECT count(*) FROM transcode_jobs fresh WHERE fresh.spec_hash = transcode_jobs.spec_hash
					AND fresh.state = 'failed' AND NOT fresh.helper AND fresh.again AND fresh.fault IS NULL
					AND fresh.ended_at > now() - make_interval(secs => $3)) >= $5)
				AND ended_at > now() - make_interval(secs => $3) ORDER BY id DESC LIMIT 1),
			(SELECT count(*) FROM transcode_nodes WHERE (slots > 0 OR cores > 0) AND NOT draining AND seen_at > now() - make_interval(secs => $2)
				AND locked AND NOT `+lockHeld("transcode_nodes.id")+`)`,
		hash, liveTiming("counted").Seconds(), failureMemory.Seconds(), version, maxRestarts+1).Scan(&workers, &versionWorkers, &failure, &lockless)
	if err != nil {
		return verdict, nil, false, 0, err
	}
	var judged Admission
	if versionWorkers > 0 {
		q := capQuery{Filter: "NOT locked OR " + lockHeld("id"), Queue: queue, Reserve: reserve, OutputVersion: version, UserID: userID, DeviceID: deviceID}
		var basis *AdmittedBasis
		if replace != nil {
			q.ReplaceSession, q.ReplaceSpec, basis = replace.PlaySessionID, replace.SpecHash, replace.Admitted
		}
		var jobs []capJob
		nodes, jobs, err = readCapacity(ctx, tx, q)
		if err != nil {
			return verdict, nil, false, 0, err
		}
		if len(extra) > 0 {
			jobs = append(jobs, extra...)
		}
		if job.HWEncode != "" {
			if rec, recErr := readSlow(ctx, tx, hash, j.storeFailing(), j.gpuSlowCooldown()); recErr == nil && rec.cause == "machine" && rec.machineActive && len(rec.workers) > 0 {
				job.SlowWorkers = rec.workers
			}
		}
		judged, usedBasis = judgeReplacementAt(nodes, jobs, job, basis, rehearseRestart)
		judged = j.applySlow(ctx, tx, hash, judged, job.HWEncode != "")
	}
	verdict = judgeVerdict(job, judged, workers, versionWorkers, version, failure)
	// A remembered failure answers instead of the slow records, which still forbid the same work in one stream.
	verdict.SlowPair, verdict.SlowStore = judged.SlowPair, judged.Reason == playback.StoreCannotKeepUp
	return verdict, nodes, usedBasis, lockless, nil
}

// recordViewer inserts or refreshes a viewer's row for a reserved or joined job
// inside the admission transaction so Stop cancels the job if the playback ends
// before its first media request, and keeps a shared job alive for other joiners.
func recordViewer(ctx context.Context, tx pgx.Tx, v Viewer, hash string, jobID int64, segment int) error {
	if v.PlaySessionID == "" || v.UserID == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, item_id, job_id, segment)
		VALUES ($1, $2, $3::uuid, $4, $5, $6, $7)
		ON CONFLICT (play_session_id, spec_hash) DO UPDATE SET last_seen_at = now(), job_id = EXCLUDED.job_id,
			segment = CASE WHEN EXCLUDED.segment >= 0 THEN EXCLUDED.segment ELSE transcode_viewers.segment END
		WHERE NOT transcode_viewers.stopped AND transcode_viewers.user_id = EXCLUDED.user_id`,
		v.PlaySessionID, hash, v.UserID, v.DeviceID, v.Item, jobID, segment)
	return err
}

// Reserve holds the cluster placement lock and, on admission, inserts a
// reserved transcode_jobs row (or joins an existing live job) in the same
// transaction as onAdmit. Concurrent Plays serialize on the placement lock so
// the second sees the first's reserved row and is refused before it answers.
// A reserved row is promoted in place when the playback's first media request
// arrives, kept alive by WatchFirst and live Reports, cancelled on End, or
// expired after ReserveTimeout if abandoned.
func (j *Jobs) Reserve(ctx context.Context, req Reservation, onAdmit func(tx pgx.Tx, admission Admission) error) (admission Admission, err error) {
	admissions, err := j.ReserveBatch(ctx, []Reservation{req}, func(tx pgx.Tx, all []Admission) error {
		if onAdmit == nil {
			return nil
		}
		return onAdmit(tx, all[0])
	})
	if err != nil {
		return Admission{}, err
	}
	return admissions[0], nil
}

// ReserveBatch atomically admits and reserves every spec in reqs (for example
// a separate video stream and its selected audio stream) under one placement
// lock and one transaction alongside onAdmit. Subsequent specs see the room
// already claimed by earlier specs in the same batch, and any refusal or
// onAdmit error rolls back the entire batch leaving zero orphaned reservations.
// When a spec is refused, the returned slice has that refusal at its index.
func (j *Jobs) ReserveBatch(ctx context.Context, reqs []Reservation, onAdmit func(tx pgx.Tx, admissions []Admission) error) ([]Admission, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	type preparedReq struct {
		req  Reservation
		hash string
		job  capJob
		raw  []byte
	}
	prepared := make([]preparedReq, len(reqs))
	admissions := make([]Admission, len(reqs))
	hashes := make([]string, 0, len(reqs))
	for i, req := range reqs {
		hash := req.Spec.Hash()
		job, adm := priceCapJob(req.Spec, req.Start)
		admissions[i] = adm
		if adm.Reason != "" {
			return admissions, nil
		}
		raw, err := json.Marshal(req.Spec)
		if err != nil {
			return nil, err
		}
		prepared[i] = preparedReq{req: req, hash: hash, job: job, raw: raw}
		if !slices.Contains(hashes, hash) {
			hashes = append(hashes, hash)
		}
	}
	slices.Sort(hashes)
	if err := expireStale(ctx, j.Pool, queue, reserve); err != nil {
		return nil, err
	}
	var deadline time.Time
	for _, req := range reqs {
		if !req.GraceUntil.IsZero() && (deadline.IsZero() || req.GraceUntil.Before(deadline)) {
			deadline = req.GraceUntil
		}
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(liveTiming("grace"))
	}
	for {
		tx, err := j.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			return nil, err
		}
		// Acquire the helpers lock then every unique spec hash lock in sorted
		// order so concurrent batches and helpers cannot deadlock or double-spend.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0))"); err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return nil, err
		}
		for _, hash := range hashes {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return nil, err
			}
		}
		alreadyReplacedCache := map[string]bool{}
		batchAdmissions := make([]Admission, len(prepared))
		type usedLog struct {
			hash, playback, replaces string
			judged                   Admission
		}
		var logged []usedLog
		retryLockless := false
		picture := false // This Play has a picture job, which its sound goes beside.
		for i, item := range prepared {
			req, hash, job := item.req, item.hash, item.job
			job.BesidePicture = job.Audio && picture
			var adm Admission
			liveID, liveStart, liveAdmitted, liveHelper, live, err := liveJobAtInfo(ctx, tx, hash, playback.OutputVersion, req.Start, queue, reserve)
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return nil, err
			}
			if live {
				delivery := DeliveryInProgress
				if req.Segments > 0 {
					if end, made, err := madeRun(ctx, tx, hash, max(req.Start, 0)); err != nil {
						tx.Rollback(ctx) //nolint:errcheck
						return nil, err
					} else if made && end >= req.Segments {
						delivery = DeliveryMade
					}
				}
				// Joining an unfetched reserved job refreshes its reservation window
				// so the joining viewer gets the full reserveTimeout before its first
				// media request arrives.
				if _, err := tx.Exec(ctx, `UPDATE transcode_jobs SET created_at = now() WHERE id = $1 AND state = 'queued' AND reserved`, liveID); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				nodes, err := readNodes(ctx, tx, capQuery{Filter: "NOT locked OR " + lockHeld("id"), OutputVersion: playback.OutputVersion})
				if err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				joined := job
				joined.Start = liveStart
				joined.Admitted = liveAdmitted
				adm.Admitted = effectiveAdmittedBasis(nodes, joined)
				adm.Delivery = delivery
				adm.JobID = liveID
				if err := recordViewer(ctx, tx, req.Viewer, hash, liveID, req.Start); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				batchAdmissions[i] = adm
				picture = picture || !job.Audio && !liveHelper
				continue
			}
			effectiveReplace := req.Replacement
			if effectiveReplace != nil && effectiveReplace.PlaySessionID != "" {
				// A replaced playback's room may be consumed at most once while an
				// earlier committed replacement of it is still live.
				alreadyReplaced, checked := alreadyReplacedCache[effectiveReplace.PlaySessionID]
				if !checked {
					if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs
						WHERE replaces = $1
							AND `+liveJobSQL("", "$2", "$3")+`)`,
						effectiveReplace.PlaySessionID, queue.Seconds(), reserve.Seconds()).Scan(&alreadyReplaced); err != nil {
						tx.Rollback(ctx) //nolint:errcheck
						return nil, err
					}
					alreadyReplacedCache[effectiveReplace.PlaySessionID] = alreadyReplaced
				}
				if alreadyReplaced {
					effectiveReplace = nil
				}
			}
			if effectiveReplace != nil && effectiveReplace.SpecHash != "" && effectiveReplace.PlaySessionID != "" {
				// When another live viewer is watching the replaced spec, ending this
				// playback releases zero capacity, so judge it as a fresh Play.
				var sharedWithOther bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_viewers
					WHERE spec_hash = $1 AND NOT stopped
						AND last_seen_at > now() - make_interval(secs => $2)
						AND play_session_id <> $3)`,
					effectiveReplace.SpecHash, defaultIdle.Seconds(), effectiveReplace.PlaySessionID).Scan(&sharedWithOther); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				if sharedWithOther {
					effectiveReplace = nil
				}
			}
			judged, nodes, usedBasis, lockless, err := j.judgeInTx(ctx, tx, hash, playback.OutputVersion, queue, reserve, req.UserID, req.DeviceID, job, effectiveReplace, true)
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return nil, err
			}
			if waitsForLockless(judged.Reason) && lockless > 0 && time.Now().Before(deadline) {
				retryLockless = true
				break
			}
			judged, err = j.finalizeAdmission(ctx, tx, hash, playback.OutputVersion, queue, job, judged)
			if err != nil || judged.Reason != "" {
				tx.Rollback(ctx) //nolint:errcheck
				batchAdmissions[i] = judged
				return batchAdmissions, err
			}
			admittedJob := job
			replacesSession := ""
			if effectiveReplace != nil {
				replacesSession = effectiveReplace.PlaySessionID
			}
			if usedBasis && effectiveReplace != nil {
				admittedJob.Admitted = effectiveReplace.Admitted
			}
			judged.Admitted = effectiveAdmittedBasis(nodes, admittedJob)
			var rowAdmitted *string
			if usedBasis {
				if rowAdmitted, err = marshalAdmittedBasis(judged.Admitted); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
			}
			alreadyMade := false
			if req.Segments > 0 {
				end, made, err := madeRun(ctx, tx, hash, max(req.Start, 0))
				if err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				alreadyMade = made && end >= req.Segments
			}
			if alreadyMade {
				judged.Delivery = DeliveryMade
			} else {
				startSeg := max(req.Start, 0)
				var jobID int64
				err = tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, generation, reserved, admitted, replaces, kind)
					VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, `+currentGeneration("$1")+`, true, $9::jsonb, $10, $11) RETURNING id`,
					hash, item.raw, req.Viewer.PlaySessionID, startSeg, playback.OutputVersion, req.Spec.Cost(), job.Memory, job.Scratch, rowAdmitted, replacesSession, jobKindOf(req.Spec)).Scan(&jobID)
				if err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				if err := recordViewer(ctx, tx, req.Viewer, hash, jobID, -1); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return nil, err
				}
				judged.Delivery = DeliveryNew
				judged.JobID = jobID
				picture = picture || !job.Audio
			}
			if usedBasis && effectiveReplace != nil {
				logged = append(logged, usedLog{hash: hash, playback: req.Viewer.PlaySessionID, replaces: replacesSession, judged: judged})
			}
			batchAdmissions[i] = judged
		}
		if retryLockless {
			tx.Rollback(ctx) //nolint:errcheck
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("%w: %w", ErrLockWaitExpired, ctx.Err())
			case <-time.After(liveTiming("refusalPoll")):
			}
			continue
		}
		if onAdmit != nil {
			if err := onAdmit(tx, batchAdmissions); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		for _, entry := range logged {
			j.log().Info("a replacement conversion was admitted on its unchanged-worker baseline",
				"spec", entry.hash, "playback", entry.playback, "replaces", entry.replaces,
				"how", entry.judged.How, "cost", entry.judged.Cost, "learned", entry.judged.Machines, "applied", entry.judged.Capacities)
		}
		return batchAdmissions, nil
	}
}

// AdmissionGrace is how long one admission look waits for a worker's liveness
// lock to be retaken. A Play decision shares one deadline of this length, so
// only its first look can wait at all.
func AdmissionGrace() time.Duration { return liveTiming("grace") }

// LookAt reports Reserve's admission verdict at this moment without locking,
// writing, expiring stale jobs, or waiting for workers whose lock is absent.
// Only workers forget dead workers (lookForTheDead): a replica holds no
// liveness lock, so it counts a worker only while its lock is held.
func (j *Jobs) LookAt(ctx context.Context, spec playback.Spec, start int, userID, deviceID string) (admission Admission, err error) {
	all, err := j.LookAtBatch(ctx, []Reservation{{Spec: spec, Start: start, UserID: userID, DeviceID: deviceID}})
	if err != nil {
		return Admission{}, err
	}
	return all[0], nil
}

// LookAtBatch reports ReserveBatch's admission verdict across reqs in one
// read-only snapshot without locking, writing, expiring stale jobs, or waiting.
func (j *Jobs) LookAtBatch(ctx context.Context, reqs []Reservation) ([]Admission, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	admissions := make([]Admission, len(reqs))
	jobs := make([]capJob, len(reqs))
	hashes := make([]string, len(reqs))
	for i, req := range reqs {
		hashes[i] = req.Spec.Hash()
		job, adm := priceCapJob(req.Spec, req.Start)
		admissions[i] = adm
		jobs[i] = job
		if adm.Reason != "" {
			return admissions, nil
		}
	}
	// One snapshot for the live-job check, worker count, capacity, store
	// agreement, and joining check.
	tx, err := j.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // Nothing was written.
	var placed []capJob
	picture := false // As in ReserveBatch.
	for i, req := range reqs {
		jobs[i].BesidePicture = jobs[i].Audio && picture
		if _, _, _, liveHelper, live, err := liveJobAtInfo(ctx, tx, hashes[i], playback.OutputVersion, req.Start, queue, reserve); err != nil {
			return nil, err
		} else if live {
			picture = picture || !jobs[i].Audio && !liveHelper
			continue
		}
		verdict, _, _, _, err := j.judgeInTx(ctx, tx, hashes[i], playback.OutputVersion, queue, reserve, req.UserID, req.DeviceID, jobs[i], nil, true, placed...)
		if err != nil {
			return nil, err
		}
		verdict, err = j.finalizeAdmission(ctx, tx, hashes[i], playback.OutputVersion, queue, jobs[i], verdict)
		if err != nil {
			return nil, err
		}
		admissions[i] = verdict
		if verdict.Reason != "" {
			return admissions, nil
		}
		picture = picture || !jobs[i].Audio
		placedJob := jobs[i]
		placedJob.Reserved = true
		if verdict.How == AdmittedShared && len(verdict.Workers) >= 2 {
			share, helper := sharedPair(placedJob)
			share.Worker = verdict.Workers[0]
			helper.Worker = verdict.Workers[1]
			placed = append(placed, share, helper)
		} else if len(verdict.Workers) >= 1 {
			placedJob.Worker = verdict.Workers[0]
			placed = append(placed, placedJob)
		}
	}
	return admissions, nil
}

// Stop ends a user's viewing: every spec of the play session, or, when the
// client sent no session, of the device (and the item, if given). It is
// idempotent, as clients send it twice. A job nobody is left watching is
// cancelled now, so its cores are free and it stops at the next heartbeat. A
// viewer watches the job it last waited on, or any of the spec's if it has
// only read segments (job_id 0); a helper is watched by every viewer of the spec.
func (j *Jobs) Stop(ctx context.Context, userID, playSessionID, deviceID, item string) error {
	return stopViewer(ctx, j.Pool, userID, playSessionID, deviceID, item)
}

// StopTx is Stop inside the caller's transaction.
func (j *Jobs) StopTx(ctx context.Context, tx pgx.Tx, userID, playSessionID, deviceID, item string) error {
	return stopViewer(ctx, tx, userID, playSessionID, deviceID, item)
}

// StopSpecTx marks only playSessionID's viewing of specHash stopped inside tx
// and cancels queued or running non-prepare jobs for that spec if no other
// viewer watches them.
func (j *Jobs) StopSpecTx(ctx context.Context, tx pgx.Tx, playSessionID, specHash string) error {
	if playSessionID == "" || specHash == "" {
		return nil
	}
	playSessionID = strings.ToLower(playSessionID)
	if _, err := tx.Exec(ctx, `UPDATE transcode_viewers SET stopped = true
		WHERE play_session_id = $1 AND spec_hash = $2 AND NOT stopped`, playSessionID, specHash); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE transcode_jobs j SET state = 'cancelled', ended_at = now()
		WHERE state IN ('queued', 'running') AND NOT j.prepare AND j.spec_hash = $1
			AND NOT EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = j.spec_hash AND NOT v.stopped
				AND (j.helper OR v.job_id IN (j.id, 0)))`, specHash)
	return err
}

// RetireSpecTx marks playSessionID's viewing of specHash stopped inside tx—
// inserting a stopped row if it was never watched so an in-flight request
// cannot start work for a retired stream—and cancels queued or running
// non-prepare jobs for that spec if no other viewer watches them.
func (j *Jobs) RetireSpecTx(ctx context.Context, tx pgx.Tx, playSessionID, userID, itemID, specHash string) error {
	if playSessionID == "" || specHash == "" {
		return nil
	}
	if userID == "" {
		return j.StopSpecTx(ctx, tx, playSessionID, specHash)
	}
	playSessionID = strings.ToLower(playSessionID)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))", specHash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, item_id, stopped)
		VALUES ($1, $2, $3::uuid, $1, $4, true)
		ON CONFLICT (play_session_id, spec_hash) DO UPDATE SET stopped = true
		WHERE NOT transcode_viewers.stopped`, playSessionID, specHash, userID, itemID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE transcode_jobs j SET state = 'cancelled', ended_at = now()
		WHERE state IN ('queued', 'running') AND NOT j.prepare AND j.spec_hash = $1
			AND NOT EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = j.spec_hash AND NOT v.stopped
				AND (j.helper OR v.job_id IN (j.id, 0)))`, specHash)
	return err
}

// AudioBoundFull reports whether live workers of outputVersion are saturated at
// audioBound by running audio jobs and unreserved queued audio jobs within the
// queue timeout (excluding specHash), and specHash has no live running job of
// its own.
func (j *Jobs) AudioBoundFull(ctx context.Context, specHash string, outputVersion int) (bool, error) {
	if specHash == "" {
		return false, nil
	}
	if outputVersion == 0 {
		outputVersion = playback.OutputVersion
	}
	queue := orDefault(j.QueueTimeout, queueTimeout)
	var full bool
	err := j.Pool.QueryRow(ctx, `
		WITH live_workers AS (
			SELECT id FROM transcode_nodes
			WHERE output_version = $2
				AND seen_at > now() - make_interval(secs => $3)
				AND (slots > 0 OR cores > 0)
				AND NOT draining
				AND (NOT locked OR `+lockHeld("id")+`)
		),
		live_count AS (
			SELECT count(*) AS workers FROM live_workers
		),
		audio_load AS (
			SELECT count(*) AS jobs FROM transcode_jobs
			WHERE kind = 'audio' AND spec_hash <> $1
				AND ((state = 'running' AND lease_expires_at > now() AND worker IN (SELECT id FROM live_workers))
					OR (state = 'queued' AND NOT reserved AND created_at > now() - make_interval(secs => $5)))
		)
		SELECT (SELECT workers FROM live_count) > 0
			AND (SELECT jobs FROM audio_load) >= $4 * (SELECT workers FROM live_count)
			AND NOT EXISTS (
				SELECT 1 FROM transcode_jobs
				WHERE spec_hash = $1 AND state = 'running' AND lease_expires_at > now()
			)`,
		specHash, outputVersion, liveTiming("counted").Seconds(), audioBound, queue.Seconds()).Scan(&full)
	return full, err
}

// LeaveSpecTx deletes playSessionID's active (non-stopped) viewer row for
// specHash inside tx and cancels queued or running non-prepare jobs for that
// spec if no other viewer watches them. It reports whether a viewer row or job
// was changed. Unlike StopSpecTx, it leaves a previously stopped row untouched
// and allows a live playback to return to the same audio track later without
// answering playback-ended.
func (j *Jobs) LeaveSpecTx(ctx context.Context, tx pgx.Tx, playSessionID, specHash string) (bool, error) {
	if playSessionID == "" || specHash == "" {
		return false, nil
	}
	playSessionID = strings.ToLower(playSessionID)
	tag, err := tx.Exec(ctx, `DELETE FROM transcode_viewers
		WHERE play_session_id = $1 AND spec_hash = $2 AND NOT stopped`, playSessionID, specHash)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	jtag, err := tx.Exec(ctx, `UPDATE transcode_jobs j SET state = 'cancelled', ended_at = now()
		WHERE state IN ('queued', 'running') AND NOT j.prepare AND j.spec_hash = $1
			AND NOT EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = j.spec_hash AND NOT v.stopped
				AND (j.helper OR v.job_id IN (j.id, 0)))`, specHash)
	return tag.RowsAffected() > 0 || jtag.RowsAffected() > 0, err
}

type stopQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func stopViewer(ctx context.Context, q stopQuerier, userID, playSessionID, deviceID, item string) error {
	if playSessionID == "" && deviceID == "" {
		return nil
	}
	// transcode_viewers stores playback UUIDs as canonical lowercase text.
	playSessionID = strings.ToLower(playSessionID)
	rows, err := q.Query(ctx, `UPDATE transcode_viewers SET stopped = true WHERE user_id = $1::uuid
		AND (($2 <> '' AND play_session_id = $2) OR ($2 = '' AND device_id = $3 AND ($4 = '' OR lower(item_id) = lower($4))))
		RETURNING spec_hash`, userID, playSessionID, deviceID, item)
	if err != nil {
		return err
	}
	specs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	// Only the stopped viewers' specs: another spec's viewer may be between two jobs.
	_, err = q.Exec(ctx, `UPDATE transcode_jobs j SET state = 'cancelled', ended_at = now() WHERE state IN ('queued', 'running')
		AND NOT j.prepare
		AND spec_hash = ANY($1)
		AND NOT EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = j.spec_hash AND NOT v.stopped
			AND (j.helper OR v.job_id IN (j.id, 0)))`, specs)
	return err
}

// open is openSegment on the transcode store, a failure of which names the store.
func (j *Jobs) open(ctx context.Context, hash string, generation, n int) (*StoredSegment, error) {
	seg, err := openSegment(ctx, j.Segments, pieceKey(hash, generation, n))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		err = fromStore(j.SegmentsURI, err)
	}
	return seg, err
}

// Init returns the init segment of a spec at the generation WatchFirst gave, or store.ErrNotFound.
func (j *Jobs) Init(ctx context.Context, hash string, generation int) ([]byte, error) {
	body, _, err := j.Segments.Open(ctx, pieceKey(hash, generation, -1), 0, "")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		return nil, fromStore(j.SegmentsURI, err)
	}
	defer body.Close()
	init, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return nil, fromStore(j.SegmentsURI, err)
	}
	if len(init) == 0 {
		return nil, store.ErrNotFound
	}
	return init, nil
}

// Stored returns segment n of a spec (-1 is the init segment) if the store
// holds it at the generation WatchFirst gave, for the caller to send and close, and store.ErrNotFound if not.
// It starts and joins no job and asks Postgres nothing.
func (j *Jobs) Stored(ctx context.Context, hash string, generation, n int) (*StoredSegment, error) {
	return j.open(ctx, hash, generation, n)
}

// PlanSegment returns segment n of a spec (-1 is the init segment): from the
// store if it's there, else once the active job that will make it has, else
// after starting a job at n. It gives up with an error rather than hang.
// Any job's first segment brings the init segment with it, so a request for
// the init joins a live job, or starts one at startAt, where the viewer
// starts.
// The caller sends the segment and closes it; the wait is over when it is found.
// It is for a spec whose hash and output version were decided
// when its playback began, read at the generation the viewer's WatchFirst gave:
// a job it starts is of that output version, which only a worker making that
// output takes, whatever this build makes.
func (j *Jobs) PlanSegment(ctx context.Context, spec playback.Spec, hash string, generation, version int, viewer Viewer, n, startAt int) (*StoredSegment, error) {
	began := time.Now()
	var source string
	seg, err := j.segment(ctx, spec, hash, generation, version, viewer, n, startAt, &source)
	observeSegment(ctx, began, spec.Copy, source, err)
	return seg, err
}

// segment is PlanSegment. source says where the segment came from: the store, a job
// that was running, or a job this request started; the first of them to apply.
func (j *Jobs) segment(ctx context.Context, spec playback.Spec, hash string, generation, version int, viewer Viewer, n, startAt int, source *string) (*StoredSegment, error) {
	wake, unsubscribe := j.Hub.Subscribe(segmentHint(hash))
	defer unsubscribe()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(orDefault(j.WaitTimeout, waitTimeout))
	defer deadline.Stop()
	// The wait is for a worker and the store, not for Postgres: time it was
	// away is added to the deadline, as it is to the queue's age.
	awayAtStart, extended := db.Of(j.Pool).Total(), time.Duration(0)

	var job int64
	starts, unreadable := 0, 0
	madeRoom, settled := false, false
	var awayAtJob time.Duration // How long Postgres had been away when the job was found.
	watched := time.Now()
	// The store is looked at first, and again only when Postgres says the
	// segment is stored or the job that would make it has ended: a waiting
	// request asks the store nothing on each poll.
	look := true
	for {
		if look {
			seg, err := j.open(ctx, hash, generation, n)
			if err == nil {
				if *source == "" {
					*source = "store"
				}
				return seg, nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if spec.Prepared {
				if nextGen, reset := j.ConfirmAndResetLostPrepared(ctx, hash, generation, n); reset {
					generation = nextGen
				}
			}
			look = false
		}
		if job == 0 {
			// Once, before this request replaces the viewer's job: the viewer may be seeking on.
			if n >= 0 && !settled {
				settled = true
				waited, err := j.settle(ctx, hash, viewer, n)
				if err != nil {
					return nil, err
				}
				if waited {
					look = true // The segment may have been stored while it waited.
					continue
				}
			}
			var err error
			if _, generation, err = j.WatchFirst(ctx, viewer, hash, -1); err != nil {
				return nil, err
			}
			starts++
			start := n
			if n < 0 {
				start = startAt
			}
			var created, preempted bool
			err = db.Retry(ctx, j.Pool, func() (err error) {
				job, created, preempted, err = j.place(ctx, spec, hash, version, viewer.PlaySessionID, n, start, false, starts > maxRestarts+1)
				return
			})
			if errors.Is(err, ErrSuperseded) { // Told at once: holding it back is the caller's, on its client's own request.
				return nil, SupersededError{Hash: hash, Viewer: viewer, N: n}
			}
			if err != nil {
				return nil, err
			}
			awayAtJob = db.Of(j.Pool).Total()
			madeRoom = preempted
			if *source == "" {
				*source = "waited"
				if created {
					*source = "started"
				}
			}
		} else {
			var state jobState
			err := db.Retry(ctx, j.Pool, func() (err error) { state, err = j.state(ctx, job, hash, n); return })
			if err != nil {
				return nil, err
			}
			rawAge := state.Age
			outage := db.Of(j.Pool).Total() - awayAtJob
			// A job waited for a worker only while Postgres was there to take it.
			state.Age = rawAge - outage
			queue := orDefault(j.QueueTimeout, queueTimeout)
			outageDiscounted := outage > 0 && state.Age < queue
			if err := db.Retry(ctx, j.Pool, func() error { return j.queuedTooLong(ctx, job, version, state, outageDiscounted) }); err != nil {
				return nil, err
			}
			if state.State == "queued" && rawAge >= queue && outageDiscounted {
				// Postgres was briefly away past queueTimeout, so workers will not
				// claim this row; place a fresh one now that Postgres is back.
				job, look = 0, true
				continue
			}
			if !madeRoom && state.State == "queued" && state.Age > orDefault(j.QueueTimeout, queueTimeout)/2 {
				madeRoom = true
				if err := db.Retry(ctx, j.Pool, func() error { return j.makeRoom(ctx, job) }); err != nil {
					return nil, err
				}
			}
			switch {
			case state.State == "failed" && state.Helper:
				// A helper's failure is the film's own job's chunk to make, never
				// a playback's end: start or join a non-helper job at n.
				job, look = 0, true
				continue
			case state.State == "failed" && state.Again && starts <= maxRestarts:
				// Not the file's fault: a fresh job makes the segment. This request starts at most
				// maxRestarts of them, and ensure counts the spec's recent failures, so the bound also
				// holds when the client abandoned the request and asked again. Requests waiting on one
				// failed job join the same fresh one.
				j.log().Info("a conversion job failed for no fault of the film's; a fresh one makes the segment", "job", job, "restarts", starts)
				job, look = 0, true
				continue
			case state.State == "failed":
				return nil, FailedError{state.Error}
			case state.State == "done" && state.covers(n):
				// The worker says it stored this segment and we can't find it.
				// Look once more, in case it landed since we last looked.
				if seg, err := j.open(ctx, hash, generation, n); err == nil {
					return seg, nil
				}
				if unreadable++; unreadable >= 2 {
					reason := fmt.Sprintf("a worker stored segment %d but this replica cannot read it: transcodeStore must be the same on every role, and a directory shared by them", n)
					// The viewer is told why either way; a refused update is for the operator.
					if _, err := j.Pool.Exec(ctx, "UPDATE transcode_jobs SET state = 'failed', error = $2, ended_at = now() WHERE id = $1", job, reason); err != nil {
						j.log().Error("recording the end of a transcode job failed", "job", job, "error", err)
					}
					return nil, FailedError{reason}
				}
				job = 0
				look = true
				continue
			case state.State == "done" || state.State == "cancelled" || state.Dead:
				job, look = 0, true // Look in the store once more, then start again.
				continue
			case state.Stored:
				// Some job of the spec, this one or another viewer's or a
				// helper's, has recorded the segment. If it cannot be read yet,
				// the next poll looks again.
				if seg, err := j.open(ctx, hash, generation, n); err == nil {
					return seg, nil
				} else if !errors.Is(err, store.ErrNotFound) {
					return nil, err
				}
			}
		}
		// A viewer waiting on a slow start is still watching, and the job
		// must not be stopped for want of requests.
		if time.Since(watched) > time.Second {
			var err error
			if _, generation, err = j.WatchFirst(ctx, viewer, hash, -1); err != nil {
				return nil, err
			}
			watched = time.Now()
		}
		select {
		case <-wake:
		case <-ticker.C:
		case <-deadline.C:
			away := db.Of(j.Pool).Total() - awayAtStart
			if away <= extended {
				return nil, ErrTimeout
			}
			deadline.Reset(away - extended)
			extended = away
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// queuedTooLong cancels a queued job and says why once it has reached the queue
// timeout, or returns the same refusal when another expiry path (expireQueued
// or another waiter's queuedTooLong) already cancelled it with
// queueExpiredError; the player gives up on a request after 10 seconds, so it
// must hear before then regardless of which cancel path wins. Until then the
// job waits, worker or not, so a replacement for a restarting worker can take
// it. When outageDiscounted is true, a brief Postgres outage pushed raw age past
// the bound while the waiter's outage-discounted age is still under it, so an
// expired row is left for segment to replace with a fresh job rather than
// refusing. It returns nil if the job can wait, was claimed by a worker, or was
// cancelled for another reason (stop, seek, preemption).
func (j *Jobs) queuedTooLong(ctx context.Context, job int64, version int, state jobState, outageDiscounted bool) error {
	if state.State == "cancelled" && state.Error == queueExpiredError {
		if outageDiscounted {
			return nil
		}
		return j.noWorkerError(ctx, version)
	}
	if state.State != "queued" || state.Age < orDefault(j.QueueTimeout, queueTimeout) {
		return nil
	}
	// Cancelled, so a worker that turns up later starts nothing for a viewer who has been refused.
	tag, err := j.Pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'cancelled', error = $2, ended_at = now()
		WHERE id = $1 AND state = 'queued'`, job, queueExpiredError)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Another path moved the row out of queued between reading its state and
		// this update. Refuse only if it expired; let claims, stops and seeks
		// follow their own state.
		var curState, curErr string
		if err := j.Pool.QueryRow(ctx, `SELECT state, COALESCE(error, '') FROM transcode_jobs WHERE id = $1`, job).Scan(&curState, &curErr); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if curState != "cancelled" || curErr != queueExpiredError {
			return nil
		}
	}
	return j.noWorkerError(ctx, version)
}

func (j *Jobs) noWorkerError(ctx context.Context, version int) error {
	workers, versionWorkers, workerVersions, err := j.LiveWorkerVersions(ctx, j.Pool, version)
	if err != nil {
		return err
	}
	switch {
	case workers == 0:
		return ErrNoWorker
	case versionWorkers == 0:
		return OtherVersionError{JobVersion: version, WorkerVersions: workerVersions}
	}
	return ErrBusy
}

// makeRoom stops the helpers a queued viewer's job needs gone, as ensure does
// for a new one, once it has waited half the queue timeout and no worker took
// it. Room was counted for it when it was asked, but a worker that was killed
// is counted until it is forgotten, and a failover job would otherwise find the
// others full of helpers. Sooner, a slow claim would cost a helper.
func (j *Jobs) makeRoom(ctx context.Context, job int64) error {
	preempted := false
	err := pgx.BeginFunc(ctx, j.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0))"); err != nil {
			return err
		}
		var cost *float64
		var spec, admittedRaw []byte
		var queued, copied, whole bool
		var memory, scratch int64
		var hash string
		var version, jobStart int
		err := tx.QueryRow(ctx, `SELECT state = 'queued' AND NOT helper, cost::float8, spec, memory, scratch, admitted,
				COALESCE((spec->>'Copy')::boolean, false), COALESCE(spec->>'Recode', '') <> '', spec_hash, output_version, start_segment
			FROM transcode_jobs WHERE id = $1`, job).Scan(&queued, &cost, &spec, &memory, &scratch, &admittedRaw, &copied, &whole, &hash, &version, &jobStart)
		if err != nil || !queued {
			return err
		}
		c, err := costOf(cost, spec)
		if err != nil {
			return err
		}
		nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: orDefault(j.QueueTimeout, queueTimeout), Reserve: orDefault(j.ReserveTimeout, reserveTimeout), OutputVersion: version})
		if err != nil {
			return err
		}
		wanted := capJob{
			ID: job, Cost: c, Copy: copied, Whole: whole, Spec: hash, Start: jobStart, Memory: memory, Scratch: scratch,
			Admitted: unmarshalAdmittedBasis(admittedRaw),
		}
		wanted.applySpecJSON(spec)
		preempted, err = preemptHelpers(ctx, tx, nodes, jobs, wanted, true)
		return err
	})
	if preempted {
		Notify(ctx, j.Pool, preemptHint)
	}
	return err
}

// capOf is the spec as the ledger counts a job of it, or why its job cannot be priced.
func capOf(spec playback.Spec) (capJob, error) {
	memory, scratch, err := spec.Price()
	job := capJob{
		Cost:    spec.Cost(),
		Copy:    spec.Copy,
		Audio:   spec.AudioOnly,
		Whole:   spec.Recode != "" || spec.AudioOnly,
		Spec:    spec.Hash(),
		Kind:    jobKindOf(spec),
		Memory:  memory,
		Scratch: scratch,
	}
	job.applySpec(spec)
	return job, err
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

// ensureVersion returns the active job that will produce segment n, starting one at
// start if there is none. The advisory lock makes check-then-insert atomic per
// spec, so concurrent requests for one missing segment start one job. A
// request replaces the same viewer's previous job, whether it joins another
// viewer's job or starts its own; that one stops at its next heartbeat. Other
// viewers' jobs, and any a viewer has lately used, are left running.
// An early start, one no ask is waiting on (KeepAhead's),
// joins no job, replaces none of the viewer's and is queued only where the
// from-start rehearsal price admits it (rather than Play's restart rehearsal
// check): the job that makes the piece, the
// viewer's own or another's, is the one to leave running, and a job no worker
// can take is not worth queueing for nobody.
func (j *Jobs) ensureVersion(ctx context.Context, spec playback.Spec, hash string, version int, owner string, n, start int, early bool) (int64, bool, bool, error) {
	return j.place(ctx, spec, hash, version, owner, n, start, early, false)
}

// place is ensureVersion for a request whose restarts may be exhausted: one that has started every job it may is
// failed here, in the transaction that would join or start another, after the checks that come first. So a request
// the viewer has left behind is told so, as it would have been had it started fewer jobs, and a seek that ended its
// last job does not end the viewer's playback.
func (j *Jobs) place(ctx context.Context, spec playback.Spec, hash string, version int, owner string, n, start int, early, exhausted bool) (int64, bool, bool, error) {
	if version == 0 {
		version = playback.OutputVersion
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return 0, false, false, err
	}
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	if err := expireQueued(ctx, j.Pool, queue, reserve); err != nil {
		return 0, false, false, err
	}
	// Read before the lock, which every placement waits on: a store may be slow.
	held, err := j.heldBelow(ctx, hash, n)
	if err != nil {
		return 0, false, false, err
	}
	var id int64
	var failure, foundState string
	var foundReserved bool
	var foundStart, foundGeneration int
	var watched *int64 // The job the viewer's row named before this request.
	created, preempted := false, false
	loggedStart := start
	err = pgx.BeginFunc(ctx, j.Pool, func(tx pgx.Tx) error {
		// The helpers lock first, as insertHelper takes them, so that free cores
		// are not counted twice.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0)), pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
			return err
		}
		// Locks the viewer's row, so a Stop that lands now waits and then cancels
		// what this inserts.
		var stopped bool
		var userID, deviceID string
		asked := -1 // The viewer's last ask, which stays unknown without a row.
		err := tx.QueryRow(ctx, "SELECT stopped, user_id::text, device_id, job_id, segment FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2 FOR SHARE", owner, hash).Scan(&stopped, &userID, &deviceID, &watched, &asked)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if stopped {
			return refusedAsStopped(ctx)
		}
		// Whatever brought this request here, a wait, the end of its job or a slow store, the viewer may have asked
		// elsewhere since, and a request it has left behind must replace no job of the viewer's and join none. The
		// init segment and an early start are not asks for a place.
		if n >= 0 && !early && movedOn(asked, n) {
			return ErrSuperseded
		}
		if exhausted {
			return FailedError{"jobs kept ending without the segment"}
		}
		// The init segment (n < 0) comes with any job's first segment. Prefer a
		// viewer's own job over a helper when both cover n, while still joining a
		// running helper when seeking into its chunk.
		var foundAdmitted []byte
		var foundOwn bool
		err = tx.QueryRow(ctx, `SELECT id, state, reserved, start_segment, generation, admitted, owner = $3 FROM transcode_jobs WHERE spec_hash = $1
			AND output_version = $6
			AND NOT prepare
			AND `+liveJobSQL("", "$4", "$5")+`
			AND ($2 < 0 OR `+liveJobWindowSQL("", "$2")+` OR ($7 AND reserved AND state = 'queued' AND owner = $3))
			ORDER BY helper ASC, reserved ASC, owner = $3 DESC, id LIMIT 1`, hash, n, owner, queue.Seconds(), reserve.Seconds(), version, early && spec.AudioOnly).Scan(&id, &foundState, &foundReserved, &foundStart, &foundGeneration, &foundAdmitted, &foundOwn)
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Sound's early start promotes the viewer's own reservation, wherever it was made to start: its room is what Play
		// admitted, so nothing more is taken.
		soundReservation := early && spec.AudioOnly && found && foundState == "queued" && foundReserved && foundOwn
		if early && found && !soundReservation {
			// A job came to cover the piece after KeepAhead looked. The viewer's ask for the piece joins it; a start ahead that
			// joined it would stop the viewer's own job, which makes what the viewer waits on, and promote another play's
			// reservation.
			return errNothingToStart
		}
		// A reserved row is promotable only while still queued. If an older
		// worker during a mixed-version rollout already claimed it and left
		// reserved = true on a running row, clear the stale flag and join it
		// without logging a phantom queue or preempting helpers.
		promotable := found && foundState == "queued" && foundReserved
		if found && foundState == "running" && foundReserved {
			if _, err := tx.Exec(ctx, `UPDATE transcode_jobs SET reserved = false WHERE id = $1 AND reserved`, id); err != nil {
				return err
			}
			foundReserved = false
		}
		if found && !promotable && n < 0 {
			return namesJob(ctx, tx, owner, hash, id)
		}
		if !found {
			// A client that asks again after a failure, as a browser does when it
			// abandons a request, must not start the same broken job every time.
			// A failure that was not the file's becomes memory when the first and
			// maxRestarts fresh jobs have all failed within failureMemory, across
			// requests as well as within one. A helper's failure is not remembered:
			// the viewer's own job is tried, and fails too if the film is broken.
			// A worker's own fault is no memory of the spec's: only the viewer whose
			// jobs it ended that often within workerFaultMemory stops asking, so that
			// a fault that stays ends the playback and never holds it waiting, and
			// another play tries again. A copy's failure for its film's own reason is
			// counted against the film (copy_failures): the viewer it ended starts no
			// other job, and another play is another attempt.
			err := tx.QueryRow(ctx, `SELECT error FROM transcode_jobs WHERE spec_hash = $1 AND state = 'failed' AND NOT helper
				AND ((fault IS NULL AND ended_at > now() - make_interval(secs => $2) AND (NOT again OR (SELECT count(*) FROM transcode_jobs fresh WHERE fresh.spec_hash = transcode_jobs.spec_hash
						AND fresh.state = 'failed' AND NOT fresh.helper AND fresh.again AND fresh.fault IS NULL
						AND fresh.ended_at > now() - make_interval(secs => $2)) >= $3))
					OR (fault = 'film' AND owner = $4 AND ended_at > now() - make_interval(secs => $2))
					OR (fault = 'worker' AND owner = $4 AND (SELECT count(*) FROM transcode_jobs fresh WHERE fresh.spec_hash = transcode_jobs.spec_hash
						AND fresh.state = 'failed' AND NOT fresh.helper AND fresh.fault = 'worker' AND fresh.owner = $4
						AND fresh.ended_at > now() - make_interval(secs => $5)) >= $3))
				ORDER BY id DESC LIMIT 1`,
				hash, failureMemory.Seconds(), maxRestarts+1, owner, workerFaultMemory.Seconds()).Scan(&failure)
			if err == nil {
				return FailedError{"the last attempt failed: " + failure}
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if early {
			// The viewer's live job is making what the viewer waits on, which the cancel below would stop and the ask for it
			// would start again, stopping this start in its turn.
			var live bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND output_version = $5 AND owner = $2 AND id <> $6
				AND `+liveJobSQL("", "$3", "$4")+`)`,
				hash, owner, queue.Seconds(), reserve.Seconds(), version, id).Scan(&live); err != nil {
				return err
			}
			if live {
				return errNothingToStart
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE transcode_jobs j SET state = 'cancelled', ended_at = now() WHERE spec_hash = $1 AND id <> $3
			AND state IN ('queued', 'running') AND ((owner = $2 AND NOT EXISTS (SELECT 1 FROM transcode_viewers v
				WHERE v.job_id = j.id AND v.play_session_id <> $2 AND NOT v.stopped AND v.last_seen_at > now() - make_interval(secs => $4)))
				OR (state = 'running' AND lease_expires_at <= now()))`,
			hash, owner, id, defaultIdle.Seconds()); err != nil {
			return err
		}
		if found && !promotable {
			return namesJob(ctx, tx, owner, hash, id)
		}
		// A waiting viewer takes room from helpers if needed, never from another
		// viewer's own job.
		job, err := capOf(spec)
		if err != nil {
			return FailedError{"the job cannot be priced: " + err.Error()}
		}
		var carriedAdmitted *AdmittedBasis
		var carriedReplaces string
		if promotable {
			carriedAdmitted = unmarshalAdmittedBasis(foundAdmitted)
		} else {
			carriedAdmitted, carriedReplaces, err = ownerReplacement(ctx, tx, owner, hash)
			if err != nil {
				return err
			}
		}
		job.Admitted, job.Owner = carriedAdmitted, owner
		if !found {
			// Admit under the placement lock, instead of inserting a queued job no worker can claim, a playback whose Play
			// reservation expired before its first media request arrived, and an early start.
			admit := early
			if !admit && watched != nil && *watched != 0 {
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE id = $1 AND reserved AND state = 'cancelled')`, *watched).Scan(&admit); err != nil {
					return err
				}
			}
			if admit {
				job.Start = start
				var rep *Replacement
				if carriedAdmitted != nil {
					rep = &Replacement{Admitted: carriedAdmitted}
				}
				verdict, _, _, lockless, err := j.judgeInTx(ctx, tx, hash, version, queue, reserve, userID, deviceID, job, rep, !early)
				if err != nil {
					return err
				}
				if err := ensureVerdictError(verdict, lockless); err != nil {
					if errors.Is(err, ErrOtherVersion) {
						if _, _, workerVersions, qErr := j.LiveWorkerVersions(ctx, tx, version); qErr == nil {
							return OtherVersionError{JobVersion: version, WorkerVersions: workerVersions}
						}
					}
					return err
				}
			}
		}
		created = true
		nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: queue, Reserve: reserve, OutputVersion: version, UserID: userID, DeviceID: deviceID, Session: owner})
		if err != nil {
			return err
		}
		if promotable {
			job.ID = id
			job.Start = foundStart
			for job.Start < n && held[pieceKey(hash, foundGeneration, job.Start)] {
				job.Start++
			}
			if early {
				job.Start = n // The piece past the stored run, which KeepAhead found.
			}
			// Away from the film's start a job decoded on the GPU costs more than the room its reservation held, and another
			// play may have taken the rest. It moves only where it is held at that price beside everything else, reservations
			// included and the helpers preemptHelpers stops for it aside, judged as preemptHelpers judges: a worker in doubt
			// has none stopped. Otherwise it keeps its start and remakes the stored pieces.
			if foundStart == 0 && job.Start > 0 && slices.ContainsFunc(nodes, func(n capNode) bool { return n.canDecode(job.Decode) }) {
				l := newLedger(nodes, jobs, func(held capJob) bool { return !givesWay(held, job, false) })
				l.placeQueued(jobs, func(other capJob) bool { return !other.Helper && other.ID != id })
				l.cautious, l.rehearseRestart = true, true
				if len(l.placeQueuedJob(jobs, job)) == 0 {
					job.Start = 0
				}
			}
			loggedStart = job.Start
			// Promote the reserved job in place so admission and media startup
			// share the same row. Only the reserving playback may update the
			// output version; a joining viewer promotes it without stealing it.
			tag, err := tx.Exec(ctx, `UPDATE transcode_jobs SET reserved = false, created_at = now(),
				start_segment = $4, next_segment = $4,
				output_version = CASE WHEN owner = $2 THEN $3 ELSE output_version END
				WHERE id = $1 AND state = 'queued' AND reserved`, id, owner, version, job.Start)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				// Another transition (e.g., an older worker claiming the row)
				// already moved it out of queued+reserved; clear the stale flag
				// only if it is running (leaving a cancelled reservation marked
				// so the next loop re-admits) and join cleanly without phantom
				// queue logs or preemption.
				if err := tx.QueryRow(ctx, `UPDATE transcode_jobs
					SET reserved = CASE WHEN state = 'running' THEN false ELSE reserved END
					WHERE id = $1 RETURNING state`, id).Scan(&foundState); err != nil {
					return err
				}
				created = false
				return namesJob(ctx, tx, owner, hash, id)
			}
			if preempted, err = preemptHelpers(ctx, tx, nodes, jobs, job, false); err != nil {
				return err
			}
			return namesJob(ctx, tx, owner, hash, id)
		}
		job.Start = start
		if preempted, err = preemptHelpers(ctx, tx, nodes, jobs, job, false); err != nil {
			return err
		}
		rowAdmitted, err := marshalAdmittedBasis(carriedAdmitted)
		if err != nil {
			return err
		}
		// The spec's generation, which a removal moves on only under the lock this holds.
		err = tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, generation, admitted, replaces, kind)
			VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, `+currentGeneration("$1")+`, $9::jsonb, $10, $11) RETURNING id`, hash, raw, owner, start, version, spec.Cost(), job.Memory, job.Scratch, rowAdmitted, carriedReplaces, jobKindOf(spec)).Scan(&id)
		if err != nil {
			return err
		}
		return namesJob(ctx, tx, owner, hash, id)
	})
	if err != nil {
		return 0, false, false, err
	}
	if preempted {
		Notify(ctx, j.Pool, preemptHint)
	}
	attrs := []any{"job", id, "replica", j.Replica, "spec", hash, "item", spec.Item, "playback", owner, "output_version", version, "kind", jobKindOf(spec)}
	switch {
	case created:
		Notify(ctx, j.Pool, jobHint)
		j.log().Info("a conversion job was queued", append(attrs, "state", "queued", "start", loggedStart)...)
	case watched == nil || *watched != id:
		j.log().Info("a playback joined a conversion job", append(attrs, "state", jobStateWord(foundState))...)
	}
	return id, created, preempted, nil
}

// heldBelow is the keys of the pieces below n that the store holds, where a reservation that n would promote begins
// below n. Its job starts past them: one that started at a stored piece would remake it, stop at the next and leave the
// viewer waiting on a second job. A reservation is found only by an n within catchUpSegments of its start.
func (j *Jobs) heldBelow(ctx context.Context, hash string, n int) (map[string]bool, error) {
	var generation, from int
	err := j.Pool.QueryRow(ctx, `SELECT generation, start_segment FROM transcode_jobs WHERE spec_hash = $1
		AND state = 'queued' AND reserved AND start_segment < $2 AND $2 < start_segment + $3
		ORDER BY start_segment LIMIT 1`, hash, n, catchUpSegments).Scan(&generation, &from)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for m := from; m < n; m++ {
		seg, err := j.open(ctx, hash, generation, m)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seg.Close()
		held[pieceKey(hash, generation, m)] = true
	}
	return held, nil
}

// ownerReplacement returns the admitted baseline and replaced play session from
// the latest job row of (owner, hash), so seeks or failovers of a playback
// admitted as a replacement keep both intact.
func ownerReplacement(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, owner, hash string) (*AdmittedBasis, string, error) {
	if owner == "" || hash == "" {
		return nil, "", nil
	}
	var raw []byte
	var replaces string
	err := q.QueryRow(ctx, `SELECT admitted, replaces FROM transcode_jobs
		WHERE owner = $1 AND spec_hash = $2 AND (admitted IS NOT NULL OR replaces <> '')
		ORDER BY id DESC LIMIT 1`, owner, hash).Scan(&raw, &replaces)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return unmarshalAdmittedBasis(raw), replaces, nil
}

// namesJob makes the viewer's row name its job in the transaction that chose or
// inserted it, so a Stop never sees a new job that no viewer's row yet names.
func namesJob(ctx context.Context, tx pgx.Tx, owner, hash string, id int64) error {
	_, err := tx.Exec(ctx, "UPDATE transcode_viewers SET job_id = $3 WHERE play_session_id = $1 AND spec_hash = $2", owner, hash, id)
	return err
}

type jobState struct {
	State, Error string
	Start, Next  int
	Dead         bool // Running, but its lease ran out.
	Age          time.Duration
	Stored       bool // Some job of the spec has recorded segment n as stored.
	Again        bool // It failed for a cause that is not the file's.
	Helper       bool // It is a helper: its failure never ends a playback.
}

// covers reports whether the job went far enough to have stored segment n.
func (s jobState) covers(n int) bool {
	if n < 0 {
		return s.Next > s.Start
	}
	return s.Start <= n && n < s.Next
}

// state reads a job, and whether any job of the spec has recorded segment n as
// stored: the init segment comes with any job's first.
func (j *Jobs) state(ctx context.Context, id int64, hash string, n int) (jobState, error) {
	var s jobState
	var age float64
	err := j.Pool.QueryRow(ctx, `SELECT state, COALESCE(error, ''), state = 'running' AND lease_expires_at <= now(), again,
			extract(epoch FROM now() - created_at), start_segment, next_segment,
			EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $2
				AND CASE WHEN $3 < 0 THEN next_segment > start_segment ELSE start_segment <= $3 AND $3 < next_segment END),
			helper
		FROM transcode_jobs WHERE id = $1`, id, hash, n).
		Scan(&s.State, &s.Error, &s.Dead, &s.Again, &age, &s.Start, &s.Next, &s.Stored, &s.Helper)
	s.Age = time.Duration(age * float64(time.Second))
	return s, err
}
