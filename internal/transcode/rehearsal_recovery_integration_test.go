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

func TestSlowerReprobeNeverLowersStartCores(t *testing.T) {
	r := newRig(t, nil)
	kernel := &fakeKernel{cpus: 8, bound: boundQuota, probe: 0.53, demand: 0.25, rehearse: 3.0}
	w, _ := r.learner(t, kernel, func(worker *Worker) {
		worker.Heartbeat = 50 * time.Millisecond
		worker.CapacityWriteEvery = 10 * time.Millisecond
		worker.ReprobeEvery = 100 * time.Millisecond
	})
	waitFor(t, "worker registers with start_cores=8", learnHang, func() bool {
		cores, _, _, found := r.nodeRow(t, w.ID)
		return found && math.Abs(cores-8) < 1e-6
	})

	// A slower idle probe lowers cores to 4 (8 * 0.53 / 1.06), but must never lower start_cores.
	kernel.mu.Lock()
	kernel.probe = 1.06
	kernel.mu.Unlock()
	waitFor(t, "slower reprobe lowers cores while keeping start_cores", learnHang, func() bool {
		var cores, startCores float64
		err := r.pool.QueryRow(context.Background(), "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores)
		return err == nil && math.Abs(cores-4) < 1e-6 && math.Abs(startCores-8) < 1e-6
	})

	// A faster reading restores cores back to 8 without lowering start_cores.
	kernel.mu.Lock()
	kernel.probe = 0.53
	kernel.mu.Unlock()
	waitFor(t, "faster reprobe restores cores with start_cores preserved", learnHang, func() bool {
		var cores, startCores float64
		err := r.pool.QueryRow(context.Background(), "SELECT cores::float8, start_cores::float8 FROM transcode_nodes WHERE id = $1", w.ID).Scan(&cores, &startCores)
		return err == nil && math.Abs(cores-8) < 1e-6 && math.Abs(startCores-8) < 1e-6
	})
}
