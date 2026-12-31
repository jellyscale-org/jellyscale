package transcode

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func classNode(id string, cores, start float64, classes map[string]float64) capNode {
	return capNode{ID: id, Cores: cores, Start: start, Memory: playback.GiB, Scratch: playback.GiB, Classes: classes}
}

func TestACapNodesClassFigureFallsBackToStartOrCores(t *testing.T) {
	legacy := capNode{Cores: 3.5, Start: 4}
	if got := legacy.capacity("live-sdr-hd"); got != 3.5 {
		t.Errorf("legacy row class capacity %g, want cores 3.5", got)
	}
	published := capNode{Cores: 4, Start: 4, Classes: map[string]float64{"live-sdr-hd": 3.2}}
	if got := published.capacity("live-sdr-hd"); got != 3.2 {
		t.Errorf("published class capacity %g, want 3.2", got)
	}
	if got := published.capacity("live-tonemap-4k"); got != 4 {
		t.Errorf("missing class capacity %g, want start 4", got)
	}
	// The overall learned figure caps every class, including a missing class
	// and one whose own rating is still at the start.
	lowered := capNode{Cores: 2.64, Start: 4, Classes: map[string]float64{"live-sdr-hd": 3.2, "live-tonemap-4k": 4}}
	if got := lowered.capacity("live-sdr-hd"); got != 2.64 {
		t.Errorf("published class above overall capacity %g, want overall 2.64", got)
	}
	if got := lowered.capacity("live-tonemap-4k"); got != 2.64 {
		t.Errorf("class at start above overall capacity %g, want overall 2.64", got)
	}
	if got := lowered.capacity("prepared-sdr-hd"); got != 2.64 {
		t.Errorf("missing class above overall capacity %g, want overall 2.64", got)
	}
	unstarted := capNode{Cores: 2.64, Classes: map[string]float64{"live-sdr-hd": 3.2}}
	if got := unstarted.capacity("live-tonemap-4k"); got != 2.64 {
		t.Errorf("missing class on row without start %g, want cores 2.64", got)
	}
	if got := published.capacity(""); got != 4 {
		t.Errorf("no class capacity %g, want cores 4", got)
	}
}

func TestAdmissionUsesTheJobsClassRating(t *testing.T) {
	classes := map[string]float64{
		"live-sdr-hd":         4,
		"live-tonemap-4k":     2.64,
		"prepared-sdr-hd":     4,
		"prepared-tonemap-4k": 2.64,
	}
	nodes := []capNode{classNode("a", 4, 4, classes)}
	toneMap := capJob{ID: 1, Cost: 3.6, Class: "live-tonemap-4k", Memory: 1, Scratch: 1}
	if admission := judge(nodes, nil, toneMap); admission.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("4K HDR tone map on a worker rated 2.64 for it: reason %q (%s), want %s", admission.Reason, admission.Text, playback.NoWorkerHoldsIt)
	}
	sdr := capJob{ID: 2, Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
	if admission := judge(nodes, nil, sdr); admission.Reason != "" || admission.How != AdmittedOnOneWorker || len(admission.Capacities) != 1 || admission.Capacities[0] != 4 {
		t.Errorf("1080p SDR on the same worker: %+v, want admitted on one worker with capacity 4", admission)
	}
	pair := []capNode{
		classNode("a", 4, 4, classes),
		classNode("b", 4, 4, classes),
	}
	if admission := judge(pair, nil, toneMap); admission.Reason != "" || admission.How != AdmittedShared || len(admission.Capacities) != 2 ||
		math.Abs(admission.Capacities[0]-2.64) > 1e-9 || math.Abs(admission.Capacities[1]-2.64) > 1e-9 || math.Abs(admission.Most-2.64) > 1e-9 {
		t.Errorf("4K HDR tone map on a pair rated 2.64 each: %+v, want shared with capacities 2.64", admission)
	}
}

func TestASlowJobsHelperIsMarkedSharedAndChargesItsShare(t *testing.T) {
	nodes := []capNode{classNode("a", 4, 4, map[string]float64{"live-tonemap-4k": 2.64})}
	// A 4K HDR tone-map play on a worker rated 4 costs 3.6; once its class is learned below that it is shared.
	if sharedSpec([]capNode{classNode("a", 4, 4, map[string]float64{"live-tonemap-4k": 4})}, nil, capJob{Cost: 3.6, Class: "live-tonemap-4k"}) {
		t.Error("a worker rated 4 for the class needs no helper")
	}
	if !sharedSpec(nodes, nil, capJob{Cost: 3.6, Class: "live-tonemap-4k"}) {
		t.Error("a worker rated 2.64 for the class shares a 3.6 job")
	}
	helper := capJob{ID: 1, Worker: "a", Cost: 3.6, Helper: true, Share: true, Class: "live-tonemap-4k", Memory: 1, Scratch: 1}
	ledger := newLedger([]capNode{classNode("a", 4, 4, map[string]float64{"live-tonemap-4k": 4})}, nil, func(capJob) bool { return true })
	if !ledger.fits("a", helper) {
		t.Fatalf("helper does not fit: needs %g, free %g", ledger.need("a", helper), ledger.freeFor("a", helper))
	}
	ledger.take("a", helper)
	if math.Abs(ledger.used["a"]-3.6*shareFraction) > 1e-9 || math.Abs(ledger.freeFor("a", helper)-(4-3.6*shareFraction)) > 1e-9 {
		t.Errorf("helper charged %g with %g free, want share %g", ledger.used["a"], ledger.freeFor("a", helper), 3.6*shareFraction)
	}
}

type learningJobSpec struct {
	price, speed float64
	class        string
}

func learningLiveJob(at time.Time, spec learningJobSpec) liveJob {
	progress := &progress{
		now:     func() time.Time { return at },
		began:   at.Add(-100 * time.Second),
		firstAt: at.Add(-time.Hour),
		samples: []sample{{0, 0}, {spec.speed * 100, 100}},
	}
	return liveJob{cost: spec.price, class: spec.class, progress: progress}
}

func feedLearning(w *Worker, at *time.Time, n int, specs ...learningJobSpec) {
	for range n {
		*at = at.Add(sampleEvery)
		w.live = map[int64]liveJob{}
		for i, spec := range specs {
			w.live[int64(i+1)] = learningLiveJob(*at, spec)
		}
		w.sampleCapacity(context.Background(), *at)
	}
}

func declaredLearningWorker(t *testing.T, kernel *fakeKernel, text *bytes.Buffer) *Worker {
	t.Helper()
	t.Setenv(cpuRequestEnv, "4000")
	w := probedWorker(kernel, text)
	w.initCapacity()
	return w
}

func TestASamplesClassTeachesItsOwnRatingOnly(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	w.Kernel = starvedKernelOn(8)
	w.initCapacity()
	at := learnEpoch
	feedLearning(w, &at, samplesToLower, learningJobSpec{3.6, 0.88, "live-tonemap-4k"})
	tonemap := w.capacity.estimators["live-tonemap-4k"].Figure()
	if math.Abs(tonemap-2.64) > 0.05 {
		t.Fatalf("4K tone map class learned %.3f, want about 2.64", tonemap)
	}
	if got := w.capacity.estimator.Figure(); math.Abs(got-2.64) > 0.05 {
		t.Errorf("overall figure learned %g, want about 2.64 as well", got)
	}
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got != 4 {
		t.Errorf("learning 4K tone map moved the SDR HD class to %g, want its start 4", got)
	}
	// A mixed-class sample teaches neither class: the slow SDR job does not move the SDR class beside a 4K job.
	feedLearning(w, &at, samplesToLower, learningJobSpec{1.4, 0.3, "live-sdr-hd"}, learningJobSpec{3.6, 0.88, "live-tonemap-4k"})
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got != 4 {
		t.Errorf("mixed-class sample moved the SDR HD class to %g, want 4", got)
	}
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != tonemap {
		t.Errorf("mixed-class sample moved the 4K tone map class from %g to %g", tonemap, got)
	}
	// A slow SDR-only sample moves the SDR class and leaves the 4K tone map class as it was.
	feedLearning(w, &at, samplesToLower, learningJobSpec{1.4, 0.3, "live-sdr-hd"})
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got >= 4 {
		t.Errorf("slow SDR-only samples left the SDR HD class at %g, want it lowered", got)
	}
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != tonemap {
		t.Errorf("slow SDR samples moved the 4K tone map class from %g to %g", tonemap, got)
	}
}

func TestAMixedClassSampleLowersOverallAndAdmissionHoldsAgainstIt(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	w.Kernel = starvedKernelOn(8)
	w.initCapacity()
	at := learnEpoch
	feedLearning(w, &at, samplesToLower, learningJobSpec{1.4, 0.3, "live-sdr-hd"}, learningJobSpec{3.6, 0.88, "live-tonemap-4k"})
	overall := w.capacity.estimator.Figure()
	if overall >= 3.6 {
		t.Fatalf("mixed-class slow load left the overall figure at %g, want it lowered", overall)
	}
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != 4 {
		t.Fatalf("mixed-class sample moved the 4K tone map class to %g, want 4", got)
	}
	node := capNode{ID: "a", Cores: overall, Start: 4, Memory: playback.GiB, Scratch: playback.GiB, Classes: w.classFigures()}
	job := capJob{ID: 1, Cost: 3.6, Class: "live-tonemap-4k", Memory: 1, Scratch: 1}
	if admission := judge([]capNode{node}, nil, job); admission.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("4K HDR tone map against overall %g and class 4: %+v, want %s", overall, admission, playback.NoWorkerHoldsIt)
	}
}

func TestAHeldSharedHelperChargesOnlyItsShare(t *testing.T) {
	w := &Worker{}
	spec := playback.Spec{SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: playback.PQ, VideoBitrate: 5_000_000, AudioBitrate: 128_000}
	w.track(claimed{ID: 1, Spec: spec, Shared: true})
	cores, _, _, _, _, _, _, _ := w.holding()
	if want := spec.Cost() * shareFraction; math.Abs(cores-want) > 1e-9 {
		t.Errorf("a shared helper holds %g cores, want its share %g", cores, want)
	}
	w.untrack(1)
	w.track(claimed{ID: 2, Spec: spec})
	cores, _, _, _, _, _, _, _ = w.holding()
	if want := spec.Cost(); math.Abs(cores-want) > 1e-9 {
		t.Errorf("an ordinary job holds %g cores, want its whole cost %g", cores, want)
	}
}

func TestAClassRatingDecaysOnlyAfterAnIdleGap(t *testing.T) {
	var text bytes.Buffer
	kernel := &fakeKernel{cpus: 4, demand: 6}
	w := declaredLearningWorker(t, kernel, &text)
	at := learnEpoch
	feedLearning(w, &at, samplesToLower, learningJobSpec{3.6, 0.88, "live-tonemap-4k"})
	lowered := w.capacity.estimators["live-tonemap-4k"].Figure()
	if math.Abs(lowered-2.64) > 0.05 {
		t.Fatalf("declared class learned %g, want about 2.64", lowered)
	}
	// Another class's counted plays hold the clock beyond the first gap.
	feedLearning(w, &at, 200, learningJobSpec{1.4, 1.5, "live-sdr-hd"})
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != lowered {
		t.Errorf("busy SDR plays released the 4K tone map class to %g, want it held at %g", got, lowered)
	}
	// An idle worker lets the declared class return to its calibrated start.
	at = at.Add(5*time.Minute + sampleEvery)
	w.live = nil
	w.sampleCapacity(context.Background(), at)
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != 4 {
		t.Errorf("idle class rose to %g, want its calibrated start 4", got)
	}
}

func TestTheSamplerLogsFailedClassTimedRise(t *testing.T) {
	var text bytes.Buffer
	kernel := &fakeKernel{cpus: 4, demand: 6}
	w := declaredLearningWorker(t, kernel, &text)
	at := learnEpoch
	slow := learningJobSpec{3.6, 0.88, "live-tonemap-4k"}
	feedLearning(w, &at, samplesToLower, slow)
	classLines := func() []string {
		var lines []string
		for _, line := range strings.Split(text.String(), "\n") {
			if strings.Contains(line, "transcode capacity class timed rise failed") {
				lines = append(lines, line)
			}
		}
		return lines
	}
	at = at.Add(5*time.Minute + sampleEvery)
	w.live = nil
	w.sampleCapacity(context.Background(), at)
	feedLearning(w, &at, samplesToLower, slow)
	lines := classLines()
	if len(lines) != 1 || !strings.Contains(lines[0], "class=live-tonemap-4k") || !strings.Contains(lines[0], "before=4") || !strings.Contains(lines[0], "refuted=1") {
		t.Fatalf("first refuted class rise: %v", lines)
	}
	at = at.Add(10*time.Minute + sampleEvery)
	w.live = nil
	w.sampleCapacity(context.Background(), at)
	feedLearning(w, &at, samplesToLower, slow)
	lines = classLines()
	if len(lines) != 2 || !strings.Contains(lines[1], "refuted=2") || !strings.Contains(lines[1], "worker.cores") {
		t.Fatalf("second refuted class rise did not name worker.cores: %v", lines)
	}
}
