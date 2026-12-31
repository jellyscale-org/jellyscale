package transcode

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"
)

// A worker's capacity is in reference cores, a saturated logical CPU of the reference machine. The start-up probe says how
// many a CPU of this machine is worth, and a job paused at its lead teaches it from the CPU its ffmpeg spent per film-second.
// The probe readings are the measured ones: 0.53 CPU-seconds per film-second on the reference, 0.87 on an i5-10500T's
// two sibling pairs; the CPU a film-second costs there is the measured 1.78 of a 1080p re-encode on three of its CPUs.

const i5Probe = 0.87

func probedWorker(kernel *fakeKernel, log *bytes.Buffer) *Worker {
	return &Worker{Kernel: kernel, Segments: resettingStore{}, Log: slog.New(slog.NewTextHandler(log, nil))}
}

func TestASlowCPUStartsAtWhatItsProbeSaysItIsWorth(t *testing.T) {
	var log bytes.Buffer
	w := probedWorker(&fakeKernel{cpus: 3, bound: boundCPUSet, probe: i5Probe}, &log)
	cores, source := w.heldCapacity()
	wantNear(t, "a 3-CPU i5 worker's start", cores, 3*probeReference/i5Probe, 1e-9)
	if source != sourceAssumed {
		t.Errorf("source %q, want assumed", source)
	}
	// Its jobs' speed may still show it holds up to its CPUs: a probe beside another tenant's load reads slow. It learns no
	// lower than a quarter of the probed start (of half a whole set's).
	wantNear(t, "its ceiling", w.capacity.estimator.most, 3, 1e-9)
	wantNear(t, "its floor", w.capacity.estimator.floor, cores/4/2, 1e-9)
	w.SayCapacity()
	if !strings.Contains(log.String(), "speed=0.6") || !strings.Contains(log.String(), "probe=0.87") {
		t.Errorf("the start line does not say the probe and the speed it gave: %s", log.String())
	}
}

func TestAReferenceCPUKeepsItsStartWhateverItsProbeReadsWithinTheDeadBand(t *testing.T) {
	// The reference read 0.497 to 0.570 over six runs: none of them moves its start.
	for _, probe := range []float64{0.40, 0.497, probeReference, 0.570} {
		w := probedWorker(&fakeKernel{cpus: 4, bound: boundQuota, probe: probe}, &bytes.Buffer{})
		if cores, _ := w.heldCapacity(); cores != 4 {
			t.Errorf("a 4-CPU reference worker whose probe read %v starts at %v, want 4", probe, cores)
		}
	}
	// Without a limit it is half its processors, as before.
	w := probedWorker(&fakeKernel{cpus: 16}, &bytes.Buffer{})
	if cores, _ := w.heldCapacity(); cores != 8 {
		t.Errorf("a 16-processor reference worker starts at %v, want 8", cores)
	}
}

func TestAWorkerWhoseProbeFailsStartsAsBeforeAndSaysSo(t *testing.T) {
	var log bytes.Buffer
	w := probedWorker(&fakeKernel{cpus: 3, bound: boundCPUSet, probe: i5Probe, probeErr: errors.New("no ffmpeg")}, &log)
	if cores, _ := w.heldCapacity(); cores != 3 {
		t.Errorf("start %v, want the whole CPU set, 3", cores)
	}
	w.SayCapacity()
	if !strings.Contains(log.String(), "transcode capacity probe failed") || !strings.Contains(log.String(), "no ffmpeg") {
		t.Errorf("the failed probe is not in the log: %s", log.String())
	}
}

func TestACeilingIsCountedAsWrittenAndNotProbed(t *testing.T) {
	w := probedWorker(&fakeKernel{cpus: 8, bound: boundCPUSet, probe: i5Probe}, &bytes.Buffer{})
	w.Cores = 2
	if cores, source := w.heldCapacity(); cores != 2 || source != sourceCeiling {
		t.Errorf("start %v (%s), want the ceiling 2", cores, source)
	}
	if w.capacity.probed != 0 {
		t.Errorf("a worker held by its ceiling was probed")
	}
}

// pausedAt is a 1080p job (1.4) waiting at its lead whose ffmpeg spent cpu seconds per film-second it made, 20 s of film.
func pausedAt(cpu float64) learnJob {
	job := jobAt(1.4, 1.5)
	job.Paused, job.Film, job.CPU = true, 20, 20*cpu
	return job
}

func pausedSample(jobs ...learnJob) func(time.Time) learnSample {
	return func(at time.Time) learnSample { return learnSample{At: at, Allotment: 3, Demand: 0.5, Jobs: jobs} }
}

func TestSevenPausedSamplesLowerAFigureTheirJobsCPUCannotHold(t *testing.T) {
	tl := newSampleRun(2.4) // The probe's start on three i5 CPUs, 15% above what real films show.
	held := 3 * 1.4 / 1.78 / 1.2
	if void := tl.feed(6, pausedSample(pausedAt(1.78))); void != "" || tl.e.Figure() != 2.4 {
		t.Fatalf("six paused samples: void %q, figure %v; want nothing void and 2.4", void, tl.e.Figure())
	}
	tl.feed(1, pausedSample(pausedAt(1.78)))
	wantNear(t, "the figure after seven", tl.e.Figure(), held, 1e-9)
	if tl.e.Source() != "learned" {
		t.Errorf("source %q, want learned", tl.e.Source())
	}
	if tl.e.Evidence() != "paused jobs' CPU per film-second" {
		t.Errorf("evidence %q, want the paused jobs' CPU", tl.e.Evidence())
	}
}

// On a 4-CPU reference worker a typical 1080p film (1.26 CPU-seconds per film-second, saturated) holds the start, and the
// hard 4K HDR film (3.5 against its 3.2 price) lowers it to what that film shows.
func TestAReferenceWorkerKeepsItsStartForATypicalFilmAndLowersForAHardOne(t *testing.T) {
	on := func(price, cpu float64) func(time.Time) learnSample {
		job := jobAt(price, 1.5)
		job.Paused, job.Film, job.CPU = true, 20, 20*cpu
		return func(at time.Time) learnSample { return learnSample{At: at, Allotment: 4, Jobs: []learnJob{job}} }
	}
	typical := newSampleRun(4)
	typical.feed(20, on(1.4, 1.26))
	if got := typical.e.Figure(); got != 4 {
		t.Errorf("a typical 1080p film moved the figure to %v, want 4", got)
	}
	hard := newSampleRun(4)
	hard.feed(7, on(3.2, 3.5))
	wantNear(t, "after the hard 4K film", hard.e.Figure(), 4*3.2/3.5/1.2, 1e-9)
}

func TestALaterProbeMovesAnUnconfirmedStartEitherWayButNotAConfirmedOne(t *testing.T) {
	e := newCapacityEstimator(1.8, sourceAssumed, defaultLease, learnEpoch)
	e.Restart(1.5, 0.2, false) // No job has confirmed the start: a busier node may lower it.
	if e.Figure() != 1.5 || e.start != 1.5 || e.floor != 0.2 || e.high != 1.5 {
		t.Fatalf("a slower probe gave figure %v start %v floor %v high %v, want 1.5, 1.5, 0.2 and 1.5", e.Figure(), e.start, e.floor, e.high)
	}
	e.Restart(2.4, 0.3, false)
	if e.Figure() != 2.4 || e.floor != 0.3 || e.high != 2.4 {
		t.Errorf("figure %v floor %v high %v, want 2.4, 0.3 and 2.4", e.Figure(), e.floor, e.high)
	}
	tl := &sampleRun{e: e, now: learnEpoch}
	tl.feed(samplesToLower, func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: 4, Demand: 6, Jobs: []learnJob{jobAt(3.2, 0.5)}}
	})
	if !e.moved {
		t.Fatal("the samples did not confirm a figure")
	}
	figure := e.Figure()
	e.Restart(2.0, 0.2, false) // A slower reading no longer lowers a confirmed start.
	if e.start != 2.4 || e.Figure() != figure {
		t.Errorf("a slower probe moved a confirmed start to %v and its figure to %v, want %v and %v", e.start, e.Figure(), 2.4, figure)
	}
}

func TestAnIdleWorkerProbesAgainAtMostHourlyAndKeepsTheLowestScoreOnceJobsConfirm(t *testing.T) {
	var log bytes.Buffer
	kernel := &fakeKernel{cpus: 3, bound: boundCPUSet, probe: 1.03} // Probed first beside another tenant's load.
	w := probedWorker(kernel, &log)
	before, _ := w.heldCapacity()
	start := w.capacity.probedAt
	kernel.probe = 0.65
	w.capacity.probeConfirmed = true // Hourly rule after the initial post-startup confirmation.
	w.reprobe(t.Context(), start.Add(59*time.Minute), notExtracting)
	if w.capacity.probed != 1.03 {
		t.Fatalf("probed again within the hour")
	}
	w.live = map[int64]liveJob{1: {}}
	w.reprobe(t.Context(), start.Add(2*time.Hour), notExtracting)
	if w.capacity.probed != 1.03 {
		t.Fatalf("probed again beside a running job")
	}
	w.live, w.endedAt = nil, start.Add(2*time.Hour)
	w.reprobe(t.Context(), start.Add(2*time.Hour+30*time.Second), notExtracting)
	if w.capacity.probed != 1.03 {
		t.Fatalf("probed again 30 s after a job ended")
	}
	w.reprobe(t.Context(), start.Add(2*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 1.03 {
		t.Fatalf("one faster idle reading moved the score to %v, want 1.03 until confirmed", w.capacity.probed)
	}
	w.reprobe(t.Context(), start.Add(3*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 0.65 {
		t.Fatalf("kept %v, want the confirmed idle reading 0.65", w.capacity.probed)
	}
	wantNear(t, "the figure", w.capacity.estimator.Figure(), 3*probeReference/0.65, 1e-9)
	if w.capacity.estimator.Figure() <= before {
		t.Errorf("the figure did not rise from %v", before)
	}
	// A start no job has confirmed follows the rolling median: a single slower
	// reading leaves it alone, while two consecutive slower readings lower it.
	kernel.probe = 0.9
	w.reprobe(t.Context(), start.Add(4*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 0.65 {
		t.Fatalf("one slower idle reading lowered the score to %v, want 0.65", w.capacity.probed)
	}
	w.reprobe(t.Context(), start.Add(5*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 0.9 {
		t.Fatalf("an unconfirmed start kept %v, want the repeated slower reading 0.9", w.capacity.probed)
	}
	wantNear(t, "the lowered figure", w.capacity.estimator.Figure(), 3*probeReference/0.9, 1e-9)
	kernel.probe = 0.65
	w.reprobe(t.Context(), start.Add(6*time.Hour+time.Minute), notExtracting)
	w.reprobe(t.Context(), start.Add(7*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 0.65 {
		t.Fatalf("repeated faster idle readings were not kept: %v", w.capacity.probed)
	}
	w.capacity.estimator.settled = true // Clean job samples have since confirmed the figure.
	kernel.probe = 0.9                  // Even repeated slower readings beside load are not kept once settled.
	w.reprobe(t.Context(), start.Add(8*time.Hour+time.Minute), notExtracting)
	w.reprobe(t.Context(), start.Add(9*time.Hour+time.Minute), notExtracting)
	if w.capacity.probed != 0.65 || !strings.Contains(log.String(), "transcode capacity probed") {
		t.Errorf("kept %v, want 0.65, and each probe logged: %s", w.capacity.probed, log.String())
	}
}

func TestAPausedSampleNeverRaisesTheFigure(t *testing.T) {
	tl := newSampleRun(1.5)
	tl.e.AllowUpTo(3)
	// An easy film, 0.9 CPU-seconds a film-second, would show 3.9: a light load costs less than a full one.
	tl.feed(20, pausedSample(pausedAt(0.9)))
	if got := tl.e.Figure(); got != 1.5 {
		t.Errorf("paused samples of an easy film moved the figure to %v, want 1.5", got)
	}
}

func TestAPausedSampleIsVoidWithTooLittleFilmOrNoCPUReadOrBesideAnExtraction(t *testing.T) {
	short := pausedAt(1.78)
	short.Film, short.CPU = 9, 9*1.78
	unread := pausedAt(1.78)
	unread.CPU = 0
	for name, sample := range map[string]func(time.Time) learnSample{
		"9 s of film":   pausedSample(short),
		"no CPU read":   pausedSample(unread),
		"an extraction": func(at time.Time) learnSample { s := pausedSample(pausedAt(1.78))(at); s.Extraction = true; return s },
		"a young job":   pausedSample(func() learnJob { j := pausedAt(1.78); j.Age = time.Second; return j }()),
		"a provisional": pausedSample(func() learnJob { j := pausedAt(1.78); j.Provisional = true; return j }()),
	} {
		tl := newSampleRun(2.4)
		if void := tl.feed(20, sample); void == "" || tl.e.Figure() != 2.4 {
			t.Errorf("%s: void %q, figure %v; want void and 2.4", name, void, tl.e.Figure())
		}
	}
}

func TestAJobsCPUAndFilmCountFromWhenItsProcessWasFirstSeen(t *testing.T) {
	kernel := &fakeKernel{cpus: 3, cpu: map[int]float64{10: 5}}
	w := &Worker{}
	jobs := []learnJob{{}}
	w.usedSince(kernel, []int64{1}, []int{10}, []float64{100}, jobs)
	if jobs[0].CPU != 0 || jobs[0].Film != 0 {
		t.Errorf("first sight: %+v, want nothing used yet", jobs[0])
	}
	kernel.cpu[10] = 41
	w.usedSince(kernel, []int64{1}, []int{10}, []float64{120}, jobs)
	if jobs[0].CPU != 36 || jobs[0].Film != 20 {
		t.Errorf("after 20 s of film: %+v, want CPU 36 and film 20", jobs[0])
	}
	// A reused process ID whose CPU reads less than at the first look counts nothing.
	kernel.cpu[10] = 3
	w.usedSince(kernel, []int64{1}, []int{10}, []float64{130}, jobs)
	if jobs[0].CPU != 0 || jobs[0].Film != 0 {
		t.Errorf("CPU below the first look: %+v, want nothing counted", jobs[0])
	}
	// The next chunk's ffmpeg starts the count again.
	kernel.cpu[11] = 2
	w.usedSince(kernel, []int64{1}, []int{11}, []float64{124}, jobs)
	if jobs[0].CPU != 0 || jobs[0].Film != 0 {
		t.Errorf("a new process: %+v, want its count started again", jobs[0])
	}
}

func TestTheProbeSpeedIsNeverAboveOne(t *testing.T) {
	wantNear(t, "an i5's", speedOf(i5Probe), probeReference/i5Probe, 1e-9)
	if got := speedOf(0.2); got != 1 {
		t.Errorf("a CPU faster than the reference: %v, want 1", got)
	}
}

func TestAProbeBesideAJobClaimedWhileItRanIsNotKept(t *testing.T) {
	for name, during := range map[string]func(w *Worker, now time.Time){
		"a job that still runs":    func(w *Worker, _ time.Time) { w.live = map[int64]liveJob{1: {}} },
		"a job that ran and ended": func(w *Worker, now time.Time) { w.endedAt = now.Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			kernel := &fakeKernel{cpus: 3, bound: boundCPUSet, probe: 0.65}
			w := probedWorker(kernel, &log)
			w.heldCapacity()
			now := w.capacity.probedAt.Add(2 * time.Hour)
			kernel.probe = 1.03 // Slow, because the job took the CPU beside it.
			kernel.during = func() { during(w, now) }
			w.reprobe(t.Context(), now, notExtracting)
			if w.capacity.probed != 0.65 {
				t.Errorf("kept %v, want 0.65: a reading taken beside a job was kept", w.capacity.probed)
			}
			if !strings.Contains(log.String(), "transcode capacity probe ignored") {
				t.Errorf("the ignored probe is not in the log: %s", log.String())
			}
		})
	}
}

func TestTheFirstProbeToRunAfterAFailedStartAppliesItsLowerStart(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: i5Probe, probeErr: errors.New("no ffmpeg")}
	w := probedWorker(kernel, &bytes.Buffer{})
	if cores, _ := w.heldCapacity(); cores != 4 {
		t.Fatalf("start %v after a failed probe, want 4", cores)
	}
	kernel.probeErr = nil
	w.reprobe(t.Context(), w.capacity.probedAt.Add(2*time.Hour), notExtracting)
	want := 4 * probeReference / i5Probe
	wantNear(t, "the figure", w.capacity.estimator.Figure(), want, 1e-9)
	wantNear(t, "the start", w.capacity.estimator.start, want, 1e-9)
	wantNear(t, "the timed rise's return", w.capacity.estimator.high, want, 1e-9)
	wantNear(t, "the floor", w.capacity.estimator.floor, want/2/4, 1e-9)
}

// A lone CPU's probe reads loneCPU fast, so readings taken two ways are compared as the speeds they give.
func TestALaterProbeIsComparedAsAFullCoreReadsIt(t *testing.T) {
	cases := []struct {
		name            string
		settled         bool
		first           float64
		firstHow        string
		next            float64
		nextHow         string
		speedAfterwards float64
	}{
		{"a lone CPU's lower score that is slower is not kept", true, 0.6, probePinnedPair, 0.55, probePinnedOne, probeReference / 0.6},
		{"a pair's higher score that is faster is kept", true, 0.55, probePinnedOne, 0.6, probePinnedPair, probeReference / 0.6},
		{"an unsettled start follows the same score read slower", false, 0.6, probePinnedPair, 0.6, probePinnedOne, probeReference / (0.6 * loneCPU)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kernel := &fakeKernel{cpus: 4, bound: boundCPUSet, probe: c.first, probeHow: c.firstHow}
			w := probedWorker(kernel, &bytes.Buffer{})
			w.heldCapacity()
			w.capacity.estimator.settled = c.settled
			kernel.probe, kernel.probeHow = c.next, c.nextHow
			w.reprobe(t.Context(), w.capacity.probedAt.Add(2*time.Hour), notExtracting)
			w.reprobe(t.Context(), w.capacity.probedAt.Add(2*time.Hour), notExtracting)
			wantNear(t, "the speed", w.capacity.speed, c.speedAfterwards, 1e-9)
		})
	}
}

// notExtracting is a process that ran no extraction: the package's other tests may, and the check is process-wide.
func notExtracting(time.Duration) bool { return false }

func TestAWorkerDoesNotProbeAgainBesideAnExtraction(t *testing.T) {
	var log bytes.Buffer
	kernel := &fakeKernel{cpus: 3, bound: boundCPUSet, probe: 1.03}
	w := probedWorker(kernel, &log)
	w.heldCapacity()
	kernel.probe = 0.65
	now := w.capacity.probedAt.Add(2 * time.Hour)
	w.reprobe(t.Context(), now, func(time.Duration) bool { return true })
	if w.capacity.probed != 1.03 || !w.capacity.probedAt.Before(now) {
		t.Errorf("probed beside an extraction: kept %v", w.capacity.probed)
	}
	// One that starts while the probe runs voids its reading without adding it to the window.
	extracting := false
	kernel.during = func() { extracting = true }
	w.reprobe(t.Context(), now, func(time.Duration) bool { return extracting })
	if w.capacity.probed != 1.03 || len(w.capacity.probeWindow) != 1 {
		t.Errorf("kept %v (window %v) from a probe an extraction ran beside, want 1.03 and window length 1", w.capacity.probed, w.capacity.probeWindow)
	}
	if !strings.Contains(log.String(), "transcode capacity probe ignored") {
		t.Errorf("expected ignored probe log when extraction ran beside it, got: %s", log.String())
	}
}

// rawProbeKernel returns its score verbatim, including 0 (which fakeKernel treats as unset).
type rawProbeKernel struct {
	*fakeKernel
	score float64
}

func (k *rawProbeKernel) Probe(context.Context) (float64, string, error) {
	return k.score, probePinnedPair, nil
}

func TestInvalidProbeScoresAreRejectedAsErrors(t *testing.T) {
	invalid := []struct {
		name  string
		score float64
	}{
		{"NaN", math.NaN()},
		{"zero", 0},
		{"negative", -1},
		{"posInf", math.Inf(1)},
		{"negInf", math.Inf(-1)},
	}
	const normalScore = probeReference / 0.58

	t.Run("startup probe", func(t *testing.T) {
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(cpuRequestEnv, "6000")
				var log bytes.Buffer
				w := &Worker{
					Kernel:   &rawProbeKernel{fakeKernel: &fakeKernel{cpus: 12}, score: tc.score},
					Segments: resettingStore{},
					Log:      slog.New(slog.NewTextHandler(&log, nil)),
				}
				cores, source := w.heldCapacity()
				if cores != 6 || source != sourceDeclared {
					t.Fatalf("cores=%v source=%q, want 6 declared", cores, source)
				}
				if w.capacity.probeErr == nil || w.capacity.probed != 0 || len(w.capacity.probeWindow) != 0 {
					t.Fatalf("invalid startup score %v was accepted: err=%v probed=%v window=%v", tc.score, w.capacity.probeErr, w.capacity.probed, w.capacity.probeWindow)
				}
				w.SayCapacity()
				if !strings.Contains(log.String(), "transcode capacity probe failed") {
					t.Errorf("expected probe failed warning, got: %s", log.String())
				}
			})
		}
	})

	t.Run("idle reprobe", func(t *testing.T) {
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(cpuRequestEnv, "6000")
				var logBuf bytes.Buffer
				kernel := &rawProbeKernel{fakeKernel: &fakeKernel{cpus: 12}, score: normalScore}
				w := &Worker{
					Kernel:   kernel,
					Segments: resettingStore{},
					Log:      slog.New(slog.NewTextHandler(&logBuf, nil)),
				}
				startCores, _ := w.heldCapacity()
				at := w.capacity.probedAt
				for range 2 {
					at = at.Add(reprobeConfirm)
					w.reprobe(t.Context(), at, notExtracting)
				}
				beforeWindow := append([]probeReading(nil), w.capacity.probeWindow...)

				// Two invalid readings in a row must be rejected without touching the window or capacity.
				kernel.score = tc.score
				for range 2 {
					at = at.Add(reprobeEvery)
					w.reprobe(t.Context(), at, notExtracting)
				}
				if len(w.capacity.probeWindow) != len(beforeWindow) || w.capacity.probeWindow[2] != beforeWindow[2] {
					t.Fatalf("invalid score %v mutated probe window: %v", tc.score, w.capacity.probeWindow)
				}
				wantNear(t, "cores after invalid reprobes", w.capacity.estimator.Figure(), startCores, 1e-9)

				// A normal reading afterward must not emit NaN or inflate capacity.
				kernel.score = normalScore
				at = at.Add(reprobeEvery)
				w.reprobe(t.Context(), at, notExtracting)
				wantNear(t, "cores after normal reprobe following invalid", w.capacity.estimator.Figure(), startCores, 1e-9)
				if !strings.Contains(logBuf.String(), "transcode capacity probe failed") {
					t.Errorf("expected probe failed warning for %s, got: %s", tc.name, logBuf.String())
				}
			})
		}
	})
}

func TestRollingMedianProbeRejectsSingleOutliersAndTracksSustainedShifts(t *testing.T) {
	// Representative declared 6-core worker whose normal probe reads speed ~0.58
	// (score ~0.9138 -> ~3.48 cores).
	const (
		normalScore = probeReference / 0.58
		slowScore   = probeReference / 0.433
		fastScore   = probeReference / 0.90
	)
	t.Run("startup probe sets declared capacity immediately", func(t *testing.T) {
		w, _ := declaredWorker(t, "6000", &fakeKernel{cpus: 12, probe: normalScore})
		cores, source := w.heldCapacity()
		if source != sourceDeclared {
			t.Fatalf("source = %q, want %q", source, sourceDeclared)
		}
		wantNear(t, "initial declared cores", cores, 6*0.58, 1e-9)
	})

	t.Run("single slow outlier on second probe after boot does not drop capacity", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 12, probe: normalScore}
		w, _ := declaredWorker(t, "6000", kernel)
		startCores, _ := w.heldCapacity()
		at := w.capacity.probedAt

		kernel.probe = slowScore
		at = at.Add(reprobeConfirm)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after single slow outlier on probe 2", w.capacity.estimator.Figure(), startCores, 1e-9)
		if w.capacity.probeConfirmed {
			t.Fatal("probeConfirmed became true before the rolling window filled")
		}

		kernel.probe = normalScore
		at = at.Add(reprobeConfirm)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after return to normal", w.capacity.estimator.Figure(), startCores, 1e-9)
		if !w.capacity.probeConfirmed {
			t.Fatal("probeConfirmed did not become true once three undisturbed readings filled the window")
		}
	})

	t.Run("single slow outlier between normal probes does not sharply drop declared capacity", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 12, probe: normalScore}
		w, _ := declaredWorker(t, "6000", kernel)
		startCores, _ := w.heldCapacity()
		at := w.capacity.probedAt
		// Confirm the baseline window with two more normal readings.
		for range 2 {
			at = at.Add(reprobeConfirm)
			w.reprobe(t.Context(), at, notExtracting)
		}
		if !w.capacity.probeConfirmed {
			t.Fatal("expected baseline probe window to be confirmed")
		}

		// One slow outlier (0.433x -> 2.60 cores if unfiltered) leaves capacity unchanged.
		kernel.probe = slowScore
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after single slow outlier", w.capacity.estimator.Figure(), startCores, 1e-9)

		// Next normal probe keeps capacity unchanged.
		kernel.probe = normalScore
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after returning normal", w.capacity.estimator.Figure(), startCores, 1e-9)
	})

	t.Run("single fast outlier does not falsely inflate capacity", func(t *testing.T) {
		for _, settled := range []bool{false, true} {
			name := "unsettled"
			if settled {
				name = "settled"
			}
			t.Run(name, func(t *testing.T) {
				kernel := &fakeKernel{cpus: 12, probe: normalScore}
				w, _ := declaredWorker(t, "6000", kernel)
				startCores, _ := w.heldCapacity()
				at := w.capacity.probedAt
				for range 2 {
					at = at.Add(reprobeConfirm)
					w.reprobe(t.Context(), at, notExtracting)
				}
				w.capacity.estimator.settled = settled

				kernel.probe = fastScore
				at = at.Add(reprobeEvery)
				w.reprobe(t.Context(), at, notExtracting)
				wantNear(t, "cores after single fast outlier", w.capacity.estimator.Figure(), startCores, 1e-9)

				kernel.probe = normalScore
				at = at.Add(reprobeEvery)
				w.reprobe(t.Context(), at, notExtracting)
				wantNear(t, "cores after returning normal", w.capacity.estimator.Figure(), startCores, 1e-9)
			})
		}
	})

	t.Run("sustained slow probes lower capacity and recovery restores it", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 12, probe: normalScore}
		w, _ := declaredWorker(t, "6000", kernel)
		startCores, _ := w.heldCapacity()
		at := w.capacity.probedAt
		for range 2 {
			at = at.Add(reprobeConfirm)
			w.reprobe(t.Context(), at, notExtracting)
		}

		// First slow probe is absorbed.
		kernel.probe = slowScore
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after 1st slow probe", w.capacity.estimator.Figure(), startCores, 1e-9)

		// Second consecutive slow probe lowers capacity to the sustained throughput.
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after 2nd slow probe", w.capacity.estimator.Figure(), 6*0.433, 1e-9)

		// Third slow probe holds the lowered capacity.
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after 3rd slow probe", w.capacity.estimator.Figure(), 6*0.433, 1e-9)

		// First normal probe waits for confirmation.
		kernel.probe = normalScore
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after 1st recovery probe", w.capacity.estimator.Figure(), 6*0.433, 1e-9)

		// Second normal probe restores capacity.
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		wantNear(t, "cores after 2nd recovery probe", w.capacity.estimator.Figure(), startCores, 1e-9)
	})

	t.Run("rehearsal-only early slow reading does not poison rolling window", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 0.53, rehearse: 0.58 / rehearsalToFilm}
		w := probedWorker(kernel, &bytes.Buffer{})
		w.heldCapacity()
		at := w.capacity.probedAt

		// Two slow probes during early rehearsal-only confirmation passes are ignored
		// and excluded from the rolling window.
		kernel.probe = 1.06
		for range 2 {
			at = at.Add(reprobeConfirm)
			w.reprobe(t.Context(), at, notExtracting)
		}
		if w.capacity.probed != 0.53 {
			t.Fatalf("early slow probes changed probed score to %v, want 0.53", w.capacity.probed)
		}

		// After confirmation falls back to hourly, a normal probe keeps 0.53 instead
		// of being dragged down to 1.06 by the discarded early readings.
		kernel.probe = 0.53
		at = at.Add(reprobeEvery)
		w.reprobe(t.Context(), at, notExtracting)
		if w.capacity.probed != 0.53 {
			t.Fatalf("hourly probe after discarded early slow readings gave %v, want 0.53", w.capacity.probed)
		}
	})
}
