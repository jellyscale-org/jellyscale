package transcode

import (
	"bytes"
	"os"
	"testing"
	"time"
)

// Restart composes the declared start PR #548 gave the estimator with the confirmed-high bound PR #547 added. These
// checks drive it through the worker's reprobe and the same heartbeat's Tick, with explicit times and a fake kernel.

// A declared worker that boots beside load and then runs one non-CPU-bound light job must not stay pinned at the noisy
// reading: a quiet reprobe raises the figure and the ceiling back to its calibrated declared start. Mutant: a Restart
// that leaves high (or the figure) at the lowered start once the light job settled it.
func TestADeclaredWorkerRecoversFromANoisyStartProbeAfterALightJob(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 1.06} // Half the reference: a declared 3 starts at 1.5.
	w, _ := declaredWorker(t, "3000", kernel)
	if cores, _ := w.heldCapacity(); cores != 1.5 {
		t.Fatalf("the noisy start is %v, want 1.5", cores)
	}
	e := w.capacity.estimator
	// A 1080p stream at 1.8x that never wants the CPU holds its price 1.4, above 0.9 x 1.5: it settles, never lowers.
	(&sampleRun{e: e, now: learnEpoch}).feed(samplesToRise, func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: 3, Demand: 1.0, Jobs: []learnJob{jobAt(1.4, 1.8)}}
	})
	if !e.settled || e.moved {
		t.Fatalf("the light job did not settle without moving: settled=%v moved=%v", e.settled, e.moved)
	}
	kernel.probe = 0.53 // Reference speed: the calibrated start is 3.
	at := w.capacity.probedAt
	w.reprobe(t.Context(), at.Add(2*time.Hour), notExtracting)
	w.reprobe(t.Context(), at.Add(4*time.Hour), notExtracting)
	wantNear(t, "the recovered figure", e.Figure(), 3, 1e-9)
	wantNear(t, "the recovered rise target", e.high, 3, 1e-9)
	wantNear(t, "the recovered start", e.start, 3, 1e-9)
}

// A declared worker that boots quietly but takes a noisy first idle reprobe, then runs one light job, must still recover
// on the next quiet reprobe: the later faster reading reaches the calibrated declared start again. Mutant: a Restart
// that cannot raise high after a lower reading followed by settling.
func TestADeclaredWorkerRecoversFromANoisyIdleProbeAfterALightJob(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 0.53}
	w, _ := declaredWorker(t, "3000", kernel)
	if cores, _ := w.heldCapacity(); cores != 3 {
		t.Fatalf("the quiet start is %v, want 3", cores)
	}
	e := w.capacity.estimator
	first := w.capacity.probedAt
	kernel.probe = 1.06 // Repeated slow idle probes before any job lower the unconfirmed start.
	w.reprobe(t.Context(), first.Add(2*time.Hour), notExtracting)
	wantNear(t, "one slow probe keeps the quiet start", e.Figure(), 3, 1e-9)
	w.reprobe(t.Context(), first.Add(3*time.Hour), notExtracting)
	wantNear(t, "the lowered start", e.Figure(), 1.5, 1e-9)
	wantNear(t, "the lowered rise target", e.high, 1.5, 1e-9)
	(&sampleRun{e: e, now: learnEpoch}).feed(samplesToRise, func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: 3, Demand: 1.0, Jobs: []learnJob{jobAt(1.4, 1.8)}}
	})
	if !e.settled || e.moved {
		t.Fatalf("the light job did not settle without moving: settled=%v moved=%v", e.settled, e.moved)
	}
	kernel.probe = 0.53
	w.reprobe(t.Context(), first.Add(4*time.Hour), notExtracting)
	w.reprobe(t.Context(), first.Add(5*time.Hour), notExtracting)
	wantNear(t, "the recovered figure", e.Figure(), 3, 1e-9)
	wantNear(t, "the recovered rise target", e.high, 3, 1e-9)
}

// A declared worker whose start probe failed starts at the raw request. Job lowering leaves that raw ceiling; the first
// successful reprobe must cap the ceiling to the calibrated start, so the same heartbeat's Tick cannot restore the raw
// request. Mutant: a Restart that only caps high when the figure has not moved or settled.
func TestADeclaredFirstReprobeAfterAFailedProbeCapsTheTickAtTheCalibratedStart(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 1.06, probeErr: os.ErrNotExist}
	w, _ := declaredWorker(t, "3000", kernel)
	if cores, _ := w.heldCapacity(); cores != 3 {
		t.Fatalf("the failed-probe start is %v, want the raw request 3", cores)
	}
	e := w.capacity.estimator
	(&sampleRun{e: e, now: learnEpoch}).feedJobs(samplesToLower, starvedSample, jobAt(3.2, 0.45))
	lowered := e.Figure()
	if lowered >= 1.5 || !e.moved || !e.settled {
		t.Fatalf("the slow jobs did not lower and settle the figure: %v, moved=%v settled=%v", lowered, e.moved, e.settled)
	}
	wantNear(t, "the raw ceiling a declared job leaves", e.high, 3, 1e-9)
	now := w.capacity.probedAt.Add(2 * time.Hour)
	kernel.probeErr = nil
	w.reprobe(t.Context(), now, notExtracting)
	wantNear(t, "the calibrated start", e.start, 1.5, 1e-9)
	wantNear(t, "the capped rise target", e.high, 1.5, 1e-9)
	wantNear(t, "the figure jobs lowered", e.Figure(), lowered, 1e-9)
	w.sampleCapacity(t.Context(), now)
	wantNear(t, "the figure after the same heartbeat's tick", e.Figure(), 1.5, 1e-9)
}

// The same for an assumed worker: an extraction-only lowering leaves the raw reference-speed start as the ceiling, and
// the first reprobe must cap it to the calibrated start while keeping what the job confirmed. Mutant: a Restart that
// leaves high untouched when first replaces a failed probe and jobs moved the figure.
func TestAFirstReprobeAfterAFailedProbeDoesNotRestoreTheUncalibratedAssumedStart(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 1.06, probeErr: os.ErrNotExist}
	w := probedWorker(kernel, &bytes.Buffer{})
	if cores, _ := w.heldCapacity(); cores != 6 {
		t.Fatalf("the failed-probe start is %v, want half the processors, 6", cores)
	}
	e := w.capacity.estimator
	(&sampleRun{e: e, now: learnEpoch}).feed(samplesToLower, func(at time.Time) learnSample {
		s := starvedSample(at, jobAt(3.2, 0.9))
		s.Extraction = true // Not job evidence: it lowers the figure but leaves the unrefuted start as the ceiling.
		return s
	})
	lowered := e.Figure()
	if lowered >= 6 || !e.moved || e.settled {
		t.Fatalf("the extraction lowering did not move the figure: %v, moved=%v settled=%v", lowered, e.moved, e.settled)
	}
	wantNear(t, "the unrefuted raw start", e.high, 6, 1e-9)
	now := w.capacity.probedAt.Add(2 * time.Hour)
	kernel.probeErr = nil
	w.reprobe(t.Context(), now, notExtracting)
	wantNear(t, "the calibrated start", e.start, 3, 1e-9)
	wantNear(t, "the capped rise target", e.high, 3, 1e-9)
	wantNear(t, "the figure jobs lowered", e.Figure(), lowered, 1e-9)
	w.sampleCapacity(t.Context(), now)
	wantNear(t, "the figure after the same heartbeat's tick", e.Figure(), 3, 1e-9)
}

// A streak whose first six windows had the worker's own extraction is not clean job evidence, even if the seventh did
// not: it must not settle the figure, and must not keep a slower idle reprobe out. Mutants: lower() that settles on the
// last sample alone, and a reprobe gated on moved rather than clean settled evidence.
func TestAStreakTaintedByAnExtractionNeitherSettlesNorBlocksASlowerIdleProbe(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, bound: boundNone, probe: 0.925290625}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldCapacity()
	e := w.capacity.estimator
	tl := &sampleRun{e: e, now: learnEpoch}
	for i := range samplesToLower {
		tl.feed(1, func(at time.Time) learnSample {
			s := starvedSample(at, jobAt(3.2, 0.5))
			if i != samplesToLower-1 {
				s.Extraction = true
			}
			return s
		})
	}
	if e.Figure() >= 3 || !e.moved || e.settled {
		t.Fatalf("the tainted streak did not lower without settling: figure=%v moved=%v settled=%v", e.Figure(), e.moved, e.settled)
	}
	kernel.probe = 1.2 // Repeated slower readings, which only an unconfirmed worker may follow.
	at := w.capacity.probedAt
	w.reprobe(t.Context(), at.Add(2*time.Hour), notExtracting)
	w.reprobe(t.Context(), at.Add(4*time.Hour), notExtracting)
	if w.capacity.probed != 1.2 {
		t.Errorf("an extraction-only lowering kept a repeated slower idle reading out: kept %v, want 1.2", w.capacity.probed)
	}
}

// A rise from evidence records the figure it confirmed, so a lowering that follows before three clean samples confirm
// the rise still lets the timed gap return to it. Mutant: raise() that drops the confirmedHigh update.
func TestARaisedFigureIsConfirmedForTheNextLoweringAndTimedRise(t *testing.T) {
	tl := newSampleRun(1.5)
	tl.e.AllowUpTo(4)
	tl.feedJobs(samplesToRise, starvedSample, jobAt(1.2, 3.0)) // E = 3: three samples raise the figure.
	wantNear(t, "the figure raised from evidence", tl.e.Figure(), 3, 1e-9)
	if tl.e.confirmedHigh != 3 {
		t.Fatalf("the rise did not record what it confirmed: confirmedHigh=%v", tl.e.confirmedHigh)
	}
	tl.feedJobs(samplesToLower, starvedSample, jobAt(3.2, 0.5)) // E = 1.333, lower before the rise is confirmed.
	wantNear(t, "the lowered figure", tl.e.Figure(), 1.3333333333333333, 1e-9)
	wantNear(t, "the rise target after the lowering", tl.e.high, 3, 1e-9)
	if !tl.e.Tick(tl.now.Add(2 * tl.e.firstGap)) {
		t.Fatal("the timed rise was not due")
	}
	wantNear(t, "the figure after the timed rise", tl.e.Figure(), 3, 1e-9)
}
