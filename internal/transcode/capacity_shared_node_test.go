package transcode

import (
	"bytes"
	"testing"
	"time"
)

// A lowering from job evidence is the figure a timed rise returns to: an unconfirmed assumed start never
// comes back after an idle gap. Mutant: lower() that leaves high at the start.
func TestALearnedLoweringIsNotUndoneByATimedRiseOnAnAssumedWorker(t *testing.T) {
	const start = 3.436758045614047 // Half of a 12-CPU shared node's processors at its probe's speed.
	tl := newSampleRun(start)
	tl.feed(samplesToLower, func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: 12, Demand: 12, Jobs: []learnJob{jobAt(3.276, 0.7)}}
	})
	lowered := tl.e.Figure()
	if lowered >= start {
		t.Fatalf("the samples did not lower the figure from %v: %v", start, lowered)
	}
	if rose := tl.e.Tick(tl.now.Add(2 * tl.e.firstGap)); rose {
		t.Error("a timed rise restored the assumed start")
	}
	if got := tl.e.Figure(); got != lowered {
		t.Errorf("the figure after the gap is %v, want the confirmed %v", got, lowered)
	}
	if got := tl.e.high; got != lowered {
		t.Errorf("the timed-rise target is %v, want the confirmed %v", got, lowered)
	}
}

// A declared figure lowered by jobs keeps its calibrated start as the timed-rise target even when no clean
// sample confirmed the lowered figure: jobs may only lower a declared figure. Mutant: lower() that applies
// the confirmed-high bound to a declared estimator.
func TestADeclaredLoweringKeepsTheCalibratedStartAsItsCeiling(t *testing.T) {
	e := newCapacityEstimator(1.5, sourceDeclared, defaultLease, learnEpoch)
	e.Declare(3)
	tl := &sampleRun{e: e, now: learnEpoch}
	tl.feed(samplesToLower, func(at time.Time) learnSample {
		return starvedSample(at, jobAt(3.2, 0.5))
	})
	if lowered := e.Figure(); lowered >= 1.5 {
		t.Fatalf("the slow samples did not lower the figure from 1.5: %v", lowered)
	}
	if got := e.high; got != 1.5 {
		t.Fatalf("a job lowering moved the declared rise target to %v, want the calibrated 1.5", got)
	}
	tl.now = tl.now.Add(e.firstGap)
	if !e.Tick(tl.now) {
		t.Fatal("an idle gap did not return the declared figure")
	}
	if got := e.Figure(); got != 1.5 {
		t.Errorf("the figure rose to %v, want the calibrated start 1.5", got)
	}
}

// A lowering whose window had the worker's own extraction is not job evidence: an idle gap may return the
// figure to the unrefuted start. A later lowering from clean samples refutes that start for good. Mutant:
// lower() that sets high on every lowering.
func TestALoweringBesideAnExtractionIsNotJobEvidence(t *testing.T) {
	tl := newSampleRun(4)
	tl.feed(samplesToLower, func(at time.Time) learnSample {
		return learnSample{At: at, Allotment: 4, Demand: 6, Extraction: true, Jobs: []learnJob{jobAt(3.2, 0.9)}}
	})
	lowered := tl.e.Figure()
	if lowered >= 4 {
		t.Fatalf("the extraction samples did not lower the figure from 4: %v", lowered)
	}
	if got := tl.e.high; got != 4 {
		t.Fatalf("the timed-rise target is %v, want the unrefuted start of 4", got)
	}
	tl.now = tl.now.Add(tl.e.firstGap)
	if !tl.e.Tick(tl.now) {
		t.Fatal("the timed rise was not due after the gap")
	}
	if got := tl.e.Figure(); got != 4 {
		t.Errorf("the figure after the rise is %v, want 4", got)
	}
	tl.feedJobs(samplesToLower, starvedSample, jobAt(3.2, 0.5))
	if tl.e.Tick(tl.now.Add(48 * time.Hour)) {
		t.Error("a timed rise restored a start that clean samples refuted")
	}
	if got := tl.e.Figure(); got != tl.e.high {
		t.Errorf("the timed-rise target %v is not the figure jobs confirmed, %v", tl.e.high, got)
	}
}

// Where clean samples confirmed a higher figure, a lowering has a bounded way back: the timed rise returns
// only to that confirmed figure, and three clean samples confirm the rise before another gap starts. A
// lowering of an unconfirmed start has no such rise (the check above). Mutant: lower() that always sets
// high to the lowered figure, which leaves a burst's lowering permanent until a restart.
func TestALoweredFigureCanReturnOnlyToWhatJobsConfirmed(t *testing.T) {
	tl := newSampleRun(4)
	tl.confirmedStart()
	tl.feedJobs(samplesToLower, starvedSample, jobAt(3.2, i5))
	lowered := tl.e.Figure()
	if got := tl.e.high; got != 4 {
		t.Fatalf("the timed-rise target is %v, want the confirmed 4", got)
	}
	tl.now = tl.now.Add(tl.e.firstGap)
	if !tl.e.Tick(tl.now) {
		t.Fatal("a lowering after the gap did not rise back to the confirmed figure")
	}
	if got := tl.e.Figure(); got != 4 {
		t.Fatalf("the figure rose to %v, want only the confirmed 4", got)
	}
	if !tl.e.pendingRise {
		t.Error("the rise by time was treated as confirmed without clean samples")
	}
	tl.confirmedStart()
	if tl.e.pendingRise {
		t.Error("three clean samples did not confirm the rise")
	}
	tl.feedJobs(samplesToLower, starvedSample, jobAt(3.2, i5))
	if got := tl.e.Figure(); got != lowered {
		t.Errorf("a later lowering went to %v, want %v", got, lowered)
	}
	if got := tl.e.gap; got != tl.e.firstGap {
		t.Errorf("the gap after a confirmed rise is %v, want the first gap %v", got, tl.e.firstGap)
	}
}

// A start no job has confirmed or settled follows the newest idle reading, slower or faster: on a shared node a slower
// reading says what the CPUs held together. Once jobs have confirmed the figure, only a faster reading can raise
// the start. Mutant: a reprobe that keeps the lowest score always.
func TestAnIdleReprobeCanLowerAnUnconfirmedStart(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, bound: boundNone, probe: 0.925290625} // A quiet SMT pair's reading.
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	before, _ := w.heldCapacity()
	start := w.capacity.probedAt
	kernel.probe = 1.2 // A busier node's idle reading.
	w.reprobe(t.Context(), start.Add(2*time.Hour), notExtracting)
	if w.capacity.probed != 0.925290625 {
		t.Errorf("a single slower reading lowered the score to %v, want 0.925290625", w.capacity.probed)
	}
	w.reprobe(t.Context(), start.Add(4*time.Hour), notExtracting)
	want := 6 * probeReference / 1.2
	wantNear(t, "the lowered start", w.capacity.estimator.Figure(), want, 1e-9)
	if w.capacity.probed != 1.2 {
		t.Errorf("kept %v, want the repeated slower reading 1.2", w.capacity.probed)
	}
	if w.capacity.estimator.Figure() >= before {
		t.Errorf("the figure did not fall from %v", before)
	}
	w.capacity.estimator.settled = true // Clean job samples have since confirmed the figure.
	kernel.probe = 1.4
	w.reprobe(t.Context(), start.Add(6*time.Hour), notExtracting)
	w.reprobe(t.Context(), start.Add(8*time.Hour), notExtracting)
	if w.capacity.probed != 1.2 {
		t.Errorf("a slower probe lowered a confirmed start: kept %v", w.capacity.probed)
	}
}

// Three clean samples settle a start without moving it: from then on a slower idle reading is not kept,
// and the figure jobs confirmed stays where it was. Mutant: a reprobe gated on moved alone (N1).
func TestASettledFigureIsNotLoweredByASlowerIdleProbe(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, bound: boundNone, probe: 0.925290625}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldCapacity()
	tl := &sampleRun{e: w.capacity.estimator, now: learnEpoch}
	figure := w.capacity.estimator.Figure()
	tl.feedJobs(samplesToRise, starvedSample, jobAt(3.2, figure*admissionBound/3.2)) // Holds the figure exactly.
	if !w.capacity.estimator.settled || w.capacity.estimator.moved {
		t.Fatal("clean samples did not settle the start without moving it")
	}
	kernel.probe = 1.4 // Repeated busier readings shift the median so the settled guard must hold.
	at := w.capacity.probedAt
	w.reprobe(t.Context(), at.Add(2*time.Hour), notExtracting)
	w.reprobe(t.Context(), at.Add(4*time.Hour), notExtracting)
	if w.capacity.probed != 0.925290625 {
		t.Errorf("slower readings lowered a settled figure: kept %v", w.capacity.probed)
	}
	if got := w.capacity.estimator.Figure(); got != figure {
		t.Errorf("the settled figure moved from %v to %v", figure, got)
	}
}
