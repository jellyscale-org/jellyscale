package transcode

import (
	"bytes"
	"context"
	"math"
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
	partial := capNode{Cores: 2.64, Start: 4, Classes: map[string]float64{"live-sdr-hd": 3.2}}
	if got := partial.capacity("live-sdr-hd"); got != 3.2 {
		t.Errorf("published class capacity %g, want 3.2", got)
	}
	if got := partial.capacity("live-tonemap-4k"); got != 4 {
		t.Errorf("missing class capacity %g, want start 4", got)
	}
	unstarted := capNode{Cores: 2.64, Classes: map[string]float64{"live-sdr-hd": 3.2}}
	if got := unstarted.capacity("live-tonemap-4k"); got != 2.64 {
		t.Errorf("missing class on row without start %g, want cores 2.64", got)
	}
	if got := partial.capacity(""); got != 2.64 {
		t.Errorf("no class capacity %g, want cores 2.64", got)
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
	if sharedSpec([]capNode{classNode("a", 4, 4, map[string]float64{"live-tonemap-4k": 4})}, nil, "s", 3.6, "live-tonemap-4k") {
		t.Error("a worker rated 4 for the class needs no helper")
	}
	if !sharedSpec(nodes, nil, "s", 3.6, "live-tonemap-4k") {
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

func TestASamplesClassTeachesItsOwnRatingOnly(t *testing.T) {
	var text bytes.Buffer
	w := voidWorker(&text)
	w.Kernel = starvedKernelOn(8)
	w.initCapacity()
	at := learnEpoch
	job := func(price, speed float64, class string) liveJob {
		progress := &progress{
			now:     func() time.Time { return at },
			began:   at.Add(-100 * time.Second),
			firstAt: at.Add(-time.Hour),
			samples: []sample{{0, 0}, {speed * 100, 100}},
		}
		return liveJob{cost: price, class: class, progress: progress}
	}
	type jobSpec struct {
		price, speed float64
		class        string
	}
	feed := func(specs ...jobSpec) {
		for range samplesToLower {
			at = at.Add(sampleEvery)
			w.live = map[int64]liveJob{}
			for i, spec := range specs {
				w.live[int64(i+1)] = job(spec.price, spec.speed, spec.class)
			}
			w.sampleCapacity(context.Background(), at)
		}
	}
	feed(jobSpec{3.6, 0.88, "live-tonemap-4k"})
	tonemap := w.capacity.estimators["live-tonemap-4k"].Figure()
	if math.Abs(tonemap-2.64) > 0.05 {
		t.Fatalf("4K tone map class learned %.3f, want about 2.64", tonemap)
	}
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got != 4 {
		t.Errorf("learning 4K tone map moved the SDR HD class to %g, want its start 4", got)
	}
	// A mixed-class sample teaches neither class: the slow SDR job does not move the SDR class beside a 4K job.
	feed(jobSpec{1.4, 0.3, "live-sdr-hd"}, jobSpec{3.6, 0.88, "live-tonemap-4k"})
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got != 4 {
		t.Errorf("mixed-class sample moved the SDR HD class to %g, want 4", got)
	}
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != tonemap {
		t.Errorf("mixed-class sample moved the 4K tone map class from %g to %g", tonemap, got)
	}
	// A slow SDR-only sample moves the SDR class and leaves the 4K tone map class as it was.
	feed(jobSpec{1.4, 0.3, "live-sdr-hd"})
	if got := w.capacity.estimators["live-sdr-hd"].Figure(); got >= 4 {
		t.Errorf("slow SDR-only samples left the SDR HD class at %g, want it lowered", got)
	}
	if got := w.capacity.estimators["live-tonemap-4k"].Figure(); got != tonemap {
		t.Errorf("slow SDR samples moved the 4K tone map class from %g to %g", tonemap, got)
	}
}
