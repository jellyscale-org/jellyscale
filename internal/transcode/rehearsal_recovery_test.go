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

	// Once idle past reprobeConfirm, pass 1 updates to the settled 0.753x reading
	// (still < 1.0x, so passes continue up to maxRehearsalConfirmPasses before confirming).
	kernel.mu.Lock()
	kernel.rehearse = 0.753 / rehearsalToFilm
	kernel.mu.Unlock()
	confirmAt := start.Add(reprobeConfirm)
	w.reprobe(context.Background(), confirmAt, notExtracting)

	classes = w.classFigures()
	wantNear(t, "updated rehearsal on pass 1", classes[rehearsalKey], 0.753, 1e-9)
	if classes[rehearsalUnconfirmedKey] != 1 {
		t.Fatalf("still-restricting reading cleared %s after only 1 pass: %v", rehearsalUnconfirmedKey, classes)
	}
	if !strings.Contains(log.String(), "transcode tone-map rehearsal updated") {
		t.Errorf("expected rehearsal updated log line, got:\n%s", log.String())
	}

	// Remaining bounded passes settle below real time and clear unconfirmed.
	for i := 2; i <= maxRehearsalConfirmPasses; i++ {
		confirmAt = confirmAt.Add(reprobeConfirm)
		w.reprobe(context.Background(), confirmAt, notExtracting)
	}
	classes = w.classFigures()
	wantNear(t, "confirmed rehearsal", classes[rehearsalKey], 0.753, 1e-9)
	if _, stillUnconfirmed := classes[rehearsalUnconfirmedKey]; stillUnconfirmed {
		t.Fatalf("class figures still carry %s after %d passes: %v", rehearsalUnconfirmedKey, maxRehearsalConfirmPasses, classes)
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

func TestContentionClearingOnLaterEarlyPassConfirmsImmediately(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldClassCores()
	at := w.capacity.probedAt

	// Pass 1 still sees startup contention (0.58x); stays unconfirmed for another pass.
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
	if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
		t.Fatalf("pass 1 should remain unconfirmed while still restricting: %v", w.classFigures())
	}
	if got := w.reprobeInterval(); got != reprobeConfirm {
		t.Fatalf("reprobeInterval after pass 1 = %v, want %v", got, reprobeConfirm)
	}

	// Pass 2 sees contention cleared (>= 1.0x); clears restriction and falls back to hourly immediately.
	kernel.mu.Lock()
	kernel.rehearse = 1.1 / rehearsalToFilm
	kernel.mu.Unlock()
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
	classes := w.classFigures()
	if _, restricted := classes[rehearsalKey]; restricted {
		t.Fatalf("expected pass 2 to clear %s: %v", rehearsalKey, classes)
	}
	if _, unconfirmed := classes[rehearsalUnconfirmedKey]; unconfirmed {
		t.Fatalf("expected pass 2 to clear %s: %v", rehearsalUnconfirmedKey, classes)
	}
	if got := w.reprobeInterval(); got != reprobeEvery {
		t.Fatalf("reprobeInterval after pass 2 recovery = %v, want hourly %v", got, reprobeEvery)
	}
}

func TestAConfirmationRehearsalStillSlowClearsUnconfirmed(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.heldClassCores()
	at := w.capacity.probedAt

	for i := 1; i < maxRehearsalConfirmPasses; i++ {
		at = at.Add(reprobeConfirm)
		w.reprobe(context.Background(), at, notExtracting)
		if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
			t.Fatalf("pass %d cleared %s early: %v", i, rehearsalUnconfirmedKey, w.classFigures())
		}
	}
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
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
	t.Run("extraction starts beside rehearsal", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
		var log bytes.Buffer
		w := probedWorker(kernel, &log)
		w.heldClassCores()
		start := w.capacity.probedAt

		calls := 0
		disturbed := func(time.Duration) bool {
			calls++
			return calls >= 3
		}
		w.reprobe(context.Background(), start.Add(reprobeConfirm), disturbed)
		if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
			t.Fatalf("disturbed rehearsal cleared unconfirmed flag: %v", w.classFigures())
		}
		if !strings.Contains(log.String(), "transcode tone-map rehearsal ignored") {
			t.Errorf("expected ignored rehearsal log line, got:\n%s", log.String())
		}
		if got := w.reprobeInterval(); got != reprobeConfirm {
			t.Fatalf("reprobeInterval after disturbed rehearsal = %v, want %v", got, reprobeConfirm)
		}
	})

	t.Run("job starts beside rehearsal", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
		var log bytes.Buffer
		w := probedWorker(kernel, &log)
		w.heldClassCores()
		start := w.capacity.probedAt

		kernel.duringRehearse = func() {
			w.liveMu.Lock()
			w.live = map[int64]liveJob{1: {}}
			w.liveMu.Unlock()
		}
		w.reprobe(context.Background(), start.Add(reprobeConfirm), notExtracting)
		if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
			t.Fatalf("rehearsal beside a running job cleared unconfirmed flag: %v", w.classFigures())
		}
		if !strings.Contains(log.String(), "transcode tone-map rehearsal ignored") {
			t.Errorf("expected ignored rehearsal log line, got:\n%s", log.String())
		}
		if w.capacity.rehearsalConfirmPasses != 0 {
			t.Fatalf("disturbed rehearsal consumed a confirmation pass: got %d", w.capacity.rehearsalConfirmPasses)
		}
	})
}

func TestAFailingConfirmationRehearsalFallsBackToHourly(t *testing.T) {
	t.Run("repeated rehearsal errors clear unconfirmed after bounded passes", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
		var log bytes.Buffer
		w := probedWorker(kernel, &log)
		w.heldClassCores()
		at := w.capacity.probedAt

		kernel.mu.Lock()
		kernel.rehearseErr = errors.New("ffmpeg unavailable")
		kernel.mu.Unlock()
		for i := 1; i < maxRehearsalConfirmPasses; i++ {
			at = at.Add(reprobeConfirm)
			w.reprobe(context.Background(), at, notExtracting)
			if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
				t.Fatalf("pass %d cleared %s before exhausting bounded passes", i, rehearsalUnconfirmedKey)
			}
			if got := w.reprobeInterval(); got != reprobeConfirm {
				t.Fatalf("pass %d reprobeInterval = %v, want %v", i, got, reprobeConfirm)
			}
		}
		at = at.Add(reprobeConfirm)
		w.reprobe(context.Background(), at, notExtracting)
		if _, stillUnconfirmed := w.classFigures()[rehearsalUnconfirmedKey]; stillUnconfirmed {
			t.Fatalf("exhausted rehearsal errors left %s set: %v", rehearsalUnconfirmedKey, w.classFigures())
		}
		if got := w.reprobeInterval(); got != reprobeEvery {
			t.Fatalf("reprobeInterval after exhausted rehearsal errors = %v, want hourly %v", got, reprobeEvery)
		}
	})

	t.Run("repeated probe errors clear unconfirmed after bounded passes", func(t *testing.T) {
		kernel := &fakeKernel{cpus: 4, bound: boundQuota, rehearse: 0.58 / rehearsalToFilm}
		var log bytes.Buffer
		w := probedWorker(kernel, &log)
		w.heldClassCores()
		at := w.capacity.probedAt

		kernel.mu.Lock()
		kernel.probeErr = errors.New("probe failed")
		kernel.mu.Unlock()
		for i := 1; i < maxRehearsalConfirmPasses; i++ {
			at = at.Add(reprobeConfirm)
			w.reprobe(context.Background(), at, notExtracting)
			if w.classFigures()[rehearsalUnconfirmedKey] != 1 {
				t.Fatalf("pass %d cleared %s before exhausting bounded passes", i, rehearsalUnconfirmedKey)
			}
		}
		at = at.Add(reprobeConfirm)
		w.reprobe(context.Background(), at, notExtracting)
		if _, stillUnconfirmed := w.classFigures()[rehearsalUnconfirmedKey]; stillUnconfirmed {
			t.Fatalf("exhausted probe errors left %s set: %v", rehearsalUnconfirmedKey, w.classFigures())
		}
		if !w.capacity.probeConfirmed {
			t.Fatal("probe failure did not mark probeConfirmed")
		}
		if got := w.reprobeInterval(); got != reprobeEvery {
			t.Fatalf("reprobeInterval after exhausted probe errors = %v, want hourly %v", got, reprobeEvery)
		}
	})
}

func TestRehearsalOnlyEarlyPassDoesNotLowerCores(t *testing.T) {
	// Start-up CPU probe is healthy (4.0 cores), start-up rehearsal is slow (0.58x).
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 0.53, rehearse: 0.58 / rehearsalToFilm}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldCapacity()
	if !w.capacity.probeConfirmed {
		t.Fatal("healthy start-up probe should already be confirmed")
	}
	at := w.capacity.probedAt

	// During the early rehearsal-only confirmation pass, a busy CPU probe reading
	// (1.06, half speed) must NOT halve the worker's cores.
	kernel.mu.Lock()
	kernel.probe = 1.06
	kernel.mu.Unlock()
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
	if w.capacity.probed != 0.53 || len(w.capacity.probeWindow) != 1 {
		t.Fatalf("early rehearsal-only pass lowered or recorded slow probe: probed=%v window=%v", w.capacity.probed, w.capacity.probeWindow)
	}
	if got := w.capacity.estimator.Figure(); math.Abs(got-4) > 1e-9 {
		t.Fatalf("early rehearsal-only pass lowered cores from 4 to %v", got)
	}

	// Repeated faster probe readings during early passes are adopted; a single one is not.
	kernel.mu.Lock()
	kernel.probe = 0.50
	kernel.mu.Unlock()
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
	if w.capacity.probed != 0.53 {
		t.Fatalf("early rehearsal-only pass adopted single faster probe 0.50: kept %v", w.capacity.probed)
	}
	at = at.Add(reprobeConfirm)
	w.reprobe(context.Background(), at, notExtracting)
	if w.capacity.probed != 0.50 {
		t.Fatalf("early rehearsal-only passes ignored repeated faster probe 0.50: kept %v", w.capacity.probed)
	}
}

func TestTestedClassStopsEarlyReprobes(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 0.53, rehearse: 0.58 / rehearsalToFilm}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldClassCores()
	if got := w.reprobeInterval(); got != reprobeConfirm {
		t.Fatalf("expected early confirmation interval before class is tested, got %v", got)
	}
	w.capacity.estimators[rehearsedClass].settled = true
	if got := w.reprobeInterval(); got != reprobeEvery {
		t.Fatalf("expected hourly interval once %s is tested, got %v", rehearsedClass, got)
	}
	classes := w.classFigures()
	if _, ok := classes[rehearsalKey]; ok {
		t.Fatalf("expected %s to clear once class is tested: %v", rehearsalKey, classes)
	}
	if _, ok := classes[rehearsalUnconfirmedKey]; ok {
		t.Fatalf("expected %s to clear once class is tested: %v", rehearsalUnconfirmedKey, classes)
	}
}

func TestDerived720pSamplesDoNotClearRehearsalOrRaiseClassRating(t *testing.T) {
	kernel := &fakeKernel{cpus: 4, bound: boundQuota, probe: 0.53, rehearse: 0.80 / rehearsalToFilm}
	w := probedWorker(kernel, &bytes.Buffer{})
	w.heldClassCores()

	spec720 := playback.Spec{
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		Width:        1280,
		Height:       720,
		VideoBitrate: 5_529_600,
		AudioBitrate: 192_000,
		ToneMap:      playback.PQ,
	}
	if got := spec720.CapacityClass(); got != rehearsedClass {
		t.Fatalf("720p CapacityClass() = %q, want %q so admission and rehearsal still apply", got, rehearsedClass)
	}
	if !spec720.DerivedPrice() {
		t.Fatal("720p DerivedPrice() = false, want true")
	}
	w.track(claimed{ID: 7, Spec: spec720})
	live := w.live[7]
	if !live.provisional || live.class != rehearsedClass {
		t.Fatalf("tracked 720p job = {provisional:%v class:%q}, want {provisional:true class:%q}", live.provisional, live.class, rehearsedClass)
	}

	// Feed samples that would otherwise settle live-tonemap-4k and drop rehearsal.
	at := time.Now()
	for range samplesToRise {
		at = at.Add(3 * time.Second)
		sample := learnSample{
			At:        at,
			Demand:    4,
			Allotment: 4,
			Jobs: []learnJob{{
				Price:       spec720.Cost(),
				Speed:       1.4,
				Age:         time.Minute,
				Provisional: live.provisional,
				Class:       live.class,
			}},
		}
		w.capacity.estimator.Observe(sample)
		w.observeClass(sample)
	}
	classes := w.classFigures()
	if _, ok := classes[rehearsalKey]; !ok {
		t.Fatalf("720p samples unexpectedly cleared %s: %v", rehearsalKey, classes)
	}
	if w.capacity.estimators[rehearsedClass].tested() {
		t.Fatalf("720p samples unexpectedly settled %s estimator", rehearsedClass)
	}
	node := capNode{ID: "w", Cores: 4, Start: 4, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB, Classes: classes}
	job1080 := capJob{ID: 8, Cost: 3.6, Class: rehearsedClass, Memory: 2 * playback.GiB, Scratch: playback.GiB}
	if adm := judge([]capNode{node}, nil, job1080); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("judge(1080p) after 720p samples = %+v, want %q", adm, playback.NoWorkerHoldsIt)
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

	// Quiet readings confirm full speed across two reprobeConfirm passes before falling back to hourly.
	kernel.mu.Lock()
	kernel.probe = 0.53
	kernel.mu.Unlock()
	confirmAt := start.Add(reprobeConfirm)
	w.reprobe(context.Background(), confirmAt, notExtracting)
	if got := w.reprobeInterval(); got != reprobeConfirm {
		t.Fatalf("reprobeInterval after 1st quiet pass = %v, want %v", got, reprobeConfirm)
	}
	wantNear(t, "figure after 1st quiet pass", w.capacity.estimator.Figure(), before, 1e-9)
	confirmAt = confirmAt.Add(reprobeConfirm)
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
