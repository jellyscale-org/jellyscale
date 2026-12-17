package transcode

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Downward API's declared CPU request, not the host's processor count or a probe's extrapolation, is what the
// worker counts: the probe only calibrates the declared cores, and a missing or malformed value is no declaration.
func TestDeclaredCPUEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  float64
		ok    bool
	}{
		{"4000", 4, true}, {"2500", 2.5, true}, {"1500m", 1.5, true}, {"500", 0.5, true},
		{"", 0, false}, {"max", 0, false}, {"0", 0, false}, {"-1000", 0, false},
		{"Inf", 0, false}, {"+Inf", 0, false}, {"-Inf", 0, false}, {"NaN", 0, false},
		{"1e308", 0, false}, {"1e-322m", 0, false}, {"1e-320", 0, false},
	} {
		if got, ok := parseCPU(tc.value); got != tc.want || ok != tc.ok {
			t.Errorf("parseCPU(%q) = %v, %v; want %v, %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
	t.Setenv(cpuRequestEnv, "2000")
	if cores, from := declaredCPU(12); cores != 2 || from != "request" {
		t.Errorf("declaredCPU(12) = %v, %q; want 2, request", cores, from)
	}
	if cores, from := declaredCPU(1); cores != 1 || from != "request" {
		t.Errorf("declaredCPU(1) = %v, %q; want the one CPU the process may use, request", cores, from)
	}
	t.Setenv(cpuRequestEnv, "")
	if cores, from := declaredCPU(12); cores != 0 || from != "" {
		t.Errorf("declaredCPU(12) = %v, %q; want none", cores, from)
	}
}

func declaredWorker(t *testing.T, request string, kernel *fakeKernel) (*Worker, *bytes.Buffer) {
	t.Helper()
	t.Setenv(cpuRequestEnv, request)
	var log bytes.Buffer
	return probedWorker(kernel, &log), &log
}

func TestADeclaredRequestIsTheCapacityAndTheProbeOnlyCalibrates(t *testing.T) {
	// 12 host CPUs, a request of 3, whose SMT pair is worth half a reference core.
	w, log := declaredWorker(t, "3000", &fakeKernel{cpus: 12, probe: 1.06})
	cores, source := w.heldCapacity()
	wantNear(t, "the declared start", cores, 1.5, 1e-9)
	if source != sourceDeclared {
		t.Errorf("source %q, want declared", source)
	}
	if got := w.most(); got != 3 {
		t.Errorf("the ceiling is %v, want the declared 3", got)
	}
	wantNear(t, "the floor", w.capacity.estimator.floor, 1.5/8, 1e-9)
	if e := w.capacity.estimator; !e.lowerOnly || e.most != 1.5 || e.high != 1.5 {
		t.Errorf("the estimator has lowerOnly %v, most %v and high %v, want lowerOnly, 1.5 and the calibrated 1.5", e.lowerOnly, e.most, e.high)
	}
	w.SayCapacity()
	if !strings.Contains(log.String(), "source=declared") || !strings.Contains(log.String(), "CPU request is 3 cores") {
		t.Errorf("the start line does not say the declared figure: %s", log.String())
	}
	// A faster probe is relative calibration only: it cannot count more than the declared cores.
	w.capacity.speed = 1
	if got := w.cores(); got != 3 {
		t.Errorf("a fast probe counted %v, want no more than the declared 3", got)
	}
}

func TestADeclaredRequestIsNeverAboveTheProcessors(t *testing.T) {
	w, _ := declaredWorker(t, "12000", &fakeKernel{cpus: 4})
	if cores, source := w.heldCapacity(); cores != 4 || source != sourceDeclared {
		t.Errorf("a 12000m request on 4 CPUs starts at %v, %q; want 4, declared", cores, source)
	}
}

func TestADeclaredRequestWithAMatchingCeilingIsCountedAsWritten(t *testing.T) {
	w, log := declaredWorker(t, "3000", &fakeKernel{cpus: 12})
	w.Cores = 3 // At the declaration, not just below it.
	if cores, source := w.heldCapacity(); cores != 3 || source != sourceCeiling {
		t.Errorf("worker.cores at the declared 3 starts at %v, %q; want 3, ceiling", cores, source)
	}
	if strings.Contains(log.String(), "transcode capacity is assumed from the processors") {
		t.Errorf("a ceiling warned about a missing declaration: %s", log.String())
	}
}

func TestAWorkerThatDeclaresNothingKeepsTheHalfStartAndWarns(t *testing.T) {
	w, log := declaredWorker(t, "", &fakeKernel{cpus: 12})
	cores, source := w.heldCapacity()
	if cores != 6 || source != sourceAssumed {
		t.Errorf("the start is %v, %q; want half the 12 processors, assumed", cores, source)
	}
	if !strings.Contains(log.String(), "transcode capacity is assumed from the processors") ||
		!strings.Contains(log.String(), "set requests.cpu") {
		t.Errorf("no clear warning about the missing declaration: %s", log.String())
	}
}

func TestACeilingWithoutADeclarationDoesNotWarnAboutAMissingDeclaration(t *testing.T) {
	w, log := declaredWorker(t, "", &fakeKernel{cpus: 12})
	w.Cores = 2.5
	if cores, source := w.heldCapacity(); cores != 2.5 || source != sourceCeiling {
		t.Errorf("the start is %v, %q; want the ceiling 2.5", cores, source)
	}
	if strings.Contains(log.String(), "transcode capacity is assumed from the processors") {
		t.Errorf("a ceiling warned about a missing declaration: %s", log.String())
	}
}

// An idle declared worker never rises above the calibrated start: the raw request is not a target.
func TestAnIdleDeclaredWorkerNeverRisesAboveItsCalibratedStart(t *testing.T) {
	e := newCapacityEstimator(1.5, sourceDeclared, defaultLease, learnEpoch)
	e.Declare(3)
	if e.high != 1.5 {
		t.Fatalf("the timed rise's target is %v, want the calibrated 1.5", e.high)
	}
	if rose := e.Tick(learnEpoch.Add(2 * e.firstGap)); rose {
		t.Errorf("an idle gap raised the figure from %v to %v", 1.5, e.Figure())
	}
}

// Learning from jobs may only lower a declared figure; an idle gap returns it to the calibrated start.
func TestADeclaredFigureLearnsOnlyDownAndAnIdleGapReturnsOnlyToItsCalibratedStart(t *testing.T) {
	e := newCapacityEstimator(1.5, sourceDeclared, defaultLease, learnEpoch)
	e.Declare(3)
	tl := &sampleRun{e: e, now: learnEpoch}
	tl.feed(samplesToLower, func(at time.Time) learnSample {
		return starvedSample(at, jobAt(3.2, 0.5))
	})
	lowered := e.Figure()
	if lowered >= 1.5 {
		t.Fatalf("the slow samples did not lower the figure from 1.5: %v", lowered)
	}
	tl.feed(samplesToRise, func(at time.Time) learnSample {
		return starvedSample(at, jobAt(3.2, 2.0))
	})
	if got := e.Figure(); got != lowered {
		t.Errorf("fast samples raised a declared figure from %v to %v", lowered, got)
	}
	if rose := e.Tick(tl.now.Add(2 * e.firstGap)); !rose {
		t.Fatal("an idle gap did not return the figure")
	}
	wantNear(t, "the figure after the idle gap", e.Figure(), 1.5, 1e-9)
	if rose := e.Tick(tl.now.Add(4 * e.firstGap)); rose {
		t.Error("an idle gap raised the figure above the calibrated start")
	}
}

// A faster hourly reprobe raises the start, and the figure with it, toward the request.
func TestAFasterHourlyReprobeRaisesADeclaredFigureTowardTheRequest(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 1.06}
	w, _ := declaredWorker(t, "3000", kernel)
	if cores, _ := w.heldCapacity(); cores != 1.5 {
		t.Fatalf("the first calibrated start is %v, want 1.5", cores)
	}
	kernel.probe = 0.795 // Two thirds of the reference: 3 * 0.53/0.795 = 2.
	w.reprobe(t.Context(), w.capacity.probedAt.Add(2*time.Hour), notExtracting)
	wantNear(t, "the figure after a faster reprobe", w.capacity.estimator.Figure(), 2, 1e-9)
	wantNear(t, "the timed rise's target", w.capacity.estimator.high, 2, 1e-9)
	kernel.probe = 0.53 // Reference speed: the start reaches the whole request.
	w.reprobe(t.Context(), w.capacity.probedAt.Add(3*time.Hour), notExtracting)
	wantNear(t, "the figure at the request", w.capacity.estimator.Figure(), 3, 1e-9)
	wantNear(t, "the timed rise's target", w.capacity.estimator.high, 3, 1e-9)
}

// The first reprobe after a failed start probe lowers the figure; the idle tick on the same heartbeat
// must not undo it by snapping back to the request counted at the reference speed.
func TestAFirstReprobeAfterAFailedStartProbeIsNotUndoneByTheSameTick(t *testing.T) {
	kernel := &fakeKernel{cpus: 12, probe: 1.06, probeErr: os.ErrNotExist}
	w, _ := declaredWorker(t, "3000", kernel)
	if cores, _ := w.heldCapacity(); cores != 3 {
		t.Fatalf("a failed probe starts at %v, want the raw request 3", cores)
	}
	now := w.capacity.probedAt.Add(2 * time.Hour)
	kernel.probeErr = nil
	w.reprobe(t.Context(), now, notExtracting)
	wantNear(t, "the figure after the first reprobe", w.capacity.estimator.Figure(), 1.5, 1e-9)
	w.sampleCapacity(t.Context(), now)
	wantNear(t, "the figure after the same heartbeat's tick", w.capacity.estimator.Figure(), 1.5, 1e-9)
}

// A declared worker prices its paused jobs against the CPUs it was given, not the whole host.
func TestADeclaredWorkerPricesPausedJobsAgainstItsRequest(t *testing.T) {
	w, _ := declaredWorker(t, "2000", &fakeKernel{cpus: 12})
	now := time.Now()
	p := &progress{now: func() time.Time { return now }, began: now.Add(-30 * time.Second), samples: []sample{{0, 0}, {20, 20}}}
	w.liveMu.Lock()
	w.live = map[int64]liveJob{1: {cost: 1.4, progress: p}}
	w.liveMu.Unlock()
	sample, ok := w.sample(now)
	if !ok || sample.Allotment != 2 {
		t.Errorf("sample of a 2000m request on 12 CPUs: %v, %v; want allotment 2", sample.Allotment, ok)
	}
}

// A worker with only a CPU request takes no new job while its CPUs are wanted: PSI's "some avg10" over the
// documented limit, or a running job below real time even when PSI is below it.
func TestTheAdmissionGuardSkipsPressuredWorkersAndFallsBackToJobSpeeds(t *testing.T) {
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	running := func(speed float64) map[int64]liveJob {
		samples := []sample{{0, 0}}
		if speed > 0 {
			samples = append(samples, sample{speed * 2, 2})
		}
		return map[int64]liveJob{1: {cost: 2, progress: &progress{
			now: func() time.Time { return at }, began: at.Add(-2 * time.Second), samples: samples,
		}}}
	}
	for _, tc := range []struct {
		name     string
		pressure float64
		psi      bool
		speed    float64
		admit    bool
	}{
		{"a pressured cgroup", 20, true, 1.5, false},
		{"a quiet cgroup", 5, true, 1.5, true},
		{"PSI below the limit, a job below real time", 5, true, 0.5, false},
		{"PSI missing, a job below real time", 0, false, 0.5, false},
		{"PSI missing, jobs at real time", 0, false, 1, true},
		{"PSI missing, no speed yet", 0, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &Worker{Kernel: &fakeKernel{cpus: 12, pressure: tc.pressure, pressureOK: tc.psi}, live: running(tc.speed)}
			if got := w.admissionGuard(); got != tc.admit {
				t.Errorf("admissionGuard() = %v, want %v", got, tc.admit)
			}
		})
	}
}

// A worker that runs no job is not held out by its cgroup's pressure, which is then only the tail of the job it just
// ended: the next chunk of the play that job made would wait out PSI's ten-second average, and expire unclaimed.
func TestTheAdmissionGuardIgnoresThePressureOfAWorkerWithNoJob(t *testing.T) {
	w := &Worker{Kernel: &fakeKernel{cpus: 12, pressure: 80, pressureOK: true}}
	if !w.admissionGuard() {
		t.Error("an idle worker was guarded by PSI some avg10 of 80")
	}
}

// Copies and prepare jobs are not CPU-bound: a slow one must not keep the worker from claiming a transcode.
func TestACopyOrPrepareJobDoesNotBlockAClaim(t *testing.T) {
	at := time.Now()
	slowProgress := func() *progress {
		return &progress{now: func() time.Time { return at }, began: at.Add(-2 * time.Second), samples: []sample{{0, 0}, {1, 2}}}
	}
	for name, live := range map[string]map[int64]liveJob{
		"copy":    {1: {copied: true, progress: slowProgress()}},
		"prepare": {1: {prepare: true, progress: slowProgress()}},
	} {
		if got := (&Worker{live: live}).jobsAtRealTime(); !got {
			t.Errorf("a slow %s blocked the claim", name)
		}
	}
	if got := (&Worker{live: map[int64]liveJob{1: {progress: slowProgress()}}}).jobsAtRealTime(); got {
		t.Error("a slow transcode did not block the claim")
	}
}

// The kernel reads cgroup v2's cpu.pressure "some avg10", and says it is missing where PSI cannot be read.
func TestTheKernelReadsCPUPressureSomeAvg10(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "cgroup")
	group := filepath.Join(dir, "fs", "worker")
	if err := os.MkdirAll(group, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte("0::/worker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	k := &osKernel{cgroupFile: own, cgroupDir: filepath.Join(dir, "fs")}
	if _, ok := k.CPUPressure(); ok {
		t.Error("PSI is readable before a cpu.pressure file exists")
	}
	pressure := filepath.Join(group, "cpu.pressure")
	if err := os.WriteFile(pressure, []byte("some avg10=12.34 avg60=5.00 avg300=1.00 total=12345\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := k.CPUPressure(); !ok || got != 12.34 {
		t.Errorf("CPUPressure() = %v, %v; want 12.34, true", got, ok)
	}
}
