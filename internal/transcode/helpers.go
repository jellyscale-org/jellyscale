package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	playback "jellyscale/internal/spec"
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
// and cut at the source's keyframes, so it is not.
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
	return liveJobSQL(j, fmt.Sprint(queueTimeout.Seconds()), fmt.Sprint(reserveTimeout.Seconds()))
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
	noRoom, at, limit, err := w.startHelper(ctx, job, next, layout)
	if err != nil || !noRoom {
		return "", err
	}
	version := job.outputVersion()
	var others int
	err = w.Pool.QueryRow(ctx, `SELECT count(*) FROM transcode_nodes WHERE output_version = $1 AND id <> $2 AND (slots > 0 OR cores > 0)
		AND NOT draining AND seen_at > now() - make_interval(secs => $3)`, version, w.ID, liveTiming("counted").Seconds()).Scan(&others)
	if err != nil {
		return "", err
	}
	if others == 0 {
		return "lone_worker", nil
	}
	// Another worker running a live non-prepare job of the same spec inside
	// this viewer's lead means the pair is already active, whether that partner
	// holds the parent, a predecessor chunk, or a chunk ahead. Busy partners on
	// other specs, jobs outside the lead, stale jobs behind the viewer,
	// unclaimed reservations, or jobs on this worker still report no_room.
	var helped bool
	err = w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs j
		WHERE j.spec_hash = $1 AND j.id <> $2 AND NOT j.prepare
			AND j.state = 'running' AND j.lease_expires_at > now()
			AND j.worker IS NOT NULL AND j.worker <> $3
			AND j.start_segment < $5 AND j.next_segment >= $4)`,
		job.Hash, job.ID, w.ID, at, limit).Scan(&helped)
	if err != nil {
		return "", err
	}
	if helped {
		return "", nil
	}
	return "no_room", nil
}

// startHelper starts a helper job for the first chunk ahead of the job that is
// not made, claimed or about to be, and within the lead. next is the job's
// next segment. It starts none unless a worker has the helper's cost free; no
// room is kept for a viewer who has not asked. noRoom says a chunk wanted a
// helper and no worker had room for it, and at/limit are the viewer segment and
// lead boundary used.
func (w *Worker) startHelper(ctx context.Context, job claimed, next int, layout playback.Layout) (noRoom bool, at, limit int, err error) {
	return w.startHelperFrom(ctx, job, next, next/w.chunkSize()+1, layout)
}

// startHelperFrom is startHelper starting its scan at chunk firstChunk. A
// running job skips its own chunk (next/size + 1); a post-chunk handoff after
// the job row is done scans from next/size so an unowned partial chunk left by
// a drained or cancelled partner is filled immediately.
func (w *Worker) startHelperFrom(ctx context.Context, job claimed, next, firstChunk int, layout playback.Layout) (noRoom bool, at, limit int, err error) {
	at, served, free, err := w.furthest(ctx, job, next)
	// A non-helper job whose viewer has only fetched init.mp4 (segment = -1)
	// reports served=false, free=true with at=job.Start; honor free so eager
	// startup queues the first helper on real Reserve + init.mp4 flows.
	if err != nil || (!served && (job.Helper || !free)) {
		return false, 0, 0, err
	}
	limit = min(limitFor(layout, at, w.lead()), layout.Count())
	size := w.chunkSize()
	if firstChunk*size >= limit {
		return false, at, limit, nil
	}
	taken, err := w.takenChunks(ctx, job.Hash, size)
	if err != nil {
		return false, at, limit, err
	}
	for chunk := firstChunk; chunk*size < limit; chunk++ {
		if taken[chunk] {
			continue
		}
		start, missing := w.firstMissing(ctx, job.Hash, job.Generation, chunk*size, min((chunk+1)*size, layout.Count()))
		if !missing {
			continue
		}
		if start >= limit {
			return false, at, limit, nil
		}
		if done, noRoom, err := w.tryHelperWith(ctx, job, chunk, start, true); done || err != nil {
			return noRoom, at, limit, err
		}
	}
	return false, at, limit, nil
}

// takenChunks returns chunks already covered by a live job or a recently failed
// helper so startHelper skips store checks for them. tryHelper re-checks under
// the advisory lock before inserting.
func (w *Worker) takenChunks(ctx context.Context, hash string, size int) (map[int]bool, error) {
	rows, err := w.Pool.Query(ctx, `SELECT start_segment, next_segment, state = 'failed' FROM transcode_jobs j
		WHERE j.spec_hash = $1 AND NOT j.prepare AND (`+live("j")+`
			OR (j.helper AND j.state = 'failed' AND j.ended_at > now() - make_interval(secs => $2)))`,
		hash, failureMemory.Seconds())
	if err != nil {
		return nil, fromPool(err)
	}
	defer rows.Close()
	taken := map[int]bool{}
	for rows.Next() {
		var start, next int
		var failed bool
		if err := rows.Scan(&start, &next, &failed); err != nil {
			return nil, err
		}
		taken[start/size] = true
		if !failed && next >= 0 {
			taken[next/size] = true
			if (next+1)%size == 0 {
				taken[(next+1)/size] = true
			}
		}
	}
	return taken, rows.Err()
}

// firstMissing is the first segment of [from, to) that is not stored. A chunk
// whose first and last are stored is taken as whole; a dead helper's leaves a
// gap at its end. First and last answers are reused so a chunk check makes at
// most (to - from) opens (at most four for a four-segment chunk).
func (w *Worker) firstMissing(ctx context.Context, hash string, generation, from, to int) (int, bool) {
	if from >= to {
		return 0, false
	}
	if !w.checkStored(ctx, hash, generation, from) {
		return from, true
	}
	last := to - 1
	if last == from {
		return 0, false
	}
	if w.checkStored(ctx, hash, generation, last) {
		return 0, false
	}
	for n := from + 1; n < last; n++ {
		if !w.checkStored(ctx, hash, generation, n) {
			return n, true
		}
	}
	return last, true
}

// tryHelperWith queues a helper that starts at segment start of the chunk. done
// is false if the chunk is taken, so the next may be tried, and true if the
// helper was queued or nothing more should be: no viewer, or no cores to spare.
// noRoom says whether the helper was not queued for want of room. When shared is
// true, the helper is marked shared: a helper for a slow job only needs its
// share of the cost free, as a shared play's partner does. Under the lock that
// serializes every decision to take cores for a helper, as ensureVersion's
// serializes a spec's jobs.
func (w *Worker) tryHelperWith(ctx context.Context, job claimed, chunk, start int, shared bool) (done, noRoom bool, err error) {
	return helperDesk{Pool: w.Pool, Log: w.logger(), Replica: w.ID, QueueTimeout: w.QueueTimeout, ReserveTimeout: w.ReserveTimeout,
		Idle: w.idle(), Chunk: w.chunkSize(), Shared: shared}.try(ctx, job, chunk, start)
}

// helperDesk queues helpers for whoever sees one is wanted: a worker whose job
// runs below HelpBelow, or the replica of a viewer who comes to a stretch no job
// is making (KeepAhead). Both decide under the same locks, by the same room.
type helperDesk struct {
	Pool    *pgxpool.Pool
	Log     *slog.Logger
	Replica string
	// QueueTimeout and ReserveTimeout are zero for the defaults.
	QueueTimeout, ReserveTimeout time.Duration
	Idle                         time.Duration
	Chunk                        int  // Segments in a chunk.
	Shared                       bool // The helper serves a slow job, so it needs only its share free.
}

// try queues a helper that starts at segment start of the chunk for the viewers of
// job's spec: job names the spec and the output version, and its ID is the helper's
// parent in the log, 0 where a viewer's ask queues it and no job does.
func (d helperDesk) try(ctx context.Context, job claimed, chunk, start int) (done, noRoom bool, err error) {
	raw, err := json.Marshal(job.Spec)
	if err != nil {
		return true, false, err
	}
	size := d.Chunk
	var helper int64 // The helper queued, if one was.
	var preempted bool
	var gaveWay []int64 // The helpers stopped for it, of viewers with more film ahead.
	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('helpers', 0)), pg_advisory_xact_lock(hashtextextended($1, 0))", job.Hash); err != nil {
			return err
		}
		var taken, watched bool
		err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1 AND NOT j.prepare AND `+live("j")+`
				AND (j.start_segment / $3 = $2 OR (j.start_segment < $2 * $3 AND j.next_segment >= $2 * $3 - 1 AND j.next_segment < ($2 + 1) * $3)))
			-- A helper that failed in the chunk lately is not tried again until
			-- failureMemory has passed: the viewer's own job makes the chunk.
			OR EXISTS (SELECT 1 FROM transcode_jobs f WHERE f.spec_hash = $1 AND f.helper AND NOT f.prepare AND f.state = 'failed'
				AND f.start_segment / $3 = $2 AND f.ended_at > now() - make_interval(secs => $5)),
			EXISTS (SELECT 1 FROM transcode_viewers v WHERE v.spec_hash = $1 AND NOT v.stopped AND v.last_seen_at > now() - make_interval(secs => $4))`,
			job.Hash, chunk, size, d.Idle.Seconds(), failureMemory.Seconds()).Scan(&taken, &watched)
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
		version := job.outputVersion()
		priced, err := capOf(job.Spec)
		if err != nil {
			return err
		}
		priced.Start = start
		priced.Admitted = job.Admitted
		fits, tookRoom, share, stopped, err := roomForHelper(ctx, tx, orDefault(d.QueueTimeout, queueTimeout), orDefault(d.ReserveTimeout, reserveTimeout), priced, version, d.Shared)
		if err != nil || !fits {
			noRoom = err == nil
			return err
		}
		preempted, gaveWay = tookRoom, stopped
		rowAdmitted, err := marshalAdmittedBasis(job.Admitted)
		if err != nil {
			return err
		}
		// The spec's generation, read under its lock, as ensure's job takes it: the job it helps may be of one the
		// spec has since moved past. The helper carries the job's own output version, never the build constant.
		return tx.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version, cost, memory, scratch, generation, shared, admitted, kind)
			VALUES ($1, $2, 'helper', $3, $3, true, $4, $5, $6, $7, `+currentGeneration("$1")+`, $8, $9::jsonb, $10) RETURNING id`, job.Hash, raw, start, version, job.Spec.Cost(), priced.Memory, priced.Scratch, share, rowAdmitted, jobKindOf(job.Spec)).Scan(&helper)
	})
	if err == nil && preempted {
		Notify(ctx, d.Pool, preemptHint)
	}
	if err == nil && done && !noRoom {
		Notify(ctx, d.Pool, jobHint)
	}
	if err == nil && len(gaveWay) > 0 {
		d.Log.Info("helpers gave way to a viewer with less film ahead", "jobs", gaveWay, "helper", helper, "replica", d.Replica,
			"spec", job.Hash, "item", job.Spec.Item, "output_version", job.outputVersion())
	}
	if err == nil && helper != 0 {
		d.Log.Info("a helper conversion job was queued", "job", helper, "parent", job.ID, "state", "queued", "replica", d.Replica,
			"spec", job.Hash, "item", job.Spec.Item, "start", start, "output_version", job.outputVersion())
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
	err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs j WHERE j.spec_hash = $1 AND j.id <> $2 AND NOT j.prepare AND `+live("j")+`
		AND j.start_segment <= $3 AND $3 < (j.start_segment / $4 + 1) * $4)`, job.Hash, job.ID, next, w.chunkSize()).Scan(&taken)
	if db.IsAway(err) {
		return true, nil // The same ffmpeg goes on; it only does what a helper may also have done.
	}
	return !taken, fromPool(err)
}

// roomForHelper says whether a helper of the spec, cost and price fits on a worker that
// may claim it, with the queued jobs counted as placed. A worker running a job of
// the spec that is not a helper never claims its helper, so it is no room
// for it, nor for the spec's queued helpers. No room is kept for a viewer who has
// not asked: the operator and the autoscaler keep it. Prepare jobs are the
// lowest class (Making rule 6), so when no room is free beside them, a helper
// preempts the prepare job(s) holding the worker(s) needed and reports preempted.
// Where no room is free beside them either, helpers of viewers with a margin more
// film ahead than this spec's give way to it, the deepest first (displace), and
// are returned as gaveWay. Under the helpers lock, so that helpers decided at once
// do not each see the room the others take.
func roomForHelper(ctx context.Context, tx pgx.Tx, queue, reserve time.Duration, helper capJob, version int, shared bool) (fits, preempted, share bool, gaveWay []int64, err error) {
	spec := helper.Spec
	nodes, jobs, err := readCapacity(ctx, tx, capQuery{Filter: "true", Queue: queue, Reserve: reserve, OutputVersion: version})
	if err != nil {
		return false, false, false, nil, err
	}
	barred := map[string]bool{}
	for _, j := range jobs {
		if j.Worker != "" && !j.Helper && j.Spec == spec {
			barred[j.Worker] = true
		}
	}
	wanted := helper
	wanted.Helper = true
	wanted.Prepare = false
	// A play that runs on more than one worker needs only the share of the helper's cost free on its partner, and all
	// of its memory and scratch. A helper for a slow job takes a full-cost place where one is free, and its share
	// where none is, so it can get help before it stalls on a second worker without displacing another helper.
	wanted.Share = sharedSpec(nodes, jobs, helper)
	if _, ok := helperFits(nodes, jobs, wanted, barred, func(capJob) bool { return true }); ok {
		return true, false, wanted.Share, nil, nil
	}
	if shared && !wanted.Share {
		wanted.Share = true
		if _, ok := helperFits(nodes, jobs, wanted, barred, func(capJob) bool { return true }); ok {
			return true, false, true, nil, nil
		}
	}
	used, ok := helperFits(nodes, jobs, wanted, barred, func(j capJob) bool { return !j.Prepare })
	if !ok {
		if gaveWay, used, ok, err = displaceFor(ctx, tx, nodes, jobs, wanted, barred); err != nil || !ok {
			return false, false, false, nil, err
		}
	}
	var prepared []int64
	for _, j := range jobs {
		if j.Worker != "" && j.Prepare && used[j.Worker] {
			prepared = append(prepared, j.ID)
		}
	}
	stopped, err := stopJobs(ctx, tx, prepared, "a helper needed its slot")
	if err != nil {
		return false, false, false, nil, err
	}
	gaveWay, err = stopJobs(ctx, tx, gaveWay, stoppedForNeedier)
	return true, len(stopped)+len(gaveWay) > 0, wanted.Share, gaveWay, err
}

// stopJobs cancels those of ids that are still queued or running, for the reason, and says which it stopped.
func stopJobs(ctx context.Context, tx pgx.Tx, ids []int64, reason string) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `UPDATE transcode_jobs SET state = 'cancelled', error = $2, ended_at = now()
		WHERE id = ANY($1) AND state IN ('queued', 'running') RETURNING id`, ids, reason)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
