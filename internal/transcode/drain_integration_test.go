//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	playback "jellyscale/internal/spec"
)

func scrapeDrainingMetric(t *testing.T, w *Worker) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 128)
	go func() {
		w.Collect(ch)
		close(ch)
	}()
	for m := range ch {
		if m.Desc().String() != drainingDesc.String() {
			continue
		}
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		return pb.GetGauge().GetValue()
	}
	t.Fatal("jellyscale_worker_draining not found")
	return -1
}

// Once a worker calls BeginDrain, its transcode_nodes row flips to
// draining = true while staying alive (seen_at fresh). Admission,
// WorkerAlive, joining, noWorkerError, worker_scale_demand, claimIn, and
// claimSubtitle all exclude it immediately.
func TestWorkerDrainExcludesFromAdmissionDemandAndClaims(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()

	pCtx, stopPresent := context.WithCancel(ctx)
	var media storetest.Cache
	w := &Worker{
		ID:            "drain-check",
		Pool:          r.pool,
		Sources:       &library.Sources{Pool: r.pool, Made: r.sources.Made},
		Segments:      r.segments,
		SegmentsURI:   r.storeURI,
		Scratch:       r.scratch,
		Kernel:        &fakeKernel{cpus: 64},
		Log:           slog.Default(),
		Media:         media.Open,
		Slots:         4,
		MemoryBudget:  64 << 30,
		ScratchBudget: 1 << 40,
		Lease:         10 * time.Second,
		Heartbeat:     200 * time.Millisecond,
		NoSweep:       true,
	}
	w.Hub = &Hub{Pool: r.pool, Log: slog.Default()}
	go w.Hub.Run(pCtx)
	presentDone := make(chan struct{})
	go func() {
		defer close(presentDone)
		w.Present(pCtx, "worker", r.storeURI, 200*time.Millisecond)
	}()
	t.Cleanup(func() {
		stopPresent()
		<-presentDone
	})
	waitFor(t, "worker row registered and locked", 10*time.Second, func() bool {
		return r.locked(w.ID)
	})

	if got := scrapeDrainingMetric(t, w); got != 0 {
		t.Fatalf("jellyscale_worker_draining before drain = %v, want 0", got)
	}

	// Queue one transcode job and one subtitle job before draining.
	raw, err := json.Marshal(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost)
		VALUES ($1, $2, 'viewer-q', 0, 0, $3, 1)`, r.hash, raw, playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state)
		VALUES ('sub-drain-test', 'track', 'item-1', 'src-1', 1, 'queued')`); err != nil {
		t.Fatal(err)
	}

	// Sanity check: before drain, readNodes sees w and WorkerAlive is true.
	nodes, err := readNodes(ctx, r.pool, capQuery{Filter: "true", Queue: queueTimeout})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) == 0 {
		t.Fatal("expected worker node visible before drain")
	}
	if alive, err := WorkerAlive(ctx, r.pool); err != nil || !alive {
		t.Fatalf("WorkerAlive before drain = %v, %v; want true", alive, err)
	}

	// Begin drain.
	if err := w.BeginDrain(ctx); err != nil {
		t.Fatalf("BeginDrain: %v", err)
	}
	if got := scrapeDrainingMetric(t, w); got != 1 {
		t.Fatalf("jellyscale_worker_draining after drain = %v, want 1", got)
	}

	// Row remains present and draining = true.
	var draining bool
	var seenFresh bool
	if err := r.pool.QueryRow(ctx, `SELECT draining, seen_at > now() - interval '5 seconds' FROM transcode_nodes WHERE id = $1`, w.ID).Scan(&draining, &seenFresh); err != nil {
		t.Fatal(err)
	}
	if !draining || !seenFresh {
		t.Fatalf("transcode_nodes row draining=%v seenFresh=%v, want true, true", draining, seenFresh)
	}

	// Admission queries exclude the draining worker.
	nodes, err = readNodes(ctx, r.pool, capQuery{Filter: "true", Queue: queueTimeout})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.ID == w.ID {
			t.Fatalf("draining worker %s still returned by readNodes", w.ID)
		}
	}
	if alive, err := WorkerAlive(ctx, r.pool); err != nil || alive {
		t.Fatalf("WorkerAlive with only draining worker = %v, %v; want false", alive, err)
	}
	j := r.jobs(t)
	if err := j.noWorkerError(ctx, playback.OutputVersion); !errors.Is(err, ErrNoWorker) {
		t.Fatalf("noWorkerError = %v, want ErrNoWorker", err)
	}

	// Even direct claim attempts must refuse because registeredIn checks NOT draining.
	if _, ok, err := w.claimIn(ctx, ""); err != nil || ok {
		t.Fatalf("claimIn while draining = ok:%v err:%v, want false, nil", ok, err)
	}
	if _, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || ok {
		t.Fatalf("claimSubtitle while draining = ok:%v err:%v, want false, nil", ok, err)
	}

	// worker_scale_demand excludes draining worker's cores from worker_cores.
	if _, err := r.pool.Exec(ctx, `UPDATE transcode_nodes SET cores = 12 WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, cores, seen_at, draining) VALUES ('healthy-peer', 'worker', 4, now(), false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM transcode_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
		VALUES ('d-hash', '{}', 'viewer', 0, 0, 'running', $1, now() + interval '1 hour', 5)`, w.ID); err != nil {
		t.Fatal(err)
	}
	var desired float64
	if err := r.pool.QueryRow(ctx, `SELECT desired_workers FROM worker_scale_demand`).Scan(&desired); err != nil {
		t.Fatal(err)
	}
	if desired != 4 {
		t.Fatalf("worker_scale_demand desired_workers = %v, want 4", desired)
	}

	// Ensure a draining worker does not appear as joining capacity either.
	if _, err := r.pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, output_version, slots, cores, locked, seen_at, draining)
		VALUES ('joining-drain', 'worker', $1, 0, 0, false, now(), true)`, playback.OutputVersion); err != nil {
		t.Fatal(err)
	}
	if isJoining, err := joining(ctx, r.pool, r.hash, playback.OutputVersion, queueTimeout, false); err != nil || isJoining {
		t.Fatalf("joining with draining row = %v, %v; want false", isJoining, err)
	}
}

// Background prepare jobs cancel promptly on BeginDrain with state='cancelled'
// and without incrementing prepared_renditions.attempts.
func TestWorkerDrainCancelsPrepareJobPromptly(t *testing.T) {
	slowAt(t, "0.5")
	r := newRig(t, nil)
	ctx := context.Background()

	prepSpec := r.spec
	prepSpec.Prepared = true
	prepHash := prepSpec.Hash()
	raw, err := json.Marshal(prepSpec)
	if err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, helper, prepare, cost)
		VALUES ($1, $2, 'prepare', 0, 0, $3, true, true, 1) RETURNING id`, prepHash, raw, playback.OutputVersion).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, attempts)
		VALUES ($1, $2, 1, 10, 0, 0)`, prepHash, prepSpec.Source); err != nil {
		t.Fatal(err)
	}

	acceptCtx, cancelAccept := context.WithCancel(ctx)
	liveCtx, stopLive := context.WithCancel(ctx)
	defer stopLive()
	var media storetest.Cache
	w := &Worker{
		ID:            "prep-drain",
		Pool:          r.pool,
		Sources:       &library.Sources{Pool: r.pool, Made: r.sources.Made},
		Segments:      r.segments,
		SegmentsURI:   r.storeURI,
		Scratch:       r.scratch,
		Kernel:        &fakeKernel{cpus: 64},
		Log:           slog.Default(),
		Media:         media.Open,
		Slots:         4,
		Idle:          time.Minute,
		Lead:          time.Hour,
		MemoryBudget:  64 << 30,
		ScratchBudget: 1 << 40,
		Lease:         10 * time.Second,
		Heartbeat:     200 * time.Millisecond,
		NoSweep:       true,
	}
	w.Hub = &Hub{Pool: r.pool, Log: slog.Default()}
	go w.Hub.Run(liveCtx)
	go w.Present(liveCtx, "worker", r.storeURI, 200*time.Millisecond)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		w.Run(acceptCtx)
	}()
	t.Cleanup(func() {
		cancelAccept()
		stopLive()
		<-runDone
	})

	waitFor(t, "prepare job running on worker", 15*time.Second, func() bool {
		var state string
		_ = r.pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, jobID).Scan(&state)
		return state == "running"
	})

	cancelAccept()
	if err := w.BeginDrain(ctx); err != nil {
		t.Fatal(err)
	}
	drainCtx, cancelDrain := context.WithTimeout(ctx, 10*time.Second)
	defer cancelDrain()
	w.WaitDrain(drainCtx)
	if drainCtx.Err() != nil {
		t.Fatal("prepare job did not cancel promptly on BeginDrain")
	}

	waitFor(t, "prepare job marked cancelled", 10*time.Second, func() bool {
		var state string
		_ = r.pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, jobID).Scan(&state)
		return state == "cancelled"
	})
	var attempts int
	if err := r.pool.QueryRow(ctx, `SELECT attempts FROM prepared_renditions WHERE spec_hash = $1`, prepHash).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 {
		t.Fatalf("prepared_renditions.attempts = %d after drain cancel, want 0", attempts)
	}
}

// Active live viewer playback survives a graceful drain on worker 1 while
// worker 2 is running: worker 1 finishes and uploads its in-progress segment,
// marks its job cancelled for handoff, and worker 2 seamlessly picks up the
// remaining segments with zero errors or missing segments.
func TestWorkerDrainHandsOffLiveViewerPlayback(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()

	makeWorker := func(id string) (*Worker, context.CancelFunc, context.CancelFunc, chan struct{}) {
		acceptCtx, cancelAccept := context.WithCancel(ctx)
		liveCtx, stopLive := context.WithCancel(ctx)
		var media storetest.Cache
		w := &Worker{
			ID:            id,
			Pool:          r.pool,
			Sources:       &library.Sources{Pool: r.pool, Made: r.sources.Made},
			Segments:      r.segments,
			SegmentsURI:   r.storeURI,
			Scratch:       t.TempDir(),
			Kernel:        &fakeKernel{cpus: 64},
			Log:           slog.New(slog.NewTextHandler(os.Stderr, nil)).With("worker", id),
			Media:         media.Open,
			Slots:         2,
			Idle:          time.Minute,
			Lead:          time.Hour,
			MemoryBudget:  64 << 30,
			ScratchBudget: 1 << 40,
			Lease:         10 * time.Second,
			Heartbeat:     200 * time.Millisecond,
			NoSweep:       true,
		}
		w.Hub = &Hub{Pool: r.pool, Log: w.Log}
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); w.Hub.Run(liveCtx) }()
		go func() { defer wg.Done(); w.Present(liveCtx, "worker", r.storeURI, 200*time.Millisecond) }()
		go func() { defer wg.Done(); w.Run(acceptCtx) }()
		go func() { wg.Wait(); close(done) }()
		return w, cancelAccept, stopLive, done
	}

	w1, cancelW1Accept, stopW1Live, w1Done := makeWorker("handoff-w1")
	t.Cleanup(func() {
		cancelW1Accept()
		stopW1Live()
		<-w1Done
	})
	waitFor(t, "worker 1 ready", 10*time.Second, func() bool {
		return r.locked(w1.ID)
	})

	j := r.jobs(t)
	viewer := Viewer{PlaySessionID: "handoff-viewer", DeviceID: "dev-1", UserID: "00000000-0000-0000-0000-000000000001"}
	_, gen, err := j.WatchFirst(ctx, viewer, r.hash, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Fetch segment 0 so worker 1 owns the active live job and has started encoding.
	seg0, err := j.PlanSegment(ctx, r.spec, r.hash, gen, playback.OutputVersion, viewer, 0, 0)
	if err != nil {
		t.Fatalf("segment 0: %v", err)
	}
	seg0.Close()

	// Start worker 2 before draining worker 1 (matching RollingUpdate surge).
	w2, cancelW2Accept, stopW2Live, w2Done := makeWorker("handoff-w2")
	t.Cleanup(func() {
		cancelW2Accept()
		stopW2Live()
		<-w2Done
	})
	waitFor(t, "worker 2 ready", 10*time.Second, func() bool {
		return r.locked(w2.ID)
	})

	// Drain worker 1 cleanly while playback continues.
	cancelW1Accept()
	if err := w1.BeginDrain(ctx); err != nil {
		t.Fatalf("w1 BeginDrain: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		w1.WaitDrain(dctx)
		stopW1Live()
	}()

	// Viewer fetches consecutive segments 1..3 seamlessly across the handoff.
	for n := 1; n <= 3; n++ {
		if _, gen, err = j.WatchFirst(ctx, viewer, r.hash, n); err != nil {
			t.Fatalf("WatchFirst segment %d: %v", n, err)
		}
		seg, err := j.PlanSegment(ctx, r.spec, r.hash, gen, playback.OutputVersion, viewer, n, n)
		if err != nil {
			t.Fatalf("segment %d failed across worker handoff: %v", n, err)
		}
		seg.Close()
	}

	select {
	case <-drainDone:
	case <-time.After(25 * time.Second):
		t.Fatal("worker 1 did not finish draining")
	}

	// Verify no job ended in state='failed'.
	var failed int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'failed'`, r.hash).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != 0 {
		t.Fatalf("found %d failed transcode jobs during graceful handoff, want 0", failed)
	}
	// Verify every segment 0..3 is stored and non-empty.
	for n := 0; n <= 3; n++ {
		info, err := r.segments.Stat(ctx, pieceKey(r.hash, gen, n))
		if err != nil || info.Size == 0 {
			t.Fatalf("segment %d missing or empty after handoff: info=%+v err=%v", n, info, err)
		}
	}
}

// When BeginDrain runs while a live burn-in viewer job is still awaiting
// subtitle extraction before ffmpeg launches, the job cancels promptly with
// state='cancelled' instead of failing with ErrNoSubtitleWorker and poisoning
// failureMemory.
func TestWorkerDrainCancelsLiveSubtitleSetupWithoutFailing(t *testing.T) {
	r := newRig(t, nil)
	r.useBurnFilm(t)
	ctx := context.Background()

	index := 2
	r.spec.Subtitle = &index
	r.hash = r.spec.Hash()
	j := r.jobs(t)
	viewer := Viewer{PlaySessionID: "burn-viewer", DeviceID: "dev-1", UserID: "00000000-0000-0000-0000-000000000001"}
	if _, _, err := j.WatchFirst(ctx, viewer, r.hash, 0); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := r.pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, cost)
		VALUES ($1, $2, 'burn-viewer', 0, 0, $3, 1) RETURNING id`, r.hash, raw, playback.OutputVersion).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	acceptCtx, cancelAccept := context.WithCancel(ctx)
	liveCtx, stopLive := context.WithCancel(ctx)
	defer stopLive()
	var media storetest.Cache
	w := &Worker{
		ID:            "burn-drain",
		Pool:          r.pool,
		Sources:       &library.Sources{Pool: r.pool, Made: r.sources.Made},
		Segments:      r.segments,
		SegmentsURI:   r.storeURI,
		Scratch:       t.TempDir(),
		Kernel:        &fakeKernel{cpus: 64},
		Log:           slog.Default(),
		Media:         media.Open,
		Slots:         4,
		Idle:          time.Minute,
		Lead:          time.Hour,
		MemoryBudget:  64 << 30,
		ScratchBudget: 1 << 40,
		Lease:         10 * time.Second,
		Heartbeat:     200 * time.Millisecond,
		NoSweep:       true,
	}
	w.Hub = &Hub{Pool: r.pool, Log: slog.Default()}
	go w.Hub.Run(liveCtx)
	go w.Present(liveCtx, "worker", r.storeURI, 200*time.Millisecond)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		w.Run(acceptCtx)
	}()
	t.Cleanup(func() {
		cancelAccept()
		stopLive()
		<-runDone
	})

	// Wait until the live job has claimed and queued its subtitle extraction
	// (no RunSubtitles is running, so it stays parked in extractSubtitle).
	waitFor(t, "live job awaiting subtitle extraction", 15*time.Second, func() bool {
		var jobState string
		var subs int
		_ = r.pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, jobID).Scan(&jobState)
		_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE state = 'queued'`).Scan(&subs)
		return jobState == "running" && subs > 0
	})

	cancelAccept()
	if err := w.BeginDrain(ctx); err != nil {
		t.Fatal(err)
	}
	drainCtx, cancelDrain := context.WithTimeout(ctx, 10*time.Second)
	defer cancelDrain()
	w.WaitDrain(drainCtx)
	if drainCtx.Err() != nil {
		t.Fatal("live job stuck in subtitle setup did not cancel promptly on BeginDrain")
	}

	var state, reason string
	if err := r.pool.QueryRow(ctx, `SELECT state, COALESCE(error, '') FROM transcode_jobs WHERE id = $1`, jobID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || !strings.Contains(reason, "worker is draining") {
		t.Fatalf("job state = %q (error=%q), want cancelled with draining reason", state, reason)
	}
}
