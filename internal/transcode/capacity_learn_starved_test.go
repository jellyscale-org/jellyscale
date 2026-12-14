package transcode

import (
	"testing"
	"time"
)

// A worker with no CPU quota may use every processor, so its ffmpeg never wants 0.9 of them and the demand alone never
// shows a slow CPU. A slow job then counts when its own busiest thread was runnable for at least half the window (on a
// CPU plus on a run queue): a job that waits on its input or store is blocked, not runnable. Measured on ffmpeg 9.1 x264:
// input-paced jobs 0.06 to 0.10, starved or slow-CPU jobs 0.70 to 1.0. A worker with a quota keeps the demand alone.

// threadJob is a running job whose busiest thread was runnable for busiest of the window.
func threadJob(price, speed, busiest float64) learnJob {
	return learnJob{Price: price, Speed: speed, Age: time.Hour, Busiest: busiest}
}

// unlimited is a sample of a worker with no CPU quota on cpus processors whose ffmpeg wanted demand CPUs.
func unlimited(cpus, demand float64, jobs ...learnJob) func(time.Time) learnSample {
	return func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: cpus, Demand: demand, Jobs: jobs}
	}
}

func quota(cpus, demand float64, jobs ...learnJob) func(time.Time) learnSample {
	return func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: cpus, Quota: true, Demand: demand, Jobs: jobs}
	}
}

// feedSteady feeds n samples and fails at the first that moves the figure from want.
func feedSteady(t *testing.T, tl *sampleRun, n int, make func(time.Time) learnSample, want float64, what string) {
	t.Helper()
	for i := range n {
		tl.feed(1, make)
		if got := tl.e.Figure(); got != want {
			t.Fatalf("%s: sample %d moved the figure from %v to %v", what, i+1, want, got)
		}
	}
}

// A slow 3.2 job that wants 11 of 32 unlimited CPUs, and one that wants 3.2 of 12, each with a busy thread: the demand
// knee (28.8 and 10.8) voids both, the jobs' own threads show the CPU slows them, and the figure falls.
func TestAnUnlimitedWorkerLowersFromASlowJobsOwnBusyThread(t *testing.T) {
	big := newSampleRun(16)
	big.feed(7, unlimited(32, 11, threadJob(3.2, 0.9, 0.9)))
	wantNear(t, "32 unlimited CPUs, to the floor of a quarter of 16", big.e.Figure(), 4, 1e-9)
	if got := big.e.Evidence(); got != evidenceStarved {
		t.Errorf("evidence %q, want %q", got, evidenceStarved)
	}

	home := newSampleRun(6)
	home.feed(6, unlimited(12, 3.2, threadJob(3.2, 1.0, 0.95)))
	if got := home.e.Figure(); got != 6 {
		t.Fatalf("the figure moved to %v after six samples; it takes seven", got)
	}
	home.feed(1, unlimited(12, 3.2, threadJob(3.2, 1.0, 0.95)))
	wantNear(t, "12 unlimited CPUs", home.e.Figure(), 3.2*1.0/1.2, 1e-9)
}

// Store-bound jobs are blocked, so no thread of theirs is runnable for half the window, and nothing they show lowers. The
// demands are above what the held figure would be at 0.9 (5.4 of 6, 7.2 of 8) and below 0.9 of the allotment: a knee on
// the held figure lowered each of these.
func TestStoreBoundJobsOnAnUnlimitedWorkerNeverLowerIt(t *testing.T) {
	three := newSampleRun(6)
	if void := three.feed(1, unlimited(12, 9, threadJob(2, 0.5, 0.06), threadJob(2, 0.4, 0.08), threadJob(1.6, 0.6, 0.1))); void != voidNotCPUBound {
		t.Errorf("three store-bound jobs: void %q, want %q", void, voidNotCPUBound)
	}
	feedSteady(t, three, 60, unlimited(12, 9, threadJob(2, 0.5, 0.06), threadJob(2, 0.4, 0.08), threadJob(1.6, 0.6, 0.1)), 6, "three store-bound jobs")

	// A fast, busy job beside a store-bound one, coming and going: the slow job's own threads are idle, so each mixed sample
	// is void, and the fast one alone holds no more than its price. The figure neither falls nor swings back.
	mixed := newSampleRun(6)
	for range 5 {
		feedSteady(t, mixed, 10, unlimited(12, 10, threadJob(3.2, 2.5, 0.9), threadJob(2, 0.5, 0.08)), 6, "a fast job beside a store-bound one")
		feedSteady(t, mixed, 10, unlimited(12, 9, threadJob(3.2, 2.5, 0.9)), 6, "the fast job alone")
	}

	// A staged load on 16 CPUs: one store-bound job, then two beside a fast busy one, then three.
	staged := newSampleRun(8)
	for range 3 {
		feedSteady(t, staged, 20, unlimited(16, 8, threadJob(3.2, 0.4, 0.07)), 8, "one store-bound job")
		feedSteady(t, staged, 20, unlimited(16, 14, threadJob(2, 0.5, 0.09), threadJob(2, 0.3, 0.06), threadJob(1.6, 3, 0.8)), 8, "two store-bound jobs beside a fast one")
		feedSteady(t, staged, 20, unlimited(16, 10, threadJob(2, 0.3, 0.05), threadJob(2, 0.3, 0.05), threadJob(2, 0.3, 0.05)), 8, "three store-bound jobs")
	}
}

// Every slow job must show it: one busy slow job beside a slow one whose threads were not read (Busiest 0) is void.
func TestASlowJobWithoutItsThreadsReadNeverLowers(t *testing.T) {
	unread := newSampleRun(6)
	if void := unread.feed(30, unlimited(12, 3, threadJob(3.2, 0.8, 0))); void != voidNotCPUBound {
		t.Errorf("a slow job whose threads were not read: void %q, want %q", void, voidNotCPUBound)
	}
	feedSteady(t, unread, 30, unlimited(12, 4, threadJob(2, 0.8, 0.95), threadJob(2, 0.8, 0)), 6, "a busy slow job beside an unread one")
}

// A worker with a quota keeps the demand alone, so busy threads change nothing the demand did not: an 8-CPU quota wanting
// 4.5 and a 4.5-CPU quota wanting 3.8 stay where they started, slow or fast.
func TestAQuotaWorkerIgnoresItsJobsThreads(t *testing.T) {
	for _, speed := range []float64{0.7, 2.4} {
		eight := newSampleRun(4)
		feedSteady(t, eight, 30, quota(8, 4.5, threadJob(3.2, speed, 0.95)), 4, "an 8-CPU quota")
	}
	half := newSampleRun(2.25)
	feedSteady(t, half, 30, quota(4.5, 3.8, threadJob(2, 0.56, 1)), 2.25, "a 4.5-CPU quota")

	// The demand still lowers a quota worker, as before, and that lowering says no per-job evidence.
	starved := newSampleRun(4)
	starved.feed(7, quota(8, 7.5, threadJob(3.2, 0.9, 0)))
	wantNear(t, "an 8-CPU quota wanting 7.5", starved.e.Figure(), 3.2*0.9/1.2, 1e-9)
	if got := starved.e.Evidence(); got != "" {
		t.Errorf("a lowering by the demand says evidence %q, want none", got)
	}
}

// A job in its warm-up is void however busy its threads.
func TestAYoungJobsBusyThreadIsStillVoid(t *testing.T) {
	tl := newSampleRun(6)
	young := threadJob(3.2, 0.5, 1)
	young.Age = 10 * time.Second
	if void := tl.feed(1, unlimited(12, 3, young)); void != voidWarmup {
		t.Errorf("a young job: void %q, want %q", void, voidWarmup)
	}
	feedSteady(t, tl, 30, unlimited(12, 3, young), 6, "a young job")
}

// A worker bounded by a CPU set it shares with busy neighbours starts at the whole set, 6, while the neighbours hold 4 of
// its CPUs: its one 2.0 job runs at 0.5x and its ffmpeg wants 4, under 0.9 of 6. The job's busy thread still lowers the
// figure, as for a worker with no bound, read through the worker's own sampler. Mutant: the per-job rule off for any bound.
func TestAWorkerOnASharedCPUSetLowersFromItsSlowJobsThreads(t *testing.T) {
	base := time.Now()
	p := &progress{now: func() time.Time { return base }, began: base.Add(-time.Minute), firstAt: base.Add(-time.Minute), ffmpegPID: 1,
		samples: []sample{{film: 0, active: 0}, {film: 30, active: 60}}}
	w := &Worker{Kernel: &fakeKernel{cpus: 6, bound: boundCPUSet, demand: 4, busiest: 0.9}, live: map[int64]liveJob{1: {cost: 2, progress: p}}}
	w.initCapacity()
	if got := w.capacity.estimator.Figure(); got != 6 {
		t.Fatalf("start %v, want the whole set of 6", got)
	}
	for i := range samplesToLower {
		s, ok := w.sample(base.Add(time.Duration(i+1) * sampleEvery))
		if !ok {
			t.Fatal("no sample of the running job")
		}
		w.capacity.estimator.Observe(s)
	}
	wantNear(t, "figure", w.capacity.estimator.Figure(), 2*0.5/admissionBound, 1e-9)
}
