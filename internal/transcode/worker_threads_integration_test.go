//go:build integration

package transcode

import (
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// A worker builds its tone-map Command runs through encoderForWorker with the
// CPUs its kernel allots, so half a CPU caps x264 to 1 thread; SDR runs carry no
// -threads. Mutants: calling encoderFor in Worker.encode, or using
// runtime.NumCPU instead of the kernel's allotment.
func TestWorkerCapsCommandThreadsForToneMap(t *testing.T) {
	logged := logFFmpeg(t)
	r := newRig(t, nil)
	j := r.jobs(t)

	// The tone-map job holds the worker's slots until it finishes, so stop it
	// after its first segment and start a worker for the SDR job.
	stop := r.worker(t, func(w *Worker) { w.Kernel = &fakeKernel{cpus: 0.5} })
	r.spec.ToneMap = playback.PQ
	r.hash = r.spec.Hash()
	if _, err := r.fetch(t, j, psid(0), 0); err != nil {
		t.Fatalf("tone-map segment: %v", err)
	}
	stop()
	r.spec.ToneMap = ""
	r.hash = r.spec.Hash()
	r.worker(t, func(w *Worker) { w.Kernel = &fakeKernel{cpus: 0.5} })
	if _, err := r.fetch(t, j, psid(1), 0); err != nil {
		t.Fatalf("SDR segment: %v", err)
	}

	var tone, sdr []string
	for _, line := range logged() {
		if !strings.Contains(line, "libx264") || !strings.Contains(line, "-progress pipe:1") {
			continue
		}
		if strings.Contains(line, "tonemap=hable") {
			tone = append(tone, line)
		} else {
			sdr = append(sdr, line)
		}
	}
	if len(tone) != 1 || len(sdr) != 1 {
		t.Fatalf("got %d tone-map and %d SDR x264 commands, want one of each: %v", len(tone), len(sdr), logged())
	}
	if !strings.Contains(" "+tone[0]+" ", " -threads 1 ") {
		t.Errorf("tone-map command lacks -threads 1: %s", tone[0])
	}
	if strings.Contains(" "+sdr[0]+" ", " -threads ") {
		t.Errorf("SDR command has -threads: %s", sdr[0])
	}
}
