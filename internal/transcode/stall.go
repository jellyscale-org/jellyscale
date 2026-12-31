package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/spec"
)

// A re-encode that makes no segment while its worker lives is stopped. It is
// no machine's fault and no film's without evidence: three stalls at one place,
// on a worker that was working and whose input answered, refuse the film at
// that revision. The count is its own, keyed by the revision of the file and
// the segment's start, and is apart from a copy's failures.
const (
	stallAttempts = 3
	// StallAttempts is how many counted stalls at one place refuse a film revision.
	StallAttempts = stallAttempts
)

// madeEvidence remembers where each spec's stream has been made on this worker,
// for telling a stall of the film's from the machine's: a film that made one
// segment must not have stalled at every place.
const madeEvidenceFor = time.Hour

// noteMade records a segment stored, whatever job it belongs to.
func (w *Worker) noteMade(job claimed, segment int) {
	now := time.Now()
	w.stallMu.Lock()
	defer w.stallMu.Unlock()
	w.lastMadeAt = now
	if w.made == nil {
		w.made = map[string]map[int]time.Time{}
	}
	places := w.made[job.Spec.Hash()]
	if places == nil {
		places = map[int]time.Time{}
		w.made[job.Spec.Hash()] = places
	}
	places[segment] = now
	for place, at := range places {
		if now.Sub(at) > madeEvidenceFor {
			delete(places, place)
		}
	}
}

// stallFault is a job whose ffmpeg stopped making progress while its worker
// lived. counted says the stall is the film's by the evidence of stallEvidence:
// it is then remembered against the film's place, and no fresh job is made for
// the request that waited. repeated says a job of the spec already failed for
// the worker's fault at this place (see stalledBefore), which ends the stall as
// the film's does. nonGPU marks a stall caused by input/store waits, Postgres
// waiting, or a prepare job so it never disables a GPU decode profile. Any
// other stall is the worker's fault (see whose).
type stallFault struct {
	err      error
	counted  bool
	repeated bool
	nonGPU   bool
}

func (e *stallFault) Error() string { return e.err.Error() }
func (e *stallFault) Unwrap() error { return e.err }

// stallEvidence says whether a stall at segment is the film's, and returns what
// the operator's line says about the input. It is the film's only when the
// worker held its lock and the job its lease throughout, the input answered
// every read and none was in flight, the worker had stored a segment somewhere
// else since its previous stall of any film, and this film's own stream had
// made a segment at another place.
func (w *Worker) stallEvidence(job claimed, segment int, read *readWatch, decode gpuDecode, limit time.Duration, now time.Time) (counted, waiting bool, forHow, slowest time.Duration) {
	if read != nil {
		waiting, forHow, slowest = read.inputWaiting(limit, now)
	}
	// A copy is not a conversion, and a GPU stall is the device's: the job is
	// retried on the CPU, so neither is counted against the film.
	if job.Spec.Level == 0 || decode.on() {
		return false, waiting, forHow, slowest
	}
	if job.lockEpoch != w.lockEpoch.Load() {
		return false, waiting, forHow, slowest
	}
	if read != nil && (waiting || slowest >= limit) {
		return false, waiting, forHow, slowest
	}
	w.stallMu.Lock()
	defer w.stallMu.Unlock()
	if !w.lastStall.IsZero() && !w.lastMadeAt.After(w.lastStall) {
		// Nothing was made anywhere since the previous stall: the machine.
		return false, waiting, forHow, slowest
	}
	madeElsewhere := false
	for place := range w.made[job.Spec.Hash()] {
		if place != segment {
			madeElsewhere = true
			break
		}
	}
	return madeElsewhere, waiting, forHow, slowest
}

// stalledBefore says a job of the spec already failed for the worker's fault
// with segment its first not stored, within workerFaultMemory and on any
// worker: the fresh job made for the request that waited stands still at the
// same place, and a stall that is not the film's is no longer a single one. A
// segment stored since has moved the place, so a stall further on is its own.
// A failed lookup says no: the job is made again, as for any fault of the
// worker's, and the owner's limit on such faults bounds the retries.
func (w *Worker) stalledBefore(ctx context.Context, job claimed, segment int, log *slog.Logger) bool {
	var before bool
	err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs
		WHERE spec_hash = $1 AND state = 'failed' AND fault = 'worker' AND next_segment = $2
			AND ended_at > now() - make_interval(secs => $3))`,
		job.Hash, segment, workerFaultMemory.Seconds()).Scan(&before)
	if err != nil && ctx.Err() == nil {
		log.Error("asking whether a job stalled at this place before failed", "error", err)
	}
	return before
}

// noteStall is the worker's side of one stall: it moves the worker's previous
// stall, counts the stall by whether it was the film's, and remembers a counted
// one against the film's revision and place.
func (w *Worker) noteStall(ctx context.Context, job claimed, segment int, counted bool, log *slog.Logger) {
	now := time.Now()
	w.stallMu.Lock()
	w.lastStall = now
	w.stallMu.Unlock()
	// A copy and a fallback of one are not conversions: their stalls are no part of the count.
	if job.Spec.Level == 0 {
		return
	}
	conversionStalls.WithLabelValues(fmt.Sprint(counted)).Inc()
	if !counted {
		return
	}
	// The place is the segment's start on the version's own clock.
	startMs := int64(segment) * 1000 * spec.SegmentSeconds
	var attempts int
	err := w.Pool.QueryRow(ctx, `INSERT INTO conversion_stalls (copy_id, token, start_ms)
		SELECT id, $2, $3 FROM media_sources WHERE id = $1::uuid
		ON CONFLICT (copy_id, token, start_ms) DO UPDATE SET attempts = conversion_stalls.attempts + 1, stalled_at = now()
		RETURNING attempts`,
		job.Spec.Source, job.Spec.ETag, startMs).Scan(&attempts)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Error("remembering a counted stall failed", "error", err)
		return
	}
	if attempts >= stallAttempts && job.Helper {
		// The third counted stall at one place refuses the film for this
		// revision and ends its playback, even when it was a helper that
		// stalled there.
		if _, err := w.Pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'failed',
				error = 'the film kept stalling at one place and was stopped three times there', ended_at = now()
			WHERE spec_hash = $1 AND NOT helper AND state IN ('queued', 'running')`, job.Hash); err != nil {
			log.Error("ending a stalled film's job failed", "error", err)
			return
		}
		Notify(ctx, w.Pool, segmentHint(job.Hash))
	}
}

// ConversionFailed says why Play refuses a film whose re-encode kept stalling,
// or "" when it does not: three counted stalls at one place, at this version of
// the file. A new version is tried again at once.
func ConversionFailed(ctx context.Context, conn rowQuerier, copyID, token string) (string, error) {
	var starts int
	err := conn.QueryRow(ctx, `SELECT count(*) FROM conversion_stalls
		WHERE copy_id = $1::uuid AND token = $2 AND attempts >= $3`, copyID, token, stallAttempts).Scan(&starts)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || starts == 0 {
		return "", err
	}
	return fmt.Sprintf("it kept stalling at one place and was stopped three times there, at %d %s", starts, plural(starts, "place", "places")), nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
