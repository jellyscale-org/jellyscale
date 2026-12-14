package transcode

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Downward API's declared CPU, not the host's processor count or a probe's extrapolation, is what the
// worker counts: a limit wins over a request, and the probe only calibrates the declared cores.
func TestDeclaredCPUEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  float64
		ok    bool
	}{
		{"4", 4, true}, {"2.5", 2.5, true}, {"500m", 0.5, true}, {"", 0, false}, {"max", 0, false}, {"0", 0, false},
	} {
		if got, ok := parseCPU(tc.value); got != tc.want || ok != tc.ok {
			t.Errorf("parseCPU(%q) = %v, %v; want %v, %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
	t.Setenv(cpuLimitEnv, "3")
	t.Setenv(cpuRequestEnv, "2")
	if cores, from := declaredCPU(); cores != 3 || from != "limit" {
		t.Errorf("declaredCPU() = %v, %q; want 3, limit", cores, from)
	}
	t.Setenv(cpuLimitEnv, "")
	if cores, from := declaredCPU(); cores != 2 || from != "request" {
		t.Errorf("declaredCPU() = %v, %q; want 2, request", cores, from)
	}
	t.Setenv(cpuRequestEnv, "")
	if cores, from := declaredCPU(); cores != 0 || from != "" {
		t.Errorf("declaredCPU() = %v, %q; want none", cores, from)
	}
}

func declaredWorker(t *testing.T, limit, request string, kernel *fakeKernel) (*Worker, *bytes.Buffer) {
	t.Helper()
	t.Setenv(cpuLimitEnv, limit)
	t.Setenv(cpuRequestEnv, request)
	var log bytes.Buffer
	w := probedWorker(kernel, &log)
	w.initCapacity()
	return w, &log
}

func TestADeclaredLimitWinsOverTheRequestAndTheProbeOnlyCalibrates(t *testing.T) {
	// 12 host CPUs, a request of 2 and a limit of 3, whose SMT pair is worth half a reference core.
	w, log := declaredWorker(t, "3", "2", &fakeKernel{cpus: 12, probe: 1.06})
	cores, source := w.heldCapacity()
	wantNear(t, "the declared start", cores, 1.5, 1e-9)
	if source != sourceDeclared {
		t.Errorf("source %q, want declared", source)
	}
	if got := w.most(); got != 3 {
		t.Errorf("the ceiling is %v, want the declared 3", got)
	}
	wantNear(t, "the floor", w.capacity.estimator.floor, 1.5/8, 1e-9)
	if e := w.capacity.estimator; !e.lowerOnly || e.most != 1.5 || e.high != 3 {
		t.Errorf("the estimator is %+v, want lowerOnly, most 1.5 and high 3", e)
	}
	w.SayCapacity()
	if !strings.Contains(log.String(), "source=declared") || !strings.Contains(log.String(), "CPU limit is 3 cores") {
		t.Errorf("the start line does not say the declared figure: %s", log.String())
	}
	// A faster probe is relative calibration only: it cannot count more than the declared cores.
	w.capacity.speed = 1
	if got := w.cores(); got != 3 {
		t.Errorf("a fast probe counted %v, want no more than the declared 3", got)
	}
}

func TestADeclaredRequestIsTheCapacityWhenThereIsNoLimit(t *testing.T) {
	w, _ := declaredWorker(t, "", "2", &fakeKernel{cpus: 12})
	cores, source := w.heldCapacity()
	if cores != 2 || source != sourceDeclared {
		t.Errorf("the start is %v, %q; want 2, declared", cores, source)
	}
	if got := w.most(); got != 2 {
		t.Errorf("the ceiling is %v, want the declared 2", got)
	}
}

func TestAWorkerThatDeclaresNothingKeepsTheHalfStartAndWarns(t *testing.T) {
	w, log := declaredWorker(t, "", "", &fakeKernel{cpus: 12})
	cores, source := w.heldCapacity()
	if cores != 6 || source != sourceAssumed {
		t.Errorf("the start is %v, %q; want half the 12 processors, assumed", cores, source)
	}
	if !strings.Contains(log.String(), "transcode capacity is assumed from the processors") ||
		!strings.Contains(log.String(), "set requests.cpu or limits.cpu") {
		t.Errorf("no clear warning about the missing declaration: %s", log.String())
	}
}

// Learning from jobs may only lower a declared figure; an idle gap may return it, but never above the declared cores.
func TestADeclaredFigureLearnsOnlyDownAndAnIdleGapReturnsOnlyToIt(t *testing.T) {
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
		t.Error("an idle gap did not return the figure")
	}
	if got := e.Figure(); got != 3 {
		t.Errorf("the idle gap returned %v, want only the declared 3", got)
	}
	if rose := e.Tick(tl.now.Add(4 * e.firstGap)); rose {
		t.Error("an idle gap raised the figure above the declared cores")
	}
}

// A worker with only a CPU request takes no new job while its CPUs are wanted: PSI's "some avg10" over the
// documented limit, or a running job below real time where PSI is missing.
func TestTheAdmissionGuardSkipsPressuredWorkersAndFallsBackToJobSpeeds(t *testing.T) {
	t.Setenv(cpuLimitEnv, "")
	t.Setenv(cpuRequestEnv, "2")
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
