package transcode

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// A film that fell behind is remembered on its spec's record: the workers that
// were running it, and whether the machines, the made location or the film's
// own storage looked like the cause. Play reads it so an unchanged slow pair is not admitted again at
// once, and a made location that could not keep up answers cannot-convert-now
// until its window passes.

// storeFailureWindow is how long a store-caused record refuses Play: the same
// 20 s as playback.StoreFailing.
const storeFailureWindow = 20 * time.Second

func (j *Jobs) storeFailing() time.Duration {
	if j.StoreFailing > 0 {
		return j.StoreFailing
	}
	return storeFailureWindow
}

func (j *Jobs) gpuSlowCooldown() time.Duration {
	if j.GPUSlowCooldown > 0 {
		return j.GPUSlowCooldown
	}
	return defaultGPUCooldown
}

// slowPutHold keeps slow-Put evidence across completing slow Puts so a
// heartbeat between two slow Puts does not clear slow_cause before a playback's
// end reads it: a recovery window (internal/playback's recoveryWindow, 40 s) and
// a heartbeat after it.
const slowPutHold = 45 * time.Second

// uploadWatch tracks a running job's made-store Put activity alongside ffmpeg's
// progress. The lease keeper reads it on every heartbeat on its own connection,
// so a Put that blocks the upload loop never starves recording slow_cause.
type uploadWatch struct {
	mu             sync.Mutex
	now            func() time.Time
	putStarted     time.Time
	lastSlowPutAt  time.Time
	putTotal       time.Duration
	storedSegments int
	ffmpegDone     bool
	storeFailed    bool
}

func newUploadWatch() *uploadWatch {
	return &uploadWatch{now: time.Now}
}

func (u *uploadWatch) beginPut() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.putStarted = u.now()
	u.mu.Unlock()
}

func (u *uploadWatch) endPut(madeStoreErr bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	now := u.now()
	if !u.putStarted.IsZero() {
		dur := now.Sub(u.putStarted)
		u.putTotal += dur
		if dur >= time.Duration(playback.SegmentSeconds)*time.Second {
			u.lastSlowPutAt = now
		}
		u.putStarted = time.Time{}
	}
	if madeStoreErr {
		u.storeFailed = true
	}
	u.mu.Unlock()
}

func (u *uploadWatch) noteStored() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.storedSegments++
	u.mu.Unlock()
}

func (u *uploadWatch) noteFFmpegDone() {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.ffmpegDone = true
	u.mu.Unlock()
}

// isStoreSlow reports whether the made location is holding this job below real
// time: a made-store Put failed, a Put is in flight or recently completed in at
// least one segment's duration (works for both solo and <1x shared workers, and
// stays warm between completing slow Puts), or cumulative Put time alone exceeds
// the film duration stored while ffmpeg kept up. A slow CPU or a stalled ffmpeg
// spends milliseconds in Put and never trips this.
func (u *uploadWatch) isStoreSlow(p *progress) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	now := u.now()
	failed := u.storeFailed
	ffmpegDone := u.ffmpegDone
	stored := u.storedSegments
	total := u.putTotal
	lastSlow := u.lastSlowPutAt
	var inFlight time.Duration
	if !u.putStarted.IsZero() {
		inFlight = now.Sub(u.putStarted)
		total += inFlight
	}
	u.mu.Unlock()
	if failed {
		return true
	}
	segDur := time.Duration(playback.SegmentSeconds) * time.Second
	if inFlight >= segDur || (!lastSlow.IsZero() && now.Sub(lastSlow) < slowPutHold) {
		return true
	}
	var speed float64
	var hasSpeed, paused bool
	if p != nil {
		speed, hasSpeed = p.speed()
		paused = p.pausedValue() != 0
	}
	ffmpegKeepingUp := ffmpegDone || paused || (hasSpeed && speed >= 1)
	storedFilm := float64(stored) * playback.SegmentSeconds
	return total >= 2*segDur && total.Seconds() > storedFilm && ffmpegKeepingUp
}

// slowCause is what the worker writes to transcode_jobs.slow_cause on each
// heartbeat: "store" when the made location is slowing the job, "film" when the
// film's own storage is, else "".
func (u *uploadWatch) slowCause(p *progress) string {
	if u.isStoreSlow(p) {
		return "store"
	}
	if p != nil && p.waitingOnFilm() {
		return "film"
	}
	return ""
}

// recordSlow writes the spec's record in one statement: the workers that ran
// the film across the falling-behind span (excluding any worker taken away by
// another spec or whose helper was cancelled for a newcomer), and the cause. A
// sound job takes no worker away: it is the sound beside a picture, part of the
// load a combined stream carries too.
// cause overrides detection when the caller already knows it (e.g. store from a
// failing made location); "" reads transcode_jobs.slow_cause across running
// jobs and jobs that ended during the span (since).
func recordSlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash, cause string, since *time.Time, fallbackWindow time.Duration) (string, []string, error) {
	if fallbackWindow <= 0 {
		fallbackWindow = storeFailureWindow
	}
	var written string
	var workers []string
	err := q.QueryRow(ctx, `WITH span AS (
			SELECT COALESCE($3::timestamptz, now() - $4::bigint * interval '1 millisecond') AS since
		)
		INSERT INTO spec_generations AS g (spec_hash, generation, slow_workers, slow_cause, slow_at)
		VALUES ($1, 0,
			ARRAY(
				SELECT DISTINCT j.worker FROM transcode_jobs j, span
				WHERE j.spec_hash = $1 AND j.worker IS NOT NULL
					AND (j.state = 'running' OR (j.state = 'done' AND j.ended_at >= span.since))
					AND NOT EXISTS (SELECT 1 FROM transcode_jobs o WHERE o.worker = j.worker AND o.spec_hash <> $1 AND o.state = 'running' AND o.kind <> 'audio' AND o.lease_expires_at > now())
					AND NOT EXISTS (SELECT 1 FROM transcode_jobs c WHERE c.spec_hash = $1 AND c.worker = j.worker AND c.helper AND c.state = 'cancelled' AND c.error = ANY($5) AND c.ended_at >= span.since)
			),
			CASE WHEN $2 <> '' THEN $2
				WHEN EXISTS (SELECT 1 FROM transcode_jobs, span WHERE spec_hash = $1 AND slow_cause = 'store' AND (state = 'running' OR ended_at >= span.since)) THEN 'store'
				WHEN EXISTS (SELECT 1 FROM transcode_jobs, span WHERE spec_hash = $1 AND slow_cause = 'film' AND (state = 'running' OR ended_at >= span.since))
					AND NOT EXISTS (SELECT 1 FROM transcode_jobs, span WHERE spec_hash = $1
						AND ((state = 'running' AND slow_cause = '') OR (slow_cause = 'machine' AND ended_at >= span.since))) THEN 'film'
				ELSE 'machine' END,
			now())
		ON CONFLICT (spec_hash) DO UPDATE SET slow_workers = EXCLUDED.slow_workers,
			slow_cause = EXCLUDED.slow_cause, slow_at = now()
		RETURNING slow_cause, slow_workers`, hash, cause, since, fallbackWindow.Milliseconds(), []string{stoppedForNewViewer, stoppedForNeedier}).Scan(&written, &workers)
	return written, workers, err
}

// MakeSlow records that a playback of the spec ended because it fell behind.
func (j *Jobs) MakeSlow(ctx context.Context, hash, cause string) (string, []string, error) {
	return recordSlow(ctx, j.Pool, hash, cause, nil, j.storeFailing())
}

// MakeSlowIn is MakeSlow in the caller's transaction, so a report's end and its
// spec record land together. since is when the falling-behind span began.
func (j *Jobs) MakeSlowIn(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash, cause string, since time.Time) (string, []string, error) {
	var ptr *time.Time
	if !since.IsZero() {
		ptr = &since
	}
	return recordSlow(ctx, q, hash, cause, ptr, j.storeFailing())
}

// MadeRunIn returns the end, as a segment number, of the contiguous run of stored
// pieces from segment from in the caller's transaction so Report never opens a
// second pool connection while holding a row lock. A piece counts as stored if
// any job of the spec recorded it (start_segment up to next_segment, or on to
// stored_to where the job stopped at a run of pieces already stored; the film's
// own job and its helpers alike), and the first gap ends the run. A job that
// made no segment recorded nothing, whatever its stored_to says. ok is false
// when nothing covers from. It reads no film and no store. stepped says some
// job's film is stored just past the run's end, starting within a chunk of it:
// another worker's chunk of a shared pair, or another viewer's job. The run
// steps over it once the job making its own film reaches it, so until then the
// run reads short of the film stored.
func (j *Jobs) MadeRunIn(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, hash string, from int) (end int, ok, stepped bool, err error) {
	pieces, err := madePieces(ctx, q, hash)
	if err != nil {
		return 0, false, false, err
	}
	end, ok, stepped = runFrom(pieces, from)
	return end, ok, stepped, nil
}

func madeRun(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, hash string, from int) (end int, ok bool, err error) {
	pieces, err := madePieces(ctx, q, hash)
	if err != nil {
		return 0, false, err
	}
	end, ok, _ = runFrom(pieces, from)
	return end, ok, nil
}

// madePiece is the film one job's row recorded: segments start up to next.
type madePiece struct{ start, next int }

// madePieces are the pieces the spec's rows record as stored.
func madePieces(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, hash string) ([]madePiece, error) {
	// stored_to lengthens a row whose job made a segment and gives none to a row that made nothing:
	// a removal of the spec's pieces resets next_segment alone to make a row cover nothing, and a
	// release from before stored_to resets no more.
	rows, err := q.Query(ctx, `SELECT start_segment, GREATEST(next_segment, stored_to) FROM transcode_jobs
		WHERE spec_hash = $1 AND next_segment > start_segment`, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pieces []madePiece
	for rows.Next() {
		var at madePiece
		if err := rows.Scan(&at.start, &at.next); err != nil {
			return nil, err
		}
		pieces = append(pieces, at)
	}
	return pieces, rows.Err()
}

// runFrom is MadeRun over the pieces the rows record, and whether MadeRunIn's
// stepped holds of the run it finds.
func runFrom(pieces []madePiece, from int) (end int, covered, stepped bool) {
	end = from
	for {
		extended := false
		for _, at := range pieces {
			if at.start <= end && end < at.next {
				end, covered, extended = at.next, true, true
			}
		}
		if !extended {
			break
		}
	}
	for _, at := range pieces {
		stepped = stepped || at.start > end && at.start <= end+defaultChunkSegments
	}
	return end, covered, stepped
}

// StoreCaused says whether this playback's own non-helper job for any of hashes
// ended within window with slow_cause = 'store'.
func (j *Jobs) StoreCaused(ctx context.Context, playSessionID string, hashes ...string) (string, bool) {
	var specHash, cause string
	err := j.Pool.QueryRow(ctx, `SELECT j.spec_hash, j.slow_cause FROM transcode_jobs j
		JOIN transcode_viewers v ON v.job_id = j.id AND v.spec_hash = j.spec_hash
		WHERE j.spec_hash = ANY($1::text[]) AND j.state = 'failed' AND NOT j.helper
			AND v.play_session_id = $3
			AND j.ended_at > now() - $2::bigint * interval '1 millisecond'
		ORDER BY j.ended_at DESC LIMIT 1`,
		hashes, j.storeFailing().Milliseconds(), playSessionID).Scan(&specHash, &cause)
	return specHash, err == nil && cause == "store"
}

type slowRecord struct {
	workers       []string
	cause         string
	storeActive   bool
	machineActive bool
}

func readSlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, storeWindow, gpuWindow time.Duration) (slowRecord, error) {
	var record slowRecord
	err := q.QueryRow(ctx, `SELECT slow_workers, slow_cause,
			slow_cause = 'store' AND slow_at IS NOT NULL AND slow_at > now() - $2::bigint * interval '1 millisecond',
			slow_cause = 'machine' AND slow_at IS NOT NULL AND slow_at > now() - $3::bigint * interval '1 millisecond'
		FROM spec_generations WHERE spec_hash = $1`, hash, storeWindow.Milliseconds(), gpuWindow.Milliseconds()).
		Scan(&record.workers, &record.cause, &record.storeActive, &record.machineActive)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return record, err
	}
	return record, nil
}

// applySlow refuses a Play the spec's record says should not be tried again
// yet: a made location that could not keep up answers StoreCannotKeepUp within
// its window (judged on Postgres's clock); a machine-caused end refuses a
// shared arrangement whose every worker is already named by the record (or a
// single GPU worker within gpuSlowCooldown when isGPU is true), so Play
// steps down to another GPU worker or CPU libx264 instead of re-admitting the
// same slow worker in a loop.
func (j *Jobs) applySlow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, hash string, admission Admission, isGPU bool) Admission {
	record, err := readSlow(ctx, q, hash, j.storeFailing(), j.gpuSlowCooldown())
	if err != nil || record.cause == "" {
		return admission
	}
	switch record.cause {
	case "store":
		if record.storeActive {
			admission.Reason = playback.StoreCannotKeepUp
			admission.Text = "the made location could not keep up with this film's last playback, and is given time to recover"
		}
		return admission
	case "machine":
		if len(record.workers) == 0 {
			return admission
		}
		// When a single-GPU job was cooled down on every eligible GPU worker
		// (so bestFit returned none), report NoWorkerHoldsIt + SlowPair rather
		// than busy unless a non-cooled-down GPU worker was merely busy.
		if isGPU && record.machineActive && admission.Reason == playback.NoWorkerWithFreeCores {
			return admission
		}
		if admission.Reason != "" {
			return admission
		}
		if admission.How != AdmittedShared && !(isGPU && admission.How == AdmittedOnOneWorker && record.machineActive) {
			return admission
		}
		if slices.ContainsFunc(admission.Workers, func(worker string) bool { return !slices.Contains(record.workers, worker) }) {
			return admission // A worker not in the slow arrangement may help.
		}
		admission.Reason = playback.NoWorkerHoldsIt
		admission.SlowPair = true
		if isGPU && admission.How == AdmittedOnOneWorker {
			admission.Text = "the GPU worker that held this film's last playback could not keep up, so it is cooled down briefly while another worker or CPU can take it"
		} else {
			admission.Text = "the workers that held this film's last playback could not keep up, so the same pair is not tried again until another worker can help"
		}
		return admission
	}
	return admission
}
