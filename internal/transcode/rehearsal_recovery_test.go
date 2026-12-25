package transcode

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func unconfirmedRehearsed(n capNode, speed float64) capNode {
	n.Classes = map[string]float64{
		rehearsalKey:            speed,
		rehearsalUnconfirmedKey: 1,
	}
	return n
}

func TestARestrictingStartupRehearsalConfirmsFastAndFallsBackToHourly(t *testing.T) {
	// 0.58x film speed corresponds to 0.58 / 0.6 raw rehearsal speed.
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.heldClassCores()
	start := w.capacity.probedAt

	classes := w.classFigures()
	wantNear(t, "initial rehearsal", classes[rehearsalKey], 0.58, 1e-9)
	if classes[rehearsalUnconfirmedKey] != 1 {
		t.Fatalf("initial class figures = %v, want %s=1", classes, rehearsalUnconfirmedKey)
	}

	// Before the confirmation delay, reprobe does not run.
	w.reprobe(context.Background(), start.Add(reprobeConfirm-time.Second), notExtracting)
	if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
		t.Fatal("rehearsal confirmed before reprobeConfirm elapsed")
	}

	// Once idle past reprobeConfirm, reprobe updates to the settled reading and clears unconfirmed.
	kernel.mu.Lock()
	kernel.rehearse = 0.753 / rehearsalToFilm
	kernel.mu.Unlock()
	confirmAt := start.Add(reprobeConfirm)
	w.reprobe(context.Background(), confirmAt, notExtracting)

	classes = w.classFigures()
	wantNear(t, "confirmed rehearsal", classes[rehearsalKey], 0.753, 1e-9)
	if _, stillUnconfirmed := classes[rehearsalUnconfirmedKey]; stillUnconfirmed {
		t.Fatalf("class figures still carry %s after confirmation: %v", rehearsalUnconfirmedKey, classes)
	}
	if !strings.Contains(log.String(), "transcode tone-map rehearsal updated") {
		t.Errorf("expected rehearsal updated log line, got:\n%s", log.String())
	}

	// After confirmation, reprobe falls back to the hourly interval.
	kernel.mu.Lock()
	kernel.rehearse = 2.0
	kernel.mu.Unlock()
	w.reprobe(context.Background(), confirmAt.Add(reprobeConfirm), notExtracting)
	wantNear(t, "rehearsal before hourly reprobe", w.classFigures()[rehearsalKey], 0.753, 1e-9)

	w.reprobe(context.Background(), confirmAt.Add(reprobeEvery), notExtracting)
	if _, stillRestricted := w.classFigures()[rehearsalKey]; stillRestricted {
		t.Fatalf("expected hourly reprobe to clear restriction, got %v", w.classFigures())
	}
}

func TestAConfirmationRehearsalStillSlowClearsUnconfirmed(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.heldClassCores()
	start := w.capacity.probedAt

	w.reprobe(context.Background(), start.Add(reprobeConfirm), notExtracting)
	classes := w.classFigures()
	wantNear(t, "confirmed slow rehearsal", classes[rehearsalKey], 0.58, 1e-9)
	if _, stillUnconfirmed := classes[rehearsalUnconfirmedKey]; stillUnconfirmed {
		t.Fatalf("expected confirmation to clear %s: %v", rehearsalUnconfirmedKey, classes)
	}
	if !strings.Contains(log.String(), "transcode tone-map rehearsal confirmed below real time") {
		t.Errorf("expected confirmed-below-real-time warning, got:\n%s", log.String())
	}
}

func TestADisturbedConfirmationRehearsalStaysUnconfirmed(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.heldClassCores()
	start := w.capacity.probedAt

	// Mark an extraction starting while the rehearsal runs (second extracting call).
	calls := 0
	disturbed := func(time.Duration) bool {
		calls++
		return calls >= 3
	}
	w.reprobe(context.Background(), start.Add(reprobeConfirm), disturbed)
	classes := w.classFigures()
	if classes[rehearsalUnconfirmedKey] != 1 {
		t.Fatalf("disturbed rehearsal cleared unconfirmed flag: %v", classes)
	}
	if !strings.Contains(log.String(), "transcode tone-map rehearsal ignored") {
		t.Errorf("expected ignored rehearsal log line, got:\n%s", log.String())
	}
	// Because it was disturbed, the worker still retries on the short interval.
	if got := w.reprobeInterval(); got != reprobeConfirm {
		t.Fatalf("reprobeInterval after disturbed rehearsal = %v, want %v", got, reprobeConfirm)
	}
}

func TestAFailingConfirmationRehearsalFallsBackToHourly(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.heldClassCores()
	start := w.capacity.probedAt

	kernel.mu.Lock()
	kernel.rehearseErr = errors.New("ffmpeg unavailable")
	kernel.mu.Unlock()
	w.reprobe(context.Background(), start.Add(reprobeConfirm), notExtracting)

	if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
		t.Fatalf("failed confirmation cleared %s: %v", rehearsalUnconfirmedKey, w.classFigures())
	}
	if got := w.reprobeInterval(); got != reprobeEvery {
		t.Fatalf("reprobeInterval after failed confirmation = %v, want hourly %v", got, reprobeEvery)
	}
}

func TestASlowStartupProbeConfirmsFastAndFallsBackToHourly(t *testing.T) {
	// Score 1.03 produces speed = 0.53 / 1.03 < 1 (slow startup contention).
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 1.03, rehearse: 3}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	before, _ := w.heldCapacity()
	start := w.capacity.probedAt
	if got := w.reprobeInterval(); got != reprobeConfirm {
		t.Fatalf("reprobeInterval after slow probe = %v, want %v", got, reprobeConfirm)
	}

	// Quiet reading recovers full speed within reprobeConfirm.
	kernel.mu.Lock()
	kernel.probe = 0.53
	kernel.mu.Unlock()
	confirmAt := start.Add(reprobeConfirm)
	w.reprobe(context.Background(), confirmAt, notExtracting)
	if got := w.capacity.estimator.Figure(); math.Abs(got-4) > 1e-9 {
		t.Fatalf("figure after probe recovery = %v (was %v), want 4", got, before)
	}
	if got := w.reprobeInterval(); got != reprobeEvery {
		t.Fatalf("reprobeInterval after probe confirmation = %v, want hourly %v", got, reprobeEvery)
	}
}

func TestAFastStartupProbeAndRehearsalUseHourlyReprobe(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 0.53, rehearse: 3}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldCapacity()
	if got := w.reprobeInterval(); got != reprobeEvery {
		t.Fatalf("reprobeInterval for healthy startup = %v, want hourly %v", got, reprobeEvery)
	}
}

func TestUnconfirmedRehearsalAdmissionTruth(t *testing.T) {
	job := capJob{ID: 1, Cost: 3.6, Class: rehearsedClass, Memory: 2 * playback.GiB, Scratch: playback.GiB}
	capable := func(id string, cores float64) capNode {
		return capNode{ID: id, Cores: cores, Start: cores, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB}
	}

	cases := []struct {
		name            string
		nodes           []capNode
		wantReason      string
		wantUnconfirmed bool
	}{
		{
			name:            "single capable worker with unconfirmed slow rehearsal",
			nodes:           []capNode{unconfirmedRehearsed(capable("a", 4), 0.58)},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: true,
		},
		{
			name:            "single capable worker with confirmed slow rehearsal",
			nodes:           []capNode{rehearsed(capable("a", 4), 0.58)},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: false,
		},
		{
			name: "pair where both are unconfirmed slow with enough share cores",
			nodes: []capNode{
				unconfirmedRehearsed(capable("a", 2.5), 0.58),
				unconfirmedRehearsed(capable("b", 2.5), 0.58),
			},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: true,
		},
		{
			name: "pair where one is confirmed slow and one is unconfirmed slow",
			nodes: []capNode{
				rehearsed(capable("a", 2.5), 0.58),
				unconfirmedRehearsed(capable("b", 2.5), 0.58),
			},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: false,
		},
		{
			name:            "worker lacking cores even without unconfirmed rehearsal",
			nodes:           []capNode{unconfirmedRehearsed(capable("a", 2.0), 0.58)},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: false,
		},
		{
			name: "worker lacking memory even without unconfirmed rehearsal",
			nodes: []capNode{unconfirmedRehearsed(capNode{
				ID: "a", Cores: 4, Start: 4, Memory: playback.GiB, Scratch: 4 * playback.GiB,
			}, 0.58)},
			wantReason:      playback.NoWorkerHasTheMemory,
			wantUnconfirmed: false,
		},
		{
			name: "worker lacking scratch even without unconfirmed rehearsal",
			nodes: []capNode{unconfirmedRehearsed(capNode{
				ID: "a", Cores: 4, Start: 4, Memory: 4 * playback.GiB, Scratch: 100 * playback.MiB,
			}, 0.58)},
			wantReason:      playback.NoWorkerHasTheScratch,
			wantUnconfirmed: false,
		},
		{
			name: "mixed cluster: small-RAM worker beside unconfirmed slow capable worker",
			nodes: []capNode{
				{ID: "a", Cores: 4, Start: 4, Memory: playback.GiB, Scratch: 4 * playback.GiB},
				unconfirmedRehearsed(capable("b", 4), 0.58),
			},
			wantReason:      playback.NoWorkerHoldsIt,
			wantUnconfirmed: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := judge(c.nodes, nil, job)
			if got.Reason != c.wantReason || got.UnconfirmedRehearsal != c.wantUnconfirmed {
				t.Errorf("judge = {Reason: %q, UnconfirmedRehearsal: %v, Text: %q}, want {Reason: %q, UnconfirmedRehearsal: %v}",
					got.Reason, got.UnconfirmedRehearsal, got.Text, c.wantReason, c.wantUnconfirmed)
			}
			if c.wantUnconfirmed && !strings.Contains(got.Text, "unconfirmed") {
				t.Errorf("expected refusal text to mention unconfirmed: %q", got.Text)
			}
		})
	}
}
