package transcode

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// What a worker's row doubts of its own capacity, and what answers each doubt: a start nothing has proven until its
// jobs' CPU supports it, and a 4K tone map its start-up rehearsal could not keep until a real one does.

func doubtingWorker(kernel *fakeKernel) *Worker {
	// Extracting is process-wide, so another test's tool would void the samples.
	return &Worker{Kernel: kernel, Extracting: notExtracting, Segments: resettingStore{}, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
}

// quotaKernel is a worker with a CPU quota of cpus that its jobs do not saturate.
func quotaKernel(cpus float64) *fakeKernel {
	return &fakeKernel{cpus: cpus, bound: boundQuota, demand: 0.25, cpu: map[int]float64{}}
}

// working samples n beats of one 4K tone map made at four times real time, whose ffmpeg spends cpuPerFilm CPU-seconds
// per film-second.
func working(w *Worker, kernel *fakeKernel, n int, cpuPerFilm float64) {
	at := learnEpoch
	for i := range n {
		at = at.Add(sampleEvery)
		now, active := at, float64(i+1)*sampleEvery.Seconds()
		film := 4 * active
		w.live = map[int64]liveJob{1: {cost: 3.6, class: "live-tonemap-4k", progress: &progress{
			now: func() time.Time { return now }, began: now.Add(-time.Duration(active * float64(time.Second))),
			firstAt: now.Add(-time.Hour), samples: []sample{{0, 0}, {film, active}}, ffmpegPID: 7,
		}}}
		kernel.mu.Lock()
		kernel.cpu[7] = film * cpuPerFilm
		kernel.mu.Unlock()
		w.sampleCapacity(context.Background(), now)
	}
}

func TestAFreshWorkerIsHeldToOneDearestJobUntilItsJobsCPUSupportsMore(t *testing.T) {
	cases := []struct {
		name       string
		cpuPerFilm float64
		held       float64 // 0 once the hold is gone.
	}{
		{"jobs that cost their price release it", 3.6, 0},
		{"jobs that cost twice their price raise it to what they support", 7.2, 8},
		{"jobs that cost four times their price leave it", 16, dearestRow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kernel := quotaKernel(16)
			w := doubtingWorker(kernel)
			if got := w.heldClassCores()["unconfirmed"]; got != dearestRow {
				t.Fatalf("a fresh worker's row holds it at %v, want %v", got, dearestRow)
			}
			working(w, kernel, 6, c.cpuPerFilm)
			wantNear(t, "the hold after its samples", w.classFigures()["unconfirmed"], c.held, 1e-9)
		})
	}
}

func TestSamplesBesideAnExtractionNeverReleaseTheHold(t *testing.T) {
	kernel := quotaKernel(16)
	w := doubtingWorker(kernel)
	w.Extracting = func(time.Duration) bool { return true }
	w.heldClassCores()
	working(w, kernel, 6, 3.6)
	wantNear(t, "the hold after samples beside an extraction", w.classFigures()["unconfirmed"], dearestRow, 1e-9)
}

func TestTheHoldCountsNoMoreCPUsThanTheStartDid(t *testing.T) {
	// A request of 8 with no limit on 16 processors starts at 8. Films that cost 1.6 times their price show those 8 are
	// worth 5 cores, not that the 16 are worth 10.
	t.Setenv(cpuRequestEnv, "8000")
	kernel := &fakeKernel{cpus: 16, demand: 0.25, cpu: map[int]float64{}}
	w := doubtingWorker(kernel)
	if got := w.heldClassCores()["unconfirmed"]; got != dearestRow {
		t.Fatalf("a fresh worker's row holds it at %v, want %v", got, dearestRow)
	}
	working(w, kernel, 6, 3.6*1.6)
	wantNear(t, "the hold after its samples", w.classFigures()["unconfirmed"], 5, 1e-9)
}

func TestTheHoldOfAnUnboundedWorkerCountsOnlyTheHalfItStartedWith(t *testing.T) {
	// Nothing bounds it, so it starts at half of 32 processors. Films that cost twice their price show those 16 are worth
	// 8 cores, not that the 32 are worth 16.
	kernel := &fakeKernel{cpus: 32, demand: 0.25, cpu: map[int]float64{}}
	w := doubtingWorker(kernel)
	if got := w.heldClassCores()["unconfirmed"]; got != dearestRow {
		t.Fatalf("a fresh worker's row holds it at %v, want %v", got, dearestRow)
	}
	working(w, kernel, 6, 7.2)
	wantNear(t, "the hold after its samples", w.classFigures()["unconfirmed"], 8, 1e-9)
}

func TestARehearsalItsCallerCutOffIsNoReading(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	if speed, err := rehearse(expired, 4, time.Second); err == nil {
		t.Errorf("a rehearsal cut off before it ran read %v times real time", speed)
	}
}

func TestARestartedWorkerIsHeldAgain(t *testing.T) {
	kernel := quotaKernel(16)
	before := doubtingWorker(kernel)
	before.heldClassCores()
	working(before, kernel, 6, 3.6)
	if got, held := before.classFigures()["unconfirmed"]; held {
		t.Fatalf("still held at %v after its jobs supported its start", got)
	}
	if got := doubtingWorker(kernel).heldClassCores()["unconfirmed"]; got != dearestRow {
		t.Errorf("the restarted worker's row holds it at %v, want %v", got, dearestRow)
	}
}

func TestAStartTheHoldCannotCapIsNotDoubted(t *testing.T) {
	// The control: with nothing configured, the machine configured below is held.
	if _, held := doubtingWorker(quotaKernel(16)).heldClassCores()["unconfirmed"]; !held {
		t.Error("a 16-CPU worker with nothing configured is not held")
	}
	configured := doubtingWorker(quotaKernel(16))
	configured.Cores = 8
	small := doubtingWorker(quotaKernel(4)) // Its start holds one dearest job and no more.
	for name, w := range map[string]*Worker{"a configured capacity": configured, "a start of 4 cores": small} {
		if got, held := w.heldClassCores()["unconfirmed"]; held {
			t.Errorf("%s is held at %v", name, got)
		}
	}
}

func TestAProbeWithNoSiblingToPinIsReadAsAFullerCPU(t *testing.T) {
	// The same reading pinned beside a sibling stands: a lone thread had the whole core.
	for how, want := range map[string]float64{probePinnedOne: 4 * probeReference / (0.578 * 1.2), probePinnedPair: 4} {
		kernel := quotaKernel(4)
		kernel.probe, kernel.probeHow = 0.578, how
		cores, _ := doubtingWorker(kernel).heldCapacity()
		wantNear(t, "a 4-CPU worker's start, probed "+how, cores, want, 1e-9)
	}
}

func TestAWorkerSaysItsRehearsalOnlyWhileItCouldRefuseAPlay(t *testing.T) {
	cases := []struct {
		name  string
		speed float64
		err   error
		cores float64
		want  float64 // 0 when the row says nothing.
	}{
		{"a slow synthetic tone map", 1.5, nil, 0, 0.9},
		{"a fast one", 3, nil, 0, 0},
		{"one that failed", 1.5, errors.New("no zscale"), 0, 0},
		{"a configured capacity", 1.5, nil, 2, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kernel := quotaKernel(4)
			kernel.rehearse, kernel.rehearseErr = c.speed, c.err
			var log bytes.Buffer
			w := probedWorker(kernel, &log)
			w.Cores = c.cores
			if got := w.heldClassCores()["rehearsal"]; got < c.want-1e-9 || got > c.want+1e-9 {
				t.Errorf("the row says %v, want %v", got, c.want)
			}
			if c.err != nil && !strings.Contains(log.String(), "rehearsal failed") {
				t.Errorf("the failed rehearsal is not in the log: %s", log.String())
			}
		})
	}
}

func TestARehearsalGivesWayToWhatTheWorkersJobsShow(t *testing.T) {
	cases := []struct {
		name  string
		speed float64 // The 4K tone maps'.
		cpu   float64 // The CPU they wanted of 4.
	}{
		{"jobs that could not keep up", 0.8, 6},
		{"jobs that kept well ahead", 1.5, 0.25},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kernel := quotaKernel(4)
			kernel.rehearse, kernel.demand = 1.5, c.cpu
			w := doubtingWorker(kernel)
			if _, said := w.heldClassCores()["rehearsal"]; !said {
				t.Fatal("the row says nothing of a slow rehearsal")
			}
			at := learnEpoch
			feedLearning(w, &at, samplesToLower, learningJobSpec{3.6, c.speed, "live-tonemap-4k"})
			if got, said := w.classFigures()["rehearsal"]; said {
				t.Errorf("the row still says %v", got)
			}
		})
	}
}

func TestAnIdleWorkerKeepsItsFastestRehearsal(t *testing.T) {
	kernel := quotaKernel(4)
	kernel.rehearse = 1
	w := doubtingWorker(kernel)
	if got := w.heldClassCores()["rehearsal"]; got != 0.6 {
		t.Fatalf("the row says %v, want 0.6", got)
	}
	for i, speed := range []float64{1.5, 1.2} {
		kernel.mu.Lock()
		kernel.rehearse = speed
		kernel.mu.Unlock()
		w.reprobe(context.Background(), time.Now().Add(time.Duration(i+1)*2*reprobeEvery), func(time.Duration) bool { return false })
		if got := w.classFigures()["rehearsal"]; got < 0.9-1e-9 || got > 0.9+1e-9 {
			t.Errorf("after rehearsing %v the row says %v, want 0.9, the fastest", speed, got)
		}
	}
}
