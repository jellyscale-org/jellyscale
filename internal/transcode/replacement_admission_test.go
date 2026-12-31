package transcode

import (
	"math"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func hdr4KReencodeSpec(audioIndex int) playback.Spec {
	return playback.Spec{
		Item:         "film1",
		Source:       "src1",
		ETag:         "v1",
		AudioIndex:   audioIndex,
		AudioBitrate: 192_000,
		VideoBitrate: 1920 * 1080 * 6,
		Width:        1920,
		Height:       1080,
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		ToneMap:      playback.PQ,
		GPUDecode:    playback.DecodeHEVC10,
	}
}

func hdr4KCapJob(t *testing.T, audioIndex, start int) capJob {
	t.Helper()
	job, err := capOf(hdr4KReencodeSpec(audioIndex))
	if err != nil {
		t.Fatal(err)
	}
	job.Start = start
	return job
}

func makeCapNode(id string, start, cores float64, gpu []string, classes map[string]float64) capNode {
	return capNode{
		ID:      id,
		Start:   start,
		Cores:   cores,
		Memory:  4 * playback.GiB,
		Scratch: 20 * playback.GiB,
		GPU:     gpu,
		Classes: classes,
	}
}

func TestReplacementAdmissionLearnedCapacityFall(t *testing.T) {
	first := hdr4KCapJob(t, 1, 0)
	initialNodes := []capNode{
		makeCapNode("w1", 2.6, 2.6, nil, map[string]float64{first.Class: 2.6}),
		makeCapNode("w2", 2.6, 2.6, nil, map[string]float64{first.Class: 2.6}),
	}
	admitted := judge(initialNodes, nil, first)
	if admitted.Reason != "" || admitted.How != AdmittedShared {
		t.Fatalf("initial admission = %+v, want shared", admitted)
	}
	basis := captureAdmittedBasis(initialNodes, first)

	// Drive the real capacity estimator below 3.6 * 0.65 = 2.34 by more than the noise a
	// figure has, via seven CPU-bound samples at 0.65x (E = 3.6 * 0.65 / 1.2 = 1.95).
	t0 := time.Date(2026, 12, 18, 6, 41, 0, 0, time.UTC)
	est := newCapacityEstimator(2.6, sourceDeclared, defaultLease, t0)
	est.Declare(2.6)
	for i := range samplesToLower {
		est.Observe(learnSample{
			At:        t0.Add(time.Duration(i+1) * 3 * time.Second),
			Allotment: 2.6,
			Quota:     true,
			Demand:    2.6,
			Jobs:      []learnJob{{Price: first.Cost, Speed: 0.65, Age: 30 * time.Second, Class: first.Class}},
		})
	}
	learned := est.Figure()
	if learned*(1+deadBand) >= first.Cost*shareFraction {
		t.Fatalf("learned figure = %g, want below shared share %g by more than its noise", learned, first.Cost*shareFraction)
	}

	// Same workers after learned figures fell: normal admission refuses
	// NoWorkerHoldsIt, replacement admission admits on the unchanged pair.
	loweredNodes := []capNode{
		makeCapNode("w1", 2.6, learned, nil, map[string]float64{first.Class: learned}),
		makeCapNode("w2", 2.6, learned, nil, map[string]float64{first.Class: learned}),
	}
	switched := hdr4KCapJob(t, 2, 75)
	if got := judge(loweredNodes, nil, switched); got.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("normal judge after learned fall = %+v, want %s", got, playback.NoWorkerHoldsIt)
	}
	got, used := judgeReplacement(loweredNodes, nil, switched, basis)
	if got.Reason != "" || got.How != AdmittedShared || !used {
		t.Fatalf("judgeReplacement after learned fall = (%+v, used=%v), want shared admitted using basis", got, used)
	}

	// Unchanged workers can claim both the replacement job and its shared helper,
	// while newcomers still see the lowered figures and the job's real cost.
	queued := switched
	queued.ID = 10
	queued.Admitted = effectiveAdmittedBasis(loweredNodes, func() capJob { j := switched; j.Admitted = basis; return j }())
	w1 := &Worker{ID: "w1"}
	mine1 := newLedger(loweredNodes, []capJob{queued}, func(j capJob) bool { return j.Worker == "w1" })
	if !w1.mayClaim(mine1, loweredNodes, []capJob{queued}, queued) {
		t.Fatal("unchanged worker w1 could not claim replacement job after learned fall")
	}

	running := queued
	running.Worker = "w1"
	running.Share = true
	helper := queued
	helper.ID = 11
	helper.Helper = true
	helper.Share = true
	w2 := &Worker{ID: "w2"}
	mine2 := newLedger(loweredNodes, []capJob{running, helper}, func(j capJob) bool { return j.Worker == "w2" })
	if !w2.mayClaim(mine2, loweredNodes, []capJob{running, helper}, helper) {
		t.Fatal("unchanged worker w2 could not claim replacement helper after learned fall")
	}

	// A newcomer (no replacement basis) is still refused honestly, and running
	// replacement work charges its real cost against other work on w1.
	newcomer := hdr4KCapJob(t, 3, 0)
	if got := judge(loweredNodes, []capJob{running}, newcomer); got.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("newcomer judge = %+v, want %s", got, playback.NoWorkerHoldsIt)
	}
	smallNewcomer := capJob{ID: 12, Cost: 0.5, Memory: playback.LightMemory, Scratch: playback.MiB, Class: "live-sdr-hd"}
	l := newLedger(loweredNodes, []capJob{running}, viewerJobs)
	if l.used["w1"] < first.Cost*shareFraction-coresSlack {
		t.Fatalf("running replacement job charged %g on w1, want real share %g", l.used["w1"], first.Cost*shareFraction)
	}
	if l.fits("w1", smallNewcomer) {
		t.Fatalf("w1 running replacement job still fit newcomer %+v", smallNewcomer)
	}
}

func TestReplacementAdmissionGPUMidFilmRestartPricing(t *testing.T) {
	first := hdr4KCapJob(t, 1, 0)
	switched := hdr4KCapJob(t, 2, 75)
	if math.Abs(first.GPUCost-2.628) > 1e-6 || math.Abs(switched.RestartGPUCost-3.276) > 1e-6 {
		t.Fatalf("GPU prices = start %g / restart %g, want 2.628 / 3.276", first.GPUCost, switched.RestartGPUCost)
	}

	t.Run("single GPU worker", func(t *testing.T) {
		nodes := []capNode{makeCapNode("g1", 3.0, 3.0, []string{string(DecodeHEVC10)}, nil)}
		// Start=0 vs restart symmetry refuses fresh solo admission on 3.0 cores
		// because a seek costs RestartGPUCost (3.276).
		if a := judge(nodes, nil, first); a.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("fresh solo GPU start on 3.0 cores = %+v, want %s", a, playback.NoWorkerHoldsIt)
		}
		// A legacy admitted baseline captured at start=0 still lets an
		// unchanged worker keep its mid-film replacement switch.
		basis := captureAdmittedBasis(nodes, first)
		if a := judge(nodes, nil, switched); a.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("normal mid-film restart on 3.0-core GPU worker = %+v, want %s", a, playback.NoWorkerHoldsIt)
		}
		got, used := judgeReplacement(nodes, nil, switched, basis)
		if got.Reason != "" || got.How != AdmittedOnOneWorker || !used {
			t.Fatalf("judgeReplacement mid-film GPU restart = (%+v, used=%v), want one_worker using basis", got, used)
		}
		queued := switched
		queued.ID = 20
		queued.Admitted = effectiveAdmittedBasis(nodes, func() capJob { j := switched; j.Admitted = basis; return j }())
		g1 := &Worker{ID: "g1"}
		mine := newLedger(nodes, []capJob{queued}, func(j capJob) bool { return j.Worker == "g1" })
		if !g1.mayClaim(mine, nodes, []capJob{queued}, queued) {
			t.Fatal("unchanged GPU worker g1 could not claim mid-film replacement job")
		}
	})

	t.Run("shared GPU pair", func(t *testing.T) {
		// g1 holds the from-start host share (2.628*0.65 = 1.7082) but not the
		// restart share (3.276*0.65 = 2.1294); g2 holds the restart partner share.
		nodes := []capNode{
			makeCapNode("g1", 2.0, 2.0, []string{string(DecodeHEVC10)}, nil),
			makeCapNode("g2", 2.2, 2.2, []string{string(DecodeHEVC10)}, nil),
		}
		// Fresh start=0 admission checks RestartGPUCost so a seek cannot strand
		// the pair on g1.
		if a := judge(nodes, nil, first); a.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("fresh shared GPU start on 2.0/2.2 pair = %+v, want %s", a, playback.NoWorkerHoldsIt)
		}
		basis := captureAdmittedBasis(nodes, first)
		if a := judge(nodes, nil, switched); a.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("normal mid-film restart on 2.0/2.2 GPU pair = %+v, want %s", a, playback.NoWorkerHoldsIt)
		}
		got, used := judgeReplacement(nodes, nil, switched, basis)
		if got.Reason != "" || got.How != AdmittedShared || !used {
			t.Fatalf("judgeReplacement mid-film GPU pair = (%+v, used=%v), want shared using basis", got, used)
		}
		queued := switched
		queued.ID = 21
		queued.Admitted = effectiveAdmittedBasis(nodes, func() capJob { j := switched; j.Admitted = basis; return j }())
		g1 := &Worker{ID: "g1"}
		mine := newLedger(nodes, []capJob{queued}, func(j capJob) bool { return j.Worker == "g1" })
		if !g1.mayClaim(mine, nodes, []capJob{queued}, queued) {
			t.Fatal("unchanged GPU worker g1 could not claim mid-film shared replacement job")
		}
	})
}

func TestReplacementAdmissionDisabledGPUProfile(t *testing.T) {
	first := hdr4KCapJob(t, 1, 0)
	switched := hdr4KCapJob(t, 2, 75)

	gpu1 := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeHEVC10: true}}
	gpu2 := &GPUDecode{Device: "/dev/dri/renderD128", Profiles: map[DecodeProfile]bool{DecodeHEVC10: true}}
	// 2.2 holds the restart GPU share (3.276*0.65 = 2.1294) but not the CPU
	// share (3.6*0.65 = 2.34).
	initialNodes := []capNode{
		makeCapNode("g1", 2.2, 2.2, gpu1.ProfileNames(), nil),
		makeCapNode("g2", 2.2, 2.2, gpu2.ProfileNames(), nil),
	}
	if a := judge(initialNodes, nil, first); a.Reason != "" || a.How != AdmittedShared {
		t.Fatalf("initial GPU start = %+v, want shared", a)
	}
	basis := captureAdmittedBasis(initialNodes, first)

	// A failed GPU-decoded job disables hevc10 on the workers for process life.
	if !gpu1.disable(DecodeHEVC10) || !gpu2.disable(DecodeHEVC10) {
		t.Fatal("disabling hevc10 returned false")
	}
	afterDisable := []capNode{
		makeCapNode("g1", 2.2, 2.2, gpu1.ProfileNames(), nil),
		makeCapNode("g2", 2.2, 2.2, gpu2.ProfileNames(), nil),
	}
	if a := judge(afterDisable, nil, switched); a.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("normal judge after GPU disable = %+v, want %s", a, playback.NoWorkerHoldsIt)
	}
	got, used := judgeReplacement(afterDisable, nil, switched, basis)
	if got.Reason != "" || got.How != AdmittedShared || !used {
		t.Fatalf("judgeReplacement after GPU disable = (%+v, used=%v), want shared using basis", got, used)
	}

	// Claiming works even with liveGPUProfiles reflecting the disabled profile.
	queued := switched
	queued.ID = 30
	queued.Admitted = effectiveAdmittedBasis(afterDisable, func() capJob { j := switched; j.Admitted = basis; return j }())
	w1 := &Worker{ID: "g1", GPU: gpu1}
	w1.liveGPUProfiles(afterDisable)
	mine := newLedger(afterDisable, []capJob{queued}, func(j capJob) bool { return j.Worker == "g1" })
	if !w1.mayClaim(mine, afterDisable, []capJob{queued}, queued) {
		t.Fatal("worker with disabled GPU profile could not claim replacement job")
	}

	// A second audio switch keeps carrying the unchanged workers' baseline.
	third := hdr4KCapJob(t, 3, 120)
	got2, used2 := judgeReplacement(afterDisable, nil, third, queued.Admitted)
	if got2.Reason != "" || got2.How != AdmittedShared || !used2 {
		t.Fatalf("second replacement switch = (%+v, used=%v), want shared using basis", got2, used2)
	}
}

func TestReplacementAdmissionRefusesRealCapacityLossAndReportsBusyHonestly(t *testing.T) {
	first := hdr4KCapJob(t, 1, 0)
	switched := hdr4KCapJob(t, 2, 75)
	initialNodes := []capNode{
		makeCapNode("w1", 2.6, 2.6, []string{string(DecodeHEVC10)}, map[string]float64{first.Class: 2.6}),
		makeCapNode("w2", 2.6, 2.6, []string{string(DecodeHEVC10)}, map[string]float64{first.Class: 2.6}),
	}
	basis := captureAdmittedBasis(initialNodes, first)

	t.Run("lost worker refuses machines-too-slow", func(t *testing.T) {
		onlyOne := []capNode{makeCapNode("w1", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25})}
		got, used := judgeReplacement(onlyOne, nil, switched, basis)
		if got.Reason != playback.NoWorkerHoldsIt || used {
			t.Fatalf("with w2 gone: (%+v, used=%v), want %s without basis", got, used, playback.NoWorkerHoldsIt)
		}
		if len(got.Machines) != 1 || got.Machines[0].Held != 2.25 || got.Machines[0].Start != 2.6 {
			t.Fatalf("refusal machines = %+v, want real current worker capacity", got.Machines)
		}
	})

	t.Run("worker restarted with lower start_cores refuses machines-too-slow", func(t *testing.T) {
		smaller := []capNode{
			makeCapNode("w1", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
			makeCapNode("w2", 1.5, 1.5, nil, map[string]float64{first.Class: 1.5}),
		}
		got, used := judgeReplacement(smaller, nil, switched, basis)
		if got.Reason != playback.NoWorkerHoldsIt || used {
			t.Fatalf("with w2 restarted smaller: (%+v, used=%v), want %s", got, used, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("worker replaced by a smaller worker refuses machines-too-slow", func(t *testing.T) {
		replaced := []capNode{
			makeCapNode("w1", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
			makeCapNode("w3", 1.5, 1.5, nil, map[string]float64{first.Class: 1.5}),
		}
		got, used := judgeReplacement(replaced, nil, switched, basis)
		if got.Reason != playback.NoWorkerHoldsIt || used {
			t.Fatalf("with w2 replaced by smaller w3: (%+v, used=%v), want %s", got, used, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("different worker ID with the same cores gets no waiver", func(t *testing.T) {
		// w3 has the same start_cores (2.6) and learned cores (1.95) as w1, but
		// is a different worker ID not in basis.Workers, so it gets no waiver.
		differentID := []capNode{
			makeCapNode("w1", 2.6, 1.95, nil, map[string]float64{first.Class: 1.95}),
			makeCapNode("w3", 2.6, 1.95, nil, map[string]float64{first.Class: 1.95}),
		}
		got, used := judgeReplacement(differentID, nil, switched, basis)
		if got.Reason != playback.NoWorkerHoldsIt || used {
			t.Fatalf("with w2 replaced by different-ID w3 of same cores: (%+v, used=%v), want %s", got, used, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("waiver never over-commits a worker holding another viewer's work", func(t *testing.T) {
		// Workers started at 3.5 (below 3.6 solo, above 2.34 shared) and learned
		// down to 2.2. Viewer 2 holds 1.0 on w3: 3.5 - 1.0 = 2.5 >= 2.34 if the
		// waiver applied on w3, but real free is 2.2 - 1.0 = 1.2 < 2.34.
		threeStart := []capNode{
			makeCapNode("w1", 3.5, 3.5, nil, map[string]float64{first.Class: 3.5}),
			makeCapNode("w2", 3.5, 3.5, nil, map[string]float64{first.Class: 3.5}),
			makeCapNode("w3", 3.5, 3.5, nil, map[string]float64{first.Class: 3.5}),
		}
		threeBasis := captureAdmittedBasis(threeStart, first)
		otherOnW3 := capJob{ID: 77, Worker: "w3", Cost: 1.0, Memory: playback.LightMemory, Scratch: playback.MiB, Class: "live-sdr-hd"}

		// Only w1 (idle) and w3 (holding Viewer 2's 1.0 job) remain: must NOT
		// use the 3.5 waiver on w3 to over-commit w3 alongside Viewer 2.
		twoNodes := []capNode{
			makeCapNode("w1", 3.5, 2.2, nil, map[string]float64{first.Class: 2.2}),
			makeCapNode("w3", 3.5, 2.2, nil, map[string]float64{first.Class: 2.2}),
		}
		got, used := judgeReplacement(twoNodes, []capJob{otherOnW3}, switched, threeBasis)
		if got.Reason != playback.NoWorkerWithFreeCores || used {
			t.Fatalf("admission onto w3 holding another viewer: (%+v, used=%v), want %s without basis", got, used, playback.NoWorkerWithFreeCores)
		}

		// A helper carrying the replacement baseline cannot land on w3 beside
		// Viewer 2's job either, nor can w3 claim it.
		runningP2 := switched
		runningP2.ID = 78
		runningP2.Worker = "w1"
		runningP2.Share = true
		runningP2.Admitted = threeBasis
		helper := switched
		helper.ID = 79
		helper.Helper = true
		helper.Share = true
		helper.Admitted = threeBasis
		if _, ok := helperFits(twoNodes, []capJob{runningP2, otherOnW3}, helper, map[string]bool{"w1": true}, func(capJob) bool { return true }); ok {
			t.Fatal("helperFits placed replacement helper onto w3 holding another viewer's work")
		}
		w3 := &Worker{ID: "w3"}
		mine3 := newLedger(twoNodes, []capJob{runningP2, otherOnW3, helper}, func(j capJob) bool { return j.Worker == "w3" })
		if w3.mayClaim(mine3, twoNodes, []capJob{runningP2, otherOnW3, helper}, helper) {
			t.Fatal("w3 holding another viewer's work claimed replacement helper via waiver")
		}

		// With idle unchanged w2 present, the helper lands on w2 without touching w3.
		threeLowered := []capNode{
			makeCapNode("w1", 3.5, 2.2, nil, map[string]float64{first.Class: 2.2}),
			makeCapNode("w2", 3.5, 2.2, nil, map[string]float64{first.Class: 2.2}),
			makeCapNode("w3", 3.5, 2.2, nil, map[string]float64{first.Class: 2.2}),
		}
		usedWorkers, ok := helperFits(threeLowered, []capJob{runningP2, otherOnW3}, helper, map[string]bool{"w1": true}, func(capJob) bool { return true })
		if !ok || !usedWorkers["w2"] || usedWorkers["w3"] {
			t.Fatalf("helperFits with idle w2 and busy w3 = (%v, ok=%v), want w2 only", usedWorkers, ok)
		}
	})

	t.Run("memory budget drop refuses NoWorkerHasTheMemory", func(t *testing.T) {
		lowMem := []capNode{
			makeCapNode("w1", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
			makeCapNode("w2", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
		}
		lowMem[0].Memory = playback.GiB
		lowMem[1].Memory = playback.GiB
		got, used := judgeReplacement(lowMem, nil, switched, basis)
		if got.Reason != playback.NoWorkerHasTheMemory || used {
			t.Fatalf("with memory dropped below 1.9 GiB: (%+v, used=%v), want %s", got, used, playback.NoWorkerHasTheMemory)
		}
	})

	t.Run("unchanged workers occupied by another viewer answer NoWorkerWithFreeCores", func(t *testing.T) {
		// Learned cores fell below 2.34 (so normal judge says NoWorkerHoldsIt),
		// AND another viewer occupies w2 (leaving 2.6 - 1.4 = 1.2 < 2.34).
		lowered := []capNode{
			makeCapNode("w1", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
			makeCapNode("w2", 2.6, 2.25, nil, map[string]float64{first.Class: 2.25}),
		}
		otherViewer := capJob{ID: 99, Worker: "w2", Cost: 1.4, Memory: 850 * playback.MiB, Scratch: 10 * playback.MiB, Class: "live-sdr-hd"}
		got, used := judgeReplacement(lowered, []capJob{otherViewer}, switched, basis)
		if got.Reason != playback.NoWorkerWithFreeCores || used {
			t.Fatalf("with unchanged w2 busy: (%+v, used=%v), want %s (machines-busy)", got, used, playback.NoWorkerWithFreeCores)
		}
	})
}
