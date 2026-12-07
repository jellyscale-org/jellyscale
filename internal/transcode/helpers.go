package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/db"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// Parallel transcoding (DOMAINS 58). A re-encode is cut into chunks of
// ChunkSegments segments. A job's ffmpeg starts at the segment the job wants
// and stops at the end of its chunk, and the job goes on into the next chunk
// with a new one unless another job has it, so jobs meet only at chunk starts.
// A job that runs below HelpBelow times real time asks for helpers: ordinary
// jobs in transcode_jobs, flagged helper, for later chunks, which workers with
// a claim of cores, other workers first.
const (
	// defaultChunkSegments is 16 seconds: a seek pays for the part of its chunk
	// before the segment it wants (the encoder has to be warm), a chunk start
	// pays an ffmpeg start, and the chunks should be many in a lead.
	defaultChunkSegments = 4
	// defaultHelpBelow is the speed under which a job gets helpers. Real time is
	// not enough margin: a job at 1.0x has nothing to spare for a seek.
	defaultHelpBelow = 1.2
)

func (w *Worker) chunkSize() int {
	if w.ChunkSegments > 0 {
		return w.ChunkSegments
	}
	return defaultChunkSegments
}

// chunked says whether the job makes its segments in chunks. A copy is cheap
// and cut at the source's keyframes, so it is not, and neither is a fallback
// that stands in for a copy.
func (w *Worker) chunked(job claimed) bool {
	return !job.Spec.Copy && job.Spec.Recode == ""
}

func (w *Worker) helpBelow() float64 {
	if w.HelpBelow > 0 {
		return w.HelpBelow
	}
	return defaultHelpBelow
}

// live is SQL for a job someone is working on or has yet to claim.
func live(j string) string {
	return `(` + j + `.state = 'queued' AND ` + j + `.created_at > now() - make_interval(secs => ` + fmt.Sprint(queueTimeout.Seconds()) + `)
		OR ` + j + `.state = 'running' AND ` + j + `.lease_expires_at > now())`
}

// askForHelp is startHelper for a job that runs under HelpBelow: it says why none was asked for or none could be, in a
// word of unhelped_jobs_total's, or "" where a helper was queued or the job has nothing a helper could make.
func (w *Worker) askForHelp(ctx context.Context, job claimed, chunked bool, next int, layout playback.Layout) (string, error) {
	switch {
	case w.NoHelpers:
		return "helpers_off", nil
	case !chunked:
		return "not_chunked", nil
	}
	noRoom, err := w.startHelper(ctx, job, next, layout)
	if err != nil || !noRoom {
		return "", err
	}
	var others int
	err = w.Pool.QueryRow(ctx, `SELECT count(*) FROM transcode_nodes WHERE output_version = $1 AND id <> $2 AND (slots > 0 OR cores > 0)
		AND seen_at > now() - make_interval(secs => $3)`, playback.OutputVersion, w.ID, liveTiming("counted").Seconds()).Scan(&others)
	if err != nil {
		return "", err
	}
	if others == 0 {
		return "lone_worker", nil
	}
	return "no_room", nil
}

// startHelper starts a helper job for the first chunk ahead of the job that is
// not made, claimed or about to be, and within the lead. next is the job's
// next segment. It starts none unless a worker has the helper's cost free; no
// room is kept for a viewer who has not asked (D-046). noRoom says a chunk wanted a helper and no worker had room
// for it.
func (w *Worker) startHelper(ctx context.Context, job claimed, next int, layout playback.Layout) (noRoom bool, err error) {
	at, served, _, err := w.furthest(ctx, job, next)
	if err != nil || !served {
		return false, err
	}
	limit := min(limitFor(layout, at, w.lead()), layout.Count())
	size := w.chunkSize()
	for chunk := next / size; chunk*size < limit; chunk++ {
		start, missing := w.firstMissing(ctx, job.Hash, job.Generation, chunk*size, min((chunk+1)*size, layout.Count()))
		if !missing {
			continue
		}
		if start >= limit {
			return false, nil
		}
		if done, noRoom, err := w.tryHelper(ctx, job, chunk, start); done || err != nil {
			return noRoom, err
		}
	}
	return false, nil
}

// firstMissing is the first segment of [from, to) that is not stored. A chunk
// whose first and last are stored is taken as whole; a dead helper's leaves a
// gap at its end. Each segment it asks about is asked once, so a chunk of four
// makes at most four opens, and each is counted (jellyscale_transcode_check_opens_total).
func (w *Worker) firstMissing(ctx context.Context, hash string, generation, from, to int) (int, bool) {
	first, _ := w.storedCheck(ctx, hash, generation, from)
	last, _ := w.storedCheck(ctx, hash, generation, to-1)
	if first && last {
		return 0, false
	}
	for n := from; n < to; n++ {
		switch {
		case n == from && first, n == to-1 && last:
			continue
		case n == from || n == to-1:
			return n, true
		}
		if ok, _ := w.storedCheck(ctx, hash, generation, n); !ok {
			return n, true
		}
	}
	return 0, false
}

// storedCheck is stored with its answer for the checks' counter: ok, not_found or failed.
func (w *Worker) storedCheck(ctx context.Context, hash string, generation, n int) (bool, string) {
	body, _, err := w.Segments.Open(ctx, pieceKey(hash, generation, n), 0, "")
	if err != nil {
		result := "failed"
		if errors.Is(err, store.ErrNotFound) {
			result = "not_found"
		}
		checkOpens.WithLabelValues(w.SegmentsURI, result).Inc()
		return false, result
	}
	body.Close()
	checkOpens.WithLabelValues(w.SegmentsURI, "ok").Inc()
	return true, "ok"
}

// insertHelper queues a helper that starts at segment start of the chunk. done
// is false if the chunk is taken, so the next may be tried, and true if the
// helper was queued or nothing more should be: no viewer, or no cores to spare.
// Under the lock that serializes every decision to take cores for a helper, as
// ensure's serializes a spec's jobs.
func (w *Worker) insertHelper(ctx context.Context, job claimed, chunk, start int) (done bool, err error) {
	done, _, err = w.tryHelper(ctx, job, chunk, start)
	return done, err
}

// tryHelper is insertHelper that also says whether the helper was not queued for want of room.
func (w *Worker) tryHelper(ctx context.Context, job claimed, chunk, start int) (done, noRoom bool, err error) {
	raw, err := json.Marshal(job.Spec)
	if err != nil {
		return true, false, err
	}
	size := w.chunkSize()
	err = pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0)), pg_advisory_xact_lock(hashtextextended($1, 0))", job.Hash); err != nil {
			return err
		}
		var taken, watched bool
		err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1 AND `+live("j")+`
				AND (j.start_segment / $3 = $2 OR (j.start_segment < $2 * $3 AND j.next_segment >= $2 * $3 - 1 AND j.next_segment < ($2 + 1) * $3)))
			-- A helper that failed in the chunk lately is not tried again until
			-- failureMemory has passed: the viewer's own job makes the chunk.
			OR EXISTS (SELECT 1 FROM transcode_jobs f WHERE f.spec_hash = $1 AND f.helper AND f.state = 'failed'
				AND f.start_segment / $3 = $2 AND f.ended_at > now() - make_interval(secs => $5)),
			EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = $1 AND NOT v.stopped AND v.last_seen_at > now() - make_interval(secs => $4))`,
			job.Hash, chunk, size, w.idle().Seconds(), failureMemory.Seconds()).Scan(&taken, &watched)
		if err != nil {
			return err
		}
		if taken {
			return nil
		}
		done = true
		if !watched {
			return nil
		}
		fits, err := roomForHelper(ctx, tx, orDefault(w.QueueTimeout, queueTimeout), job.Hash, job.Spec.Cost())
		if err != nil || !fits {
			noRoom = err == nil
			return err
		}
		// The spec's generation, read under its lock, as ensure's job takes it: the job it helps may be of one the
		// spec has since moved past.
		version := job.Version
		if version == 0 {
			version = playback.OutputVersion
		}
		_, err = tx.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version, cost, generation)
			VALUES ($1, $2, 'helper', $3, $3, true, $4, $5, `+currentGeneration("$1")+`)`, job.Hash, raw, start, version, job.Spec.Cost())
		return err
	})
	if err == nil && done && !noRoom {
		Notify(ctx, w.Pool, jobHint)
	}
	return done, noRoom, err
}

// chunkFree says whether the job may go on into the chunk that begins at
// segment next: no one has made its first segment, and no live job started in
// the chunk, at or before next (a helper, or a seek's job, which then makes it).
func (w *Worker) chunkFree(ctx context.Context, job claimed, next int) (bool, error) {
	if w.stored(ctx, job.Hash, job.Generation, next) {
		return false, nil
	}
	var taken bool
	err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1 AND j.id <> $2 AND `+live("j")+`
		AND j.start_segment <= $3 AND $3 < (j.start_segment / $4 + 1) * $4)`, job.Hash, job.ID, next, w.chunkSize()).Scan(&taken)
	if db.IsAway(err) {
		return true, nil // The same ffmpeg goes on; it only does what a helper may also have done.
	}
	return !taken, fromPool(err)
}

// roomForHelper says whether a helper of the spec and cost fits on a worker that
// may claim it, with the queued jobs counted as placed. A worker running a job of
// the spec that is not a helper never claims its helper (D-052), so it is no room
// for it, nor for the spec's queued helpers. No room is kept for a viewer who has
// not asked (D-046): the operator and the autoscaler keep it. Under the helpers
// lock, so that helpers decided at once do not each see the room the others take.
func roomForHelper(ctx context.Context, tx pgx.Tx, queue time.Duration, spec string, cost float64) (bool, error) {
	nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: queue})
	if err != nil {
		return false, err
	}
	barred := map[string]bool{}
	for _, j := range jobs {
		if j.Worker != "" && !j.Helper && j.Spec == spec {
			barred[j.Worker] = true
		}
	}
	l := newLedger(nodes, jobs, func(capJob) bool { return true })
	for _, j := range jobs {
		if j.Worker != "" {
			continue
		}
		if j.Helper && j.Spec == spec {
			l.placeOff(j, barred)
		} else {
			l.place(j)
		}
	}
	// A play that runs on more than one worker needs only the share of the helper's cost free on its partner.
	_, placed := l.placeOff(capJob{Cost: cost, Helper: true, Share: sharedSpec(nodes, jobs, spec, cost)}, barred)
	return placed, nil
}
