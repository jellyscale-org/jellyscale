//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func readClassCores(t *testing.T, r *rig, id string) map[string]float64 {
	t.Helper()
	var raw []byte
	if err := r.pool.QueryRow(context.Background(), "SELECT class_cores FROM transcode_nodes WHERE id = $1", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var classes map[string]float64
	if err := json.Unmarshal(raw, &classes); err != nil {
		t.Fatal(err)
	}
	return classes
}

func TestUnconfirmedStartupRehearsalRecoversWithoutWaitingAnHour(t *testing.T) {
	r := newRig(t, nil)
	kernel := &fakeKernel{cpus: 8, bound: boundQuota, demand: 0.25, rehearse: 0.58 / rehearsalToFilm}
	w, _ := r.learner(t, kernel, func(worker *Worker) {
		worker.Heartbeat = 50 * time.Millisecond
		worker.CapacityWriteEvery = 10 * time.Millisecond
		worker.ReprobeConfirmEvery = 100 * time.Millisecond
		worker.ReprobeEvery = time.Hour
	})

	// Initial registration carries the restricting rehearsal and marks it unconfirmed.
	waitFor(t, "worker registers with unconfirmed rehearsal", learnHang, func() bool {
		if r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = $1", w.ID) != 1 {
			return false
		}
		classes := readClassCores(t, r, w.ID)
		return classes[rehearsalUnconfirmedKey] == 1 && math.Abs(classes[rehearsalKey]-0.58) < 1e-6
	})

	// While unconfirmed, LookAt returns NoWorkerHoldsIt with UnconfirmedRehearsal=true.
	j := r.jobs(t)
	spec := hdr4KReencodeSpec(1)
	verdict, err := j.LookAt(context.Background(), spec, 0, r.user, psid(1))
	if err != nil {
		t.Fatalf("LookAt: %v", err)
	}
	if verdict.Reason != playback.NoWorkerHoldsIt || !verdict.UnconfirmedRehearsal {
		t.Fatalf("unconfirmed LookAt = %+v, want Reason=%s UnconfirmedRehearsal=true", verdict, playback.NoWorkerHoldsIt)
	}

	// Simulate startup contention settling to 0.753x (admitted on a pair) or >=1.0x (admitted solo).
	kernel.mu.Lock()
	kernel.rehearse = 1.1 / rehearsalToFilm
	kernel.mu.Unlock()

	// Within the short confirmation interval, the worker re-rehearses and publishes the cleared state.
	waitFor(t, "worker confirms settled rehearsal", learnHang, func() bool {
		classes := readClassCores(t, r, w.ID)
		_, stillRestricted := classes[rehearsalKey]
		_, stillUnconfirmed := classes[rehearsalUnconfirmedKey]
		return !stillRestricted && !stillUnconfirmed
	})

	verdict, err = j.LookAt(context.Background(), spec, 0, r.user, psid(2))
	if err != nil {
		t.Fatalf("LookAt after recovery: %v", err)
	}
	if verdict.Reason != "" || verdict.How != AdmittedOnOneWorker {
		t.Fatalf("recovered LookAt = %+v, want admitted on one worker", verdict)
	}
}

func TestConfirmedSlowRehearsalAndShortBudgetsRefuseImmediately(t *testing.T) {
	t.Run("confirmed slow startup rehearsal returns UnconfirmedRehearsal=false", func(t *testing.T) {
		r := newRig(t, nil)
		kernel := &fakeKernel{cpus: 8, bound: boundQuota, demand: 0.25, rehearse: 0.58 / rehearsalToFilm}
		w, _ := r.learner(t, kernel, func(worker *Worker) {
			worker.Heartbeat = 50 * time.Millisecond
			worker.CapacityWriteEvery = 10 * time.Millisecond
			worker.ReprobeConfirmEvery = 100 * time.Millisecond
			worker.ReprobeEvery = time.Hour
		})
		waitFor(t, "worker confirms still-slow rehearsal", learnHang, func() bool {
			if r.count(t, "SELECT count(*) FROM transcode_nodes WHERE id = $1", w.ID) != 1 {
				return false
			}
			classes := readClassCores(t, r, w.ID)
			_, stillUnconfirmed := classes[rehearsalUnconfirmedKey]
			return !stillUnconfirmed && math.Abs(classes[rehearsalKey]-0.58) < 1e-6
		})
		verdict, err := r.jobs(t).LookAt(context.Background(), hdr4KReencodeSpec(1), 0, r.user, psid(1))
		if err != nil {
			t.Fatalf("LookAt: %v", err)
		}
		if verdict.Reason != playback.NoWorkerHoldsIt || verdict.UnconfirmedRehearsal {
			t.Fatalf("confirmed slow LookAt = %+v, want Reason=%s UnconfirmedRehearsal=false", verdict, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("insufficient cores refuses immediately despite unconfirmed rehearsal", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "small", 2, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET class_cores = '{"rehearsal": 0.58, "rehearsal_unconfirmed": 1}'::jsonb WHERE id = 'small'`)
		verdict, err := r.jobs(t).LookAt(context.Background(), hdr4KReencodeSpec(1), 0, r.user, psid(1))
		if err != nil {
			t.Fatalf("LookAt: %v", err)
		}
		if verdict.Reason != playback.NoWorkerHoldsIt || verdict.UnconfirmedRehearsal {
			t.Fatalf("small worker LookAt = %+v, want Reason=%s UnconfirmedRehearsal=false", verdict, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("insufficient memory refuses immediately despite unconfirmed rehearsal", func(t *testing.T) {
		r := newRig(t, nil)
		r.addNode(t, "lowmem", 8, playback.OutputVersion)
		r.exec(t, `UPDATE transcode_nodes SET memory_budget = 104857600, class_cores = '{"rehearsal": 0.58, "rehearsal_unconfirmed": 1}'::jsonb WHERE id = 'lowmem'`)
		verdict, err := r.jobs(t).LookAt(context.Background(), hdr4KReencodeSpec(1), 0, r.user, psid(1))
		if err != nil {
			t.Fatalf("LookAt: %v", err)
		}
		if verdict.Reason != playback.NoWorkerHasTheMemory || verdict.UnconfirmedRehearsal {
			t.Fatalf("lowmem worker LookAt = %+v, want Reason=%s UnconfirmedRehearsal=false", verdict, playback.NoWorkerHasTheMemory)
		}
	})
}

func TestUntestedReprobeLowersStartCoresWhileLearnedRetainsIt(t *testing.T) {
	t.Run("untested declared worker updates start_cores alongside cores", func(t *testing.T) {
		const startProbe = 0.53 * 3.0 / 2.635
		const slowProbe = 0.53 * 3.0 / 2.569
		t.Setenv(cpuRequestEnv, "3000")
		r := newRig(t, nil)
		kernel := &fakeKernel{cpus: 8, bound: boundQuota, probe: startProbe, demand: 0.25, rehearse: 3.0}
		w, _ := r.learner(t, kernel, func(worker *Worker) {
			worker.Heartbeat = 50 * time.Millisecond
			worker.CapacityWriteEvery = 10 * time.Millisecond
			worker.ReprobeEvery = 100 * time.Millisecond
			worker.ReprobeConfirmEvery = 100 * time.Millisecond
		})
		waitFor(t, "declared worker registers at 2.635", learnHang, func() bool {
			var cores, startCores float64
			err := r.pool.QueryRow(context.Background(), "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores)
			return err == nil && math.Abs(cores-2.635) < 1e-3 && math.Abs(startCores-2.635) < 1e-3
		})

		kernel.mu.Lock()
		kernel.probe = slowProbe
		kernel.mu.Unlock()
		// Wait until cores drops to 2.569 (untested idle reprobe has published).
		waitFor(t, "slower idle reprobe lowers cores to 2.569", learnHang, func() bool {
			var cores float64
			err := r.pool.QueryRow(context.Background(), "SELECT cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores)
			return err == nil && math.Abs(cores-2.569) < 1e-3
		})
		var cores, startCores float64
		if err := r.pool.QueryRow(context.Background(), "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores); err != nil {
			t.Fatal(err)
		}
		if math.Abs(startCores-2.569) >= 1e-3 {
			t.Fatalf("untested reprobe left start_cores=%.6f (cores=%.6f), want start_cores=2.569", startCores, cores)
		}
		node := capNode{ID: w.ID, Cores: cores, Start: startCores}
		if got := node.admits("live-tonemap-4k"); math.Abs(got-cores) > 1e-9 {
			t.Fatalf("admits() after untested reprobe drop = %.6f (cores=%.6f, start=%.6f), want %.6f with no deadBand bump", got, cores, startCores, cores)
		}
	})

	t.Run("learned worker keeps GREATEST(start_cores, new_start) on reprobe", func(t *testing.T) {
		r := newRig(t, nil)
		kernel := &fakeKernel{cpus: 8, bound: boundQuota, probe: 0.53, demand: 0.25, rehearse: 3.0}
		w, _ := r.learner(t, kernel, func(worker *Worker) {
			worker.Heartbeat = time.Hour
			worker.CapacityWriteEvery = 10 * time.Millisecond
		})
		waitFor(t, "worker registers with start_cores=8", learnHang, func() bool {
			cores, _, _, found := r.nodeRow(t, w.ID)
			return found && math.Abs(cores-8) < 1e-6
		})
		ctx := t.Context()
		t0 := time.Now().Add(-2 * time.Minute)
		w.capacity.mu.Lock()
		w.capacity.wroteAt = t0
		w.capacity.mu.Unlock()
		// Mark estimator as moved (sourceLearned) with a lower start from an unsettled lowering.
		w.capacity.estimator.moved = true
		w.capacity.estimator.figure = 5.0
		w.capacity.estimator.start = 6.0
		if got := w.capacity.estimator.Source(); got != sourceLearned {
			t.Fatalf("estimator.Source() = %q, want %q", got, sourceLearned)
		}
		w.publishCapacityWith(ctx, t0.Add(time.Minute), true)
		var cores, startCores float64
		if err := r.pool.QueryRow(ctx, "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores); err != nil {
			t.Fatal(err)
		}
		if math.Abs(cores-5.0) > 1e-6 || math.Abs(startCores-8.0) > 1e-6 {
			t.Fatalf("learned worker row = (cores=%v, start_cores=%v), want (5.0, 8.0)", cores, startCores)
		}
		// A higher start raises start_cores via GREATEST.
		w.capacity.estimator.start = 9.0
		w.publishCapacityWith(ctx, t0.Add(2*time.Minute), true)
		if err := r.pool.QueryRow(ctx, "SELECT start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&startCores); err != nil {
			t.Fatal(err)
		}
		if math.Abs(startCores-9.0) > 1e-6 {
			t.Fatalf("learned worker start_cores after raise = %v, want 9.0", startCores)
		}
	})

	t.Run("settled unmoved assumed worker keeps start_cores above lower reprobe", func(t *testing.T) {
		r := newRig(t, nil)
		kernel := &fakeKernel{cpus: 8, bound: boundQuota, probe: 0.53, demand: 0.25, rehearse: 3.0}
		w, _ := r.learner(t, kernel, func(worker *Worker) {
			worker.Heartbeat = time.Hour
			worker.CapacityWriteEvery = 10 * time.Millisecond
		})
		waitFor(t, "worker registers with start_cores=8", learnHang, func() bool {
			cores, _, _, found := r.nodeRow(t, w.ID)
			return found && math.Abs(cores-8) < 1e-6
		})
		ctx := t.Context()
		t0 := time.Now().Add(-2 * time.Minute)
		w.capacity.mu.Lock()
		w.capacity.wroteAt = t0
		w.capacity.mu.Unlock()
		// Simulate a settled, unmoved assumed worker whose first successful
		// reprobe after a failed start-up probe reports a lower start (2.5)
		// while figure stays 4.0.
		r.exec(t, "UPDATE transcode_nodes SET cores = 4.0, start_cores = 4.0 WHERE id = $1", w.ID)
		w.capacity.estimator.source = sourceAssumed
		w.capacity.estimator.moved = false
		w.capacity.estimator.settled = true
		w.capacity.estimator.figure = 4.0
		w.capacity.estimator.start = 2.5
		if got := w.capacity.estimator.Source(); got != sourceAssumed {
			t.Fatalf("estimator.Source() = %q, want %q", got, sourceAssumed)
		}
		w.publishCapacityWith(ctx, t0.Add(time.Minute), true)
		var cores, startCores float64
		if err := r.pool.QueryRow(ctx, "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores); err != nil {
			t.Fatal(err)
		}
		if math.Abs(cores-4.0) > 1e-6 || math.Abs(startCores-4.0) > 1e-6 {
			t.Fatalf("settled unmoved assumed worker row = (cores=%v, start_cores=%v), want (4.0, 4.0)", cores, startCores)
		}
		node := capNode{ID: w.ID, Cores: cores, Start: startCores}
		if got := node.admits("live-tonemap-4k"); math.Abs(got-4.0) > 1e-9 {
			t.Fatalf("admits() = %.6f, want 4.0 with no deadBand bump", got)
		}
	})
}
