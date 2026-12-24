package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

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
	// ErrLockWaitExpired: a worker's liveness lock was not retaken within the grace AdmitAt waits.
	ErrLockWaitExpired = errors.New("a worker's lock was not retaken within the wait")
	// ErrSuperseded: the viewer's last ask is for a segment this request's job would not reach, so no job was
	// started or joined for this request. It is not a cancellation: the client may still be waiting. A request is
	// answered with it at once, as a SupersededError, and its caller holds it back with HoldBack.
	ErrSuperseded = errors.New("the viewer asked for another segment")
)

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
	// unless a role or check sets another.
	StoreFailing time.Duration
	// SeekSettle is how long a request that would replace the viewer's own job waits for the viewer to stop
	// seeking: 350 ms when zero. NewTimer makes the timers of that wait and of the looks a request the viewer has left
	// behind takes while it is held back, time.NewTimer's channel and Stop when nil.
	SeekSettle time.Duration
	NewTimer   func(time.Duration) (<-chan time.Time, func() bool)

	Log *slog.Logger // Optional.

}

// queueTimeout is the default for a job's wait in the queue, which workers
// and replicas must agree on: older jobs are not started and do not count as
// live.
const queueTimeout = 6 * time.Second

// queueExpiredError is written when a queued unreserved job passes queueTimeout,
// by expireQueued (sweep, Reserve, AdmitAt, place) or by a waiting request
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

// queuedLiveSQL is SQL true for a queued transcode_jobs row that has not timed
// out: unreserved rows wait queueExpr seconds for a worker, while reserved rows
// wait reserveExpr seconds for the playback's first media request (refreshed by
// WatchFirst and live Reports).
func queuedLiveSQL(alias, queueExpr, reserveExpr string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return `(` + p + `state = 'queued' AND ((NOT ` + p + `reserved AND ` + p + `created_at > now() - make_interval(secs => ` + queueExpr + `))
		OR (` + p + `reserved AND ` + p + `created_at > now() - make_interval(secs => ` + reserveExpr + `))))`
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

// StoreMismatch says why the running processes can't share segments, or
// returns "" if they can. Its reason is playback.TranscodeStoreMismatch. Every process records its roles and transcodeStore in
// transcode_nodes, and this compares them, so a missing store and a different
// one are found the same way. What a process records identifies where its store is and
// holds no secret and no target, so it can be named. A process that is only a worker and has no store just extracts
// subtitles: it shares no segments, so it doesn't count.
func StoreMismatch(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	return storeMismatch(ctx, pool)
}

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

// liveJobAt reports whether a job of the spec that serves segment start is
// running, or queued and not yet past queueTimeout, as a request for it would
// join; a negative start is any job.
func liveJobAt(ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, start int) (live bool, err error) {
	_, live, err = liveJobAtID(ctx, pool, hash, start, queueTimeout, reserveTimeout)
	return live, err
}

// liveJobAtID is liveJobAt returning the matched job's ID, preferring a
// viewer's job over a helper.
func liveJobAtID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, start int, queue, reserve time.Duration) (int64, bool, error) {
	id, _, _, live, err := liveJobAtInfo(ctx, q, hash, start, queue, reserve)
	return id, live, err
}

// liveJobAtInfo is liveJobAtID returning the matched job's ID, start segment,
// and any carried admitted baseline.
func liveJobAtInfo(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, start int, queue, reserve time.Duration) (int64, int, *AdmittedBasis, bool, error) {
	var id int64
	var jobStart int
	var admitted []byte
	err := q.QueryRow(ctx, `SELECT id, start_segment, admitted FROM transcode_jobs WHERE spec_hash = $1
		AND NOT prepare
		AND (`+queuedLiveSQL("", "$2", "$5")+`
			OR (state = 'running' AND lease_expires_at > now()))
		AND ($3 < 0 OR (start_segment <= $3 AND $3 < next_segment + $4))
		ORDER BY helper ASC, id LIMIT 1`,
		hash, queue.Seconds(), start, catchUpSegments, reserve.Seconds()).Scan(&id, &jobStart, &admitted)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil, false, nil
	}
	return id, jobStart, unmarshalAdmittedBasis(admitted), err == nil, err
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

// SegmentKey names segment n of a spec at generation 0 in the transcode store, n -1 being the init segment.
func SegmentKey(hash string, n int) string { return pieceKey(hash, 0, n) }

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

// WatchFirst is Watch, and says whether the viewer's first request for the spec is this one, so that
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
		return false, 0, refusedAsStopped()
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

// Unavailable says why a transcode of the spec can't be started right now, or
// returns "" if it can: no worker of the viewer's output version has the spec's
// cost in cores free. PlaybackInfo asks before offering a transcode: a client
// given a stream that then fails asks again forever, while one refused shows an
// error.
//
// The viewer's own jobs don't count as busy: jellyfin-web asks for the new stream
// before it deletes the old one, which is about to free its cores. Helpers
// don't either: a new viewer stops them (preemptHelpers). A queued job no worker
// has claimed yet does, on the worker with the most cores free.
func (j *Jobs) Unavailable(ctx context.Context, spec playback.Spec, userID, deviceID string) (text string, err error) {
	_, text, err = j.Refusal(ctx, spec, userID, deviceID)
	return text, err
}

// Refusal is Unavailable with the reason of the refusal beside its words: one of playback.NoWorkerRunning,
// NoWorkerWithFreeCores, NoWorkerHoldsIt, StoreCannotKeepUp, WorkersAtCopyBound, TranscodeStoreMismatch and RememberedFailure, or ""
// with no words where the transcode can start. The words may name a file (a failure's own text does); the reason never
// does.
func (j *Jobs) Refusal(ctx context.Context, spec playback.Spec, userID, deviceID string) (reason, text string, err error) {
	a, err := j.Admit(ctx, spec, userID, deviceID)
	return a.Reason, a.Text, err
}

// Admit is Refusal with how the play was judged: admitted on one worker or shared by two, and the cost and capacities
// that were counted, or the most any worker had (Admission). A job that is joined, or that a failure or the stores refuse,
// carries the cost and nothing more.
func (j *Jobs) Admit(ctx context.Context, spec playback.Spec, userID, deviceID string) (admission Admission, err error) {
	return j.AdmitAt(ctx, spec, -1, userID, deviceID)
}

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

// judgeInTx evaluates cluster workers, remembered failures, and capacity for
// job of output version version within an open transaction.
func (j *Jobs) judgeInTx(ctx context.Context, tx pgx.Tx, hash string, version int, queue, reserve time.Duration, userID, deviceID string, job capJob, replace *Replacement) (judged Admission, nodes []capNode, usedBasis bool, workers, versionWorkers, lockless int, failure *string, err error) {
	if version == 0 {
		version = playback.OutputVersion
	}
	// Only the cores of this output version count: a worker of another version
	// may not take the job. With no worker of the version at all the job is
	// refused: it would wait queueTimeout and fail.
	err = tx.QueryRow(ctx, `WITH counted AS (
			SELECT id, output_version FROM transcode_nodes WHERE seen_at > now() - make_interval(secs => $2)
				AND (slots > 0 OR cores > 0) AND (NOT locked OR `+lockHeld("id")+`))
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
			(SELECT count(*) FROM transcode_nodes WHERE (slots > 0 OR cores > 0) AND seen_at > now() - make_interval(secs => $2)
				AND locked AND NOT `+lockHeld("transcode_nodes.id")+`)`,
		hash, liveTiming("counted").Seconds(), failureMemory.Seconds(), version, maxRestarts+1).Scan(&workers, &versionWorkers, &failure, &lockless)
	if err != nil {
		return judged, nil, false, 0, 0, 0, nil, err
	}
	if versionWorkers > 0 {
		q := capQuery{Filter: "NOT locked OR " + lockHeld("id"), Queue: queue, Reserve: reserve, OutputVersion: version, UserID: userID, DeviceID: deviceID}
		var basis *AdmittedBasis
		if replace != nil {
			q.ReplaceSession, q.ReplaceSpec, basis = replace.PlaySessionID, replace.SpecHash, replace.Admitted
		}
		var jobs []capJob
		nodes, jobs, err = readCapacity(ctx, tx, q)
		if err != nil {
			return judged, nil, false, 0, 0, 0, nil, err
		}
		judged, usedBasis = judgeReplacement(nodes, jobs, job, basis)
		judged = j.applySlow(ctx, tx, hash, judged)
	}
	return judged, nodes, usedBasis, workers, versionWorkers, lockless, failure, nil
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

// Reserve is AdmitAt that holds the cluster placement lock and, on admission,
// inserts a reserved transcode_jobs row (or joins an existing live job) in the
// same transaction as onAdmit. Concurrent Plays serialize on the placement lock
// so the second sees the first's reserved row and is refused before it answers.
// A reserved row is promoted in place when the playback's first media request
// arrives, kept alive by WatchFirst and live Reports, cancelled on End, or
// expired after ReserveTimeout if abandoned.
func (j *Jobs) Reserve(ctx context.Context, req Reservation, onAdmit func(tx pgx.Tx, admission Admission) error) (admission Admission, err error) {
	queue, reserve, hash := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout), req.Spec.Hash()
	admission.Cost = req.Spec.Cost()
	job, err := capOf(req.Spec)
	job.Start = req.Start
	admission.Memory, admission.Scratch = job.Memory, job.Scratch
	if err != nil {
		admission.Reason, admission.Text = playback.JobNotPriced, "the job cannot be priced: "+err.Error()
		return admission, nil
	}
	raw, err := json.Marshal(req.Spec)
	if err != nil {
		return admission, err
	}
	if err := expireStale(ctx, j.Pool, queue, reserve); err != nil {
		return admission, err
	}
	deadline := req.GraceUntil
	if deadline.IsZero() {
		deadline = time.Now().Add(liveTiming("grace"))
	}
	for {
		tx, err := j.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			return admission, err
		}
		// Acquire the same locks in the same order as ensureVersion and tryHelper
		// so concurrent admissions and job insertions cannot spend the same room.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0)), pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return admission, err
		}
		liveID, liveStart, liveAdmitted, live, err := liveJobAtInfo(ctx, tx, hash, req.Start, queue, reserve)
		if err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return admission, err
		}
		if live {
			delivery := DeliveryInProgress
			if req.Segments > 0 {
				if end, made, err := madeRun(ctx, tx, hash, max(req.Start, 0)); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return admission, err
				} else if made && end >= req.Segments {
					delivery = DeliveryMade
				}
			}
			// Joining an unfetched reserved job refreshes its reservation window
			// so the joining viewer gets the full reserveTimeout before its first
			// media request arrives.
			if _, err := tx.Exec(ctx, `UPDATE transcode_jobs SET created_at = now() WHERE id = $1 AND state = 'queued' AND reserved`, liveID); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			nodes, err := readNodes(ctx, tx, capQuery{Filter: "NOT locked OR " + lockHeld("id"), OutputVersion: playback.OutputVersion})
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			joined := job
			joined.Start = liveStart
			joined.Admitted = liveAdmitted
			admission.Admitted = effectiveAdmittedBasis(nodes, joined)
			admission.Delivery = delivery
			admission.JobID = liveID
			if err := recordViewer(ctx, tx, req.Viewer, hash, liveID, req.Start); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			if onAdmit != nil {
				if err := onAdmit(tx, admission); err != nil {
					tx.Rollback(ctx) //nolint:errcheck
					return admission, err
				}
			}
			if err := tx.Commit(ctx); err != nil {
				return admission, err
			}
			return admission, nil
		}
		effectiveReplace := req.Replacement
		if effectiveReplace != nil && effectiveReplace.PlaySessionID != "" {
			// A replaced playback's room may be consumed at most once while an
			// earlier replacement of it is still live.
			var alreadyReplaced bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs
				WHERE replaces = $1
					AND (`+queuedLiveSQL("", "$2", "$3")+` OR (state = 'running' AND lease_expires_at > now())))`,
				effectiveReplace.PlaySessionID, queue.Seconds(), reserve.Seconds()).Scan(&alreadyReplaced); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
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
				return admission, err
			}
			if sharedWithOther {
				effectiveReplace = nil
			}
		}
		judged, nodes, usedBasis, workers, versionWorkers, lockless, failure, err := j.judgeInTx(ctx, tx, hash, playback.OutputVersion, queue, reserve, req.UserID, req.DeviceID, job, effectiveReplace)
		if err != nil {
			tx.Rollback(ctx) //nolint:errcheck
			return admission, err
		}
		if failure == nil && (workers == 0 || judged.Text != "") && lockless > 0 && time.Now().Before(deadline) {
			tx.Rollback(ctx) //nolint:errcheck
			select {
			case <-ctx.Done():
				return admission, fmt.Errorf("%w: %w", ErrLockWaitExpired, ctx.Err())
			case <-time.After(liveTiming("refusalPoll")):
			}
			continue
		}
		if text, err := storeMismatch(ctx, tx); err != nil || text != "" {
			tx.Rollback(ctx) //nolint:errcheck
			admission.Reason, admission.Text = playback.TranscodeStoreMismatch, text
			return admission, err
		}
		switch {
		case failure != nil:
			tx.Rollback(ctx) //nolint:errcheck
			admission.Reason, admission.Text = playback.RememberedFailure, "the last attempt failed: "+*failure
			return admission, nil
		case workers == 0:
			joiningNow, joinErr := joining(ctx, tx, hash, playback.OutputVersion, queue, false)
			tx.Rollback(ctx) //nolint:errcheck
			if joinErr != nil {
				return admission, joinErr
			}
			admission.Reason, admission.Text = playback.NoWorkerRunning, "no transcode worker is running"
			admission.Joining = joiningNow
			return admission, nil
		case versionWorkers == 0:
			joiningNow, joinErr := joining(ctx, tx, hash, playback.OutputVersion, queue, false)
			tx.Rollback(ctx) //nolint:errcheck
			if joinErr != nil {
				return admission, joinErr
			}
			admission.Reason = playback.NoWorkerOfThisOutputVersion
			admission.Text = fmt.Sprintf("no transcode worker of output version %d is running", playback.OutputVersion)
			admission.Joining = joiningNow
			return admission, nil
		case judged.Reason != "":
			joiningNow, joinErr := joining(ctx, tx, hash, playback.OutputVersion, queue, false)
			tx.Rollback(ctx) //nolint:errcheck
			if joinErr != nil {
				return admission, joinErr
			}
			judged.Joining = joiningNow
			return judged, nil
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
				return admission, err
			}
		}
		alreadyMade := false
		if req.Segments > 0 {
			end, made, err := madeRun(ctx, tx, hash, max(req.Start, 0))
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			alreadyMade = made && end >= req.Segments
		}
		if alreadyMade {
			judged.Delivery = DeliveryMade
		} else {
			startSeg := max(req.Start, 0)
			var jobID int64
			err = tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, generation, reserved, admitted, replaces)
				VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, `+currentGeneration("$1")+`, true, $9::jsonb, $10) RETURNING id`,
				hash, raw, req.Viewer.PlaySessionID, startSeg, playback.OutputVersion, req.Spec.Cost(), job.Memory, job.Scratch, rowAdmitted, replacesSession).Scan(&jobID)
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			if err := recordViewer(ctx, tx, req.Viewer, hash, jobID, -1); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
			judged.Delivery = DeliveryNew
			judged.JobID = jobID
		}
		if onAdmit != nil {
			if err := onAdmit(tx, judged); err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return admission, err
		}
		if usedBasis && effectiveReplace != nil {
			j.log().Info("a replacement conversion was admitted on its unchanged-worker baseline",
				"spec", hash, "playback", req.Viewer.PlaySessionID, "replaces", replacesSession,
				"how", judged.How, "cost", judged.Cost, "learned", judged.Machines, "applied", judged.Capacities)
		}
		return judged, nil
	}
}

// AdmissionGrace is how long one admission look waits for a worker's liveness
// lock to be retaken. A Play decision shares one deadline of this length, so
// only its first look can wait at all.
func AdmissionGrace() time.Duration { return liveTiming("grace") }

// AdmitAt is Admit for a play that starts at segment start: a live job is
// joined only if it serves that segment, as the play's first request would join
// it; otherwise the play needs room of its own.
func (j *Jobs) AdmitAt(ctx context.Context, spec playback.Spec, start int, userID, deviceID string) (Admission, error) {
	return j.admissionAt(ctx, spec, start, userID, deviceID, true)
}

// LookAt is AdmitAt's answer at this moment: nothing is written, so queued jobs
// that have waited too long are left where they are and count for nothing, and
// no worker is waited for.
func (j *Jobs) LookAt(ctx context.Context, spec playback.Spec, start int, userID, deviceID string) (Admission, error) {
	return j.admissionAt(ctx, spec, start, userID, deviceID, false)
}

func (j *Jobs) admissionAt(ctx context.Context, spec playback.Spec, start int, userID, deviceID string, admitting bool) (admission Admission, err error) {
	// Only workers forget dead workers (lookForTheDead): a replica holds no
	// liveness lock, so it may have missed an outage altogether, and would
	// forget live workers still taking their lock again. It counts a worker
	// only while its lock is held, and writes nothing.
	queue, reserve, hash := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout), spec.Hash()
	admission.Cost = spec.Cost()
	job, err := capOf(spec)
	job.Start = start
	admission.Memory, admission.Scratch = job.Memory, job.Scratch
	if err != nil {
		admission.Reason, admission.Text = playback.JobNotPriced, "the job cannot be priced: "+err.Error()
		return admission, nil
	}
	// A refusal that rests on a worker whose lock is gone is looked at again for
	// a grace: it is either taking its lock again, or never will. A bare look
	// has none: its zero deadline has passed.
	var deadline time.Time
	// Only a priceable job reaches the queue's expiry: what cannot be judged
	// changes nothing.
	if admitting {
		if err := expireStale(ctx, j.Pool, queue, reserve); err != nil {
			return admission, err
		}
		deadline = time.Now().Add(AdmissionGrace())
	}
	for {
		// One snapshot for the live-job check and the count of cores: a replacement queued between two reads
		// would be seen by the second and not the first, and refuse its own spec for the cores it will take.
		tx, err := j.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return admission, err
		}
		if _, live, err := liveJobAtID(ctx, tx, hash, start, queue, reserve); err != nil || live {
			tx.Rollback(ctx)      //nolint:errcheck
			return admission, err // A live job is joined, whatever failed before.
		}
		judged, _, _, workers, versionWorkers, lockless, failure, err := j.judgeInTx(ctx, tx, hash, playback.OutputVersion, queue, reserve, userID, deviceID, job, nil)
		if err != nil {
			tx.Rollback(ctx) //nolint:errcheck // Nothing was written.
			return admission, err
		}
		var joiningNow bool
		if failure == nil && (workers == 0 || judged.Text != "" || versionWorkers == 0) {
			joiningNow, err = joining(ctx, tx, hash, playback.OutputVersion, queue, false)
			if err != nil {
				tx.Rollback(ctx) //nolint:errcheck
				return admission, err
			}
		}
		tx.Rollback(ctx) //nolint:errcheck // Nothing was written.
		if failure == nil && (workers == 0 || judged.Text != "") && lockless > 0 && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return admission, fmt.Errorf("%w: %w", ErrLockWaitExpired, ctx.Err())
			case <-time.After(liveTiming("refusalPoll")):
			}
			continue
		}
		if text, err := StoreMismatch(ctx, j.Pool); err != nil || text != "" {
			admission.Reason, admission.Text = playback.TranscodeStoreMismatch, text
			return admission, err
		}
		switch {
		case failure != nil:
			admission.Reason, admission.Text = playback.RememberedFailure, "the last attempt failed: "+*failure
		case workers == 0:
			admission.Reason, admission.Text = playback.NoWorkerRunning, "no transcode worker is running"
		case versionWorkers > 0:
			admission = judged
		default:
			// A job would wait for a worker of this output version and fail.
			admission.Reason = playback.NoWorkerOfThisOutputVersion
			admission.Text = fmt.Sprintf("no transcode worker of output version %d is running", playback.OutputVersion)
		}
		admission.Joining = joiningNow && admission.Reason != ""
		return admission, nil
	}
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

// PlanSegment is Segment for a spec whose hash and output version were decided
// when its playback began, read at the generation the viewer's WatchFirst gave:
// a job it starts is of that output version, which only a worker making that
// output takes, whatever this build makes.
func (j *Jobs) PlanSegment(ctx context.Context, spec playback.Spec, hash string, generation, version int, viewer Viewer, n, startAt int) (*StoredSegment, error) {
	began := time.Now()
	var source string
	seg, err := j.segment(ctx, spec, hash, generation, version, viewer, n, startAt, &source)
	observeSegment(began, spec.Copy, source, err)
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
	var workers, versionWorkers int
	err := j.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE output_version = $2) FROM transcode_nodes
		WHERE (slots > 0 OR cores > 0) AND seen_at > now() - make_interval(secs => $1)`,
		liveTiming("counted").Seconds(), version).Scan(&workers, &versionWorkers)
	if err != nil {
		return err
	}
	switch {
	case workers == 0:
		return ErrNoWorker
	case versionWorkers == 0:
		return ErrOtherVersion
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
		var queued bool
		var memory, scratch int64
		err := tx.QueryRow(ctx, `SELECT state = 'queued' AND NOT helper, cost::float8, spec, memory, scratch, admitted
			FROM transcode_jobs WHERE id = $1`, job).Scan(&queued, &cost, &spec, &memory, &scratch, &admittedRaw)
		if err != nil || !queued {
			return err
		}
		c, err := costOf(cost, spec)
		if err != nil {
			return err
		}
		var priced playback.Spec
		class := ""
		var decode playback.DecodeProfile
		var gpuCost, restartGPUCost float64
		if err := json.Unmarshal(spec, &priced); err == nil {
			class = priced.CapacityClass()
			decode = priced.GPUDecode
			if decode != "" {
				gpuCost = priced.GPUCost(decode)
				restartGPUCost = priced.RestartGPUCost(decode)
			}
		}
		var copied, whole bool
		var hash string
		var version, jobStart int
		if err := tx.QueryRow(ctx, "SELECT COALESCE((spec->>'Copy')::boolean, false), COALESCE(spec->>'Recode', '') <> '', spec_hash, output_version, start_segment FROM transcode_jobs WHERE id = $1", job).Scan(&copied, &whole, &hash, &version, &jobStart); err != nil {
			return err
		}
		nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: orDefault(j.QueueTimeout, queueTimeout), Reserve: orDefault(j.ReserveTimeout, reserveTimeout), OutputVersion: version})
		if err != nil {
			return err
		}
		preempted, err = preemptHelpers(ctx, tx, nodes, jobs, capJob{
			ID: job, Cost: c, Copy: copied, Whole: whole, Spec: hash, Start: jobStart, Memory: memory, Scratch: scratch,
			Class: class, Decode: decode, GPUCost: gpuCost, RestartGPUCost: restartGPUCost, Admitted: unmarshalAdmittedBasis(admittedRaw),
		}, true)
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
	return capJob{Cost: spec.Cost(), Copy: spec.Copy, Whole: spec.Recode != "", Spec: spec.Hash(), Memory: memory, Scratch: scratch, Class: spec.CapacityClass(),
		Decode: spec.GPUDecode, GPUCost: spec.GPUCost(spec.GPUDecode), RestartGPUCost: spec.RestartGPUCost(spec.GPUDecode)}, err
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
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

// ensureVersion is ensure for a job of the output version. An early start, one no ask is waiting on (KeepAhead's),
// joins no job, replaces none of the viewer's and is queued only where Play would admit it: the job that makes the
// piece, the viewer's own or another's, is the one to leave running, and a job no worker can take is not worth
// queueing for nobody.
func (j *Jobs) ensureVersion(ctx context.Context, spec playback.Spec, hash string, version int, owner string, n, start int, early bool) (int64, bool, bool, error) {
	return j.place(ctx, spec, hash, version, owner, n, start, early, false)
}

// place is ensureVersion for a request whose restarts may be exhausted: one that has started every job it may is
// failed here, in the transaction that would join or start another, after the checks that come first. So a request
// the viewer has left behind is told so, as it would have been had it started fewer jobs, and a seek that ended its
// last job does not end the viewer's playback.
func (j *Jobs) place(ctx context.Context, spec playback.Spec, hash string, version int, owner string, n, start int, early, exhausted bool) (int64, bool, bool, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return 0, false, false, err
	}
	queue, reserve := orDefault(j.QueueTimeout, queueTimeout), orDefault(j.ReserveTimeout, reserveTimeout)
	if err := expireQueued(ctx, j.Pool, queue, reserve); err != nil {
		return 0, false, false, err
	}
	var id int64
	var failure, foundState string
	var foundReserved bool
	var foundStart int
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
			return refusedAsStopped()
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
		err = tx.QueryRow(ctx, `SELECT id, state, reserved, start_segment, admitted FROM transcode_jobs WHERE spec_hash = $1
			AND NOT prepare
			AND (`+queuedLiveSQL("", "$5", "$6")+` OR (state = 'running' AND lease_expires_at > now()))
			AND ($2 < 0 OR (start_segment <= $2 AND $2 < next_segment + $3))
			ORDER BY helper ASC, reserved ASC, owner = $4 DESC, id LIMIT 1`, hash, n, catchUpSegments, owner, queue.Seconds(), reserve.Seconds()).Scan(&id, &foundState, &foundReserved, &foundStart, &foundAdmitted)
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if early && found {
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
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE spec_hash = $1 AND owner = $2
				AND (`+queuedLiveSQL("", "$3", "$4")+` OR (state = 'running' AND lease_expires_at > now())))`,
				hash, owner, queue.Seconds(), reserve.Seconds()).Scan(&live); err != nil {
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
		job.Admitted = carriedAdmitted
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
				judged, _, _, workers, versionWorkers, lockless, remembered, err := j.judgeInTx(ctx, tx, hash, version, queue, reserve, userID, deviceID, job, rep)
				if err != nil {
					return err
				}
				switch {
				case remembered != nil:
					return FailedError{"the last attempt failed: " + *remembered}
				case workers == 0 && lockless == 0:
					return ErrNoWorker
				case workers > 0 && versionWorkers == 0 && lockless == 0:
					return ErrOtherVersion
				case versionWorkers > 0 && judged.Reason == playback.StoreCannotKeepUp:
					return FailedError{judged.Text}
				case versionWorkers > 0 && judged.Reason != "" && lockless == 0:
					return ErrBusy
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
			loggedStart = foundStart
			// Promote the reserved job in place so admission and media startup
			// share the same row. Only the reserving playback may update the
			// output version; a joining viewer promotes it without stealing it.
			tag, err := tx.Exec(ctx, `UPDATE transcode_jobs SET reserved = false, created_at = now(),
				output_version = CASE WHEN owner = $2 THEN $3 ELSE output_version END
				WHERE id = $1 AND state = 'queued' AND reserved`, id, owner, version)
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
		err = tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost, memory, scratch, generation, admitted, replaces)
			VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8, `+currentGeneration("$1")+`, $9::jsonb, $10) RETURNING id`, hash, raw, owner, start, version, spec.Cost(), job.Memory, job.Scratch, rowAdmitted, carriedReplaces).Scan(&id)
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
	attrs := []any{"job", id, "replica", j.Replica, "spec", hash, "item", spec.Item, "playback", owner, "output_version", version}
	switch {
	case created:
		Notify(ctx, j.Pool, jobHint)
		j.log().Info("a conversion job was queued", append(attrs, "state", "queued", "start", loggedStart)...)
	case watched == nil || *watched != id:
		j.log().Info("a playback joined a conversion job", append(attrs, "state", jobStateWord(foundState))...)
	}
	return id, created, preempted, nil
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
