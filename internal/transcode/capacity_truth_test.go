package transcode

import (
	"math"
	"slices"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// Admission is truthful in both directions: it refuses nothing for a shortfall a learned figure cannot tell apart, gives
// no worker a 4K HDR tone map its start-up rehearsal could not keep, and gives a worker whose start nothing has proven
// one dearest job at a time.

func toneMap4K(id int64) capJob {
	return capJob{ID: id, Cost: 3.6, Class: "live-tonemap-4k", Memory: 1, Scratch: 1}
}

// gpuToneMap4K is the same job where a worker decodes HEVC Main10 on its GPU, at the measured prices.
func gpuToneMap4K(id int64, start int) capJob {
	job := toneMap4K(id)
	job.Start, job.Decode, job.GPUCost, job.RestartGPUCost = start, "hevc10", 2.63, 3.28
	return job
}

func jobOn(id int64, worker string, cost float64) capJob {
	return capJob{ID: id, Worker: worker, Cost: cost, Memory: 1, Scratch: 1}
}

func gpuNode(n capNode) capNode {
	n.GPU = []string{"hevc10"}
	return n
}

// rehearsed is a worker whose row says its start-up rehearsal kept speed of real time.
func rehearsed(n capNode, speed float64) capNode {
	n.Classes = map[string]float64{"rehearsal": speed}
	return n
}

// heldAtOne is a worker whose row says nothing has proven its start yet: one dearest job at a time.
func heldAtOne(n capNode) capNode {
	n.Classes = map[string]float64{"unconfirmed": 4}
	return n
}

func everyJob(capJob) bool { return true }

// claims says whether the worker takes the queued job, counting its own running jobs as the claim does.
func claims(id string, nodes []capNode, jobs []capJob, queued capJob) bool {
	mine := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == id })
	return (&Worker{ID: id}).mayClaim(mine, nodes, jobs, queued)
}

func TestAShortfallTooSmallForALearnedFigureToTellRefusesNothing(t *testing.T) {
	learned := func(id string, cores float64) capNode { return classNode(id, cores, 4, nil) }
	cases := []struct {
		name  string
		nodes []capNode
		job   capJob
		how   string // "" when refused.
	}{
		{"a lone worker learned just under the cost", []capNode{learned("a", 3.31)}, toneMap4K(1), AdmittedOnOneWorker},
		{"a pair short of its shares by thousandths", []capNode{learned("a", 2.334), learned("b", 2.31)}, toneMap4K(1), AdmittedShared},
		{"a CPU worker beside a GPU one restarting the film", []capNode{learned("a", 2.33), gpuNode(learned("b", 1.95))}, gpuToneMap4K(1, 30), AdmittedShared},
		{"a figure its jobs raised to just under the cost", []capNode{classNode("a", 3.3, 3, nil)}, toneMap4K(1), AdmittedOnOneWorker},
		{"a pair a sixth short of a share", []capNode{learned("a", 2.33), learned("b", 1.95)}, toneMap4K(1), ""},
		{"a pair far too slow", []capNode{learned("a", 1.5), learned("b", 1.5)}, toneMap4K(1), ""},
		{"a start nothing moved is what the worker was given", []capNode{classNode("a", 2.334, 2.334, nil), classNode("b", 2.31, 2.31, nil)}, toneMap4K(1), ""},
		{"no margin past the start the figure fell from", []capNode{classNode("a", 3.4, 3.5, nil)}, toneMap4K(1), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := judge(c.nodes, nil, c.job)
			if c.how == "" {
				if got.Reason != playback.NoWorkerHoldsIt {
					t.Errorf("reason %q (%+v), want %s", got.Reason, got, playback.NoWorkerHoldsIt)
				}
				return
			}
			if got.Reason != "" || got.How != c.how {
				t.Errorf("admitted %q, refused %q %s, want admitted %s", got.How, got.Reason, got.Text, c.how)
			}
		})
	}
}

// What Play admits on the margin, the claim takes and asks no shared helper for on the same margin.
func TestTheClaimTakesWhatPlayAdmittedOnTheSameMargin(t *testing.T) {
	pair := []capNode{classNode("a", 2.334, 4, nil), classNode("b", 2.31, 4, nil)}
	job := toneMap4K(1)
	if !claims("a", pair, []capJob{job}, job) {
		t.Error("the host of a shared play admitted on the margin does not claim it")
	}
	lone := []capNode{classNode("a", 3.31, 4, nil)}
	if !claims("a", lone, []capJob{job}, job) {
		t.Error("a lone worker does not claim the job it was admitted for on the margin")
	}
	if sharedSpec(lone, nil, job) {
		t.Error("a play admitted on one worker is counted as shared")
	}
}

func TestAWorkerRehearsedTooSlowForTheFourKRowIsNotGivenIt(t *testing.T) {
	node := func(id string, speed float64) capNode { return rehearsed(classNode(id, 4, 4, nil), speed) }
	hdToneMap := capJob{ID: 1, Cost: 2, Class: "live-tonemap-hd", Memory: 1, Scratch: 1}
	cases := []struct {
		name  string
		nodes []capNode
		job   capJob
		how   string // "" when refused.
	}{
		{"a lone worker at 0.91x", []capNode{node("a", 0.91)}, toneMap4K(1), ""},
		{"a lone worker at 1.1x", []capNode{node("a", 1.1)}, toneMap4K(1), AdmittedOnOneWorker},
		{"two workers at 0.7x together", []capNode{node("a", 0.7), node("b", 0.7)}, toneMap4K(1), AdmittedShared},
		{"two workers at 0.5x", []capNode{node("a", 0.5), node("b", 0.5)}, toneMap4K(1), ""},
		{"a GPU worker at 0.8x from the start", []capNode{gpuNode(node("a", 0.8))}, gpuToneMap4K(1, 0), ""},
		{"a GPU worker at 0.8x after a seek", []capNode{gpuNode(node("a", 0.8))}, gpuToneMap4K(1, 30), ""},
		{"two GPU workers at 0.8x from the start", []capNode{gpuNode(node("a", 0.8)), gpuNode(node("b", 0.8))}, gpuToneMap4K(1, 0), AdmittedShared},
		{"two GPU workers at 0.8x after a seek", []capNode{gpuNode(node("a", 0.8)), gpuNode(node("b", 0.8))}, gpuToneMap4K(1, 30), AdmittedShared},
		{"two GPU workers at 0.59x from the start", []capNode{gpuNode(node("a", 0.59)), gpuNode(node("b", 0.59))}, gpuToneMap4K(1, 0), ""},
		{"two GPU workers at 0.62x from the start", []capNode{gpuNode(node("a", 0.62)), gpuNode(node("b", 0.62))}, gpuToneMap4K(1, 0), AdmittedShared},
		{"a 1080p tone map at 0.5x", []capNode{node("a", 0.5)}, hdToneMap, AdmittedOnOneWorker},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := judge(c.nodes, nil, c.job)
			if c.how == "" {
				if got.Reason != playback.NoWorkerHoldsIt || !strings.Contains(got.Text, "rehearsed") {
					t.Errorf("reason %q %q, want %s saying what was rehearsed", got.Reason, got.Text, playback.NoWorkerHoldsIt)
				}
				return
			}
			if got.Reason != "" || got.How != c.how {
				t.Errorf("admitted %q, refused %q %s, want admitted %s", got.How, got.Reason, got.Text, c.how)
			}
		})
	}
}

func TestARehearsalSteersAJobToAFasterWorkerAndKeepsHelpersOffATooSlowOne(t *testing.T) {
	node := func(id string, speed float64) capNode { return rehearsed(classNode(id, 4, 4, nil), speed) }
	job := toneMap4K(1)
	mixed := []capNode{node("a", 0.91), node("b", 1.1)}
	if claims("a", mixed, []capJob{job}, job) {
		t.Error("the worker rehearsed at 0.91x took a job a faster one holds")
	}
	if !claims("b", mixed, []capJob{job}, job) {
		t.Error("the faster worker does not take the job")
	}
	// Admitted work is not stranded: a restart may rehearse slower than the Play it admitted.
	if !claims("a", mixed[:1], []capJob{job}, job) {
		t.Error("a lone worker leaves an admitted job unclaimed")
	}
	slow := []capNode{node("a", 0.7), node("b", 0.7)}
	if !claims("a", slow, []capJob{job}, job) {
		t.Error("a worker rehearsed at 0.7x does not host a shared play beside another")
	}
	// Play admitted it as shared, so the host's helpers are priced as shares and have somewhere to go.
	if !sharedSpec(slow, nil, job) {
		t.Error("a play no rehearsed worker holds alone is not counted as shared")
	}
	helper := toneMap4K(2)
	helper.Helper, helper.Share = true, true
	if _, ok := helperFits([]capNode{node("a", 0.5)}, nil, helper, nil, everyJob); ok {
		t.Error("a helper is placed on a worker rehearsed at 0.5x, under its share")
	}
}

// A play is shared where judge could not admit it on one worker, and a worker's GPU price is part of that: a viewer's
// job is priced from its own row, at its own start, not at the helper's.
func TestAPlayAGPUWorkerHoldsAloneIsNotCountedAsShared(t *testing.T) {
	nodes := map[string]capNode{
		"rehearsed at 0.92x on the CPU price": gpuNode(rehearsed(classNode("a", 4, 4, nil), 0.92)),
		"with 3.3 cores":                      gpuNode(classNode("a", 3.3, 3.3, nil)),
	}
	for name, node := range nodes {
		t.Run(name, func(t *testing.T) {
			viewer := gpuToneMap4K(1, 0)
			viewer.Spec = "s"
			if got := judge([]capNode{node}, nil, viewer); got.How != AdmittedOnOneWorker {
				t.Fatalf("Play admitted %q %s, want one worker", got.How, got.Text)
			}
			helper := viewer
			helper.ID, helper.Helper, helper.Start = 2, true, 30
			if sharedSpec([]capNode{node}, []capJob{viewer, helper}, helper) {
				t.Error("an idle GPU worker that holds the queued play alone is counted as sharing it")
			}
			viewer.Worker = "a"
			if sharedSpec([]capNode{node}, []capJob{viewer, helper}, helper) {
				t.Error("the GPU worker running the play alone is counted as sharing it")
			}
		})
	}
	// A 3.0-core GPU worker cannot hold RestartGPUCost (3.276), so Play must
	// not admit start=0 solo there either (symmetric with a seek).
	viewer := gpuToneMap4K(1, 0)
	viewer.Spec, viewer.Worker = "s", "a"
	helper := viewer
	helper.ID, helper.Worker, helper.Helper = 2, "", true
	if got := judge([]capNode{gpuNode(classNode("a", 3, 3, nil))}, nil, viewer); got.Reason == "" {
		t.Errorf("a 3-core GPU worker admitted start=0 solo when restart costs 3.276: %+v", got)
	}
	if !sharedSpec([]capNode{gpuNode(classNode("a", 3, 3, nil))}, []capJob{viewer, helper}, helper) {
		t.Error("a play whose worker cannot hold RestartGPUCost is not counted as shared")
	}
}

// A switch of audio is the same film on the same worker: the baseline that admitted it stands, whatever is rehearsed now.
func TestARehearsalRefusesNoSwitchItsBaselineAdmitted(t *testing.T) {
	nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.91)}
	basis := &AdmittedBasis{Workers: []AdmittedWorker{{ID: "a", StartCores: 4, Capacity: 4}}}
	if got, _ := judgeReplacement(nodes, nil, toneMap4K(1), basis); got.Reason != "" {
		t.Errorf("the switch is refused: %s %s", got.Reason, got.Text)
	}
}

func TestAWorkerWhoseStartNothingProvedTakesOneDearestJobAtATime(t *testing.T) {
	held := heldAtOne(classNode("a", 16, 16, nil))
	copyJob := capJob{ID: 1, Worker: "a", Cost: 0.05, Copy: true, Memory: 1, Scratch: 1}
	newCopy := capJob{ID: 2, Cost: 0.05, Copy: true, Memory: 1, Scratch: 1}
	sdr := capJob{ID: 2, Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
	hevc := capJob{ID: 2, Cost: 6, Memory: 1, Scratch: 1}
	cases := []struct {
		name    string
		node    capNode
		running []capJob
		job     capJob
		reason  string
	}{
		{"a second 4K tone map", held, []capJob{jobOn(1, "a", 3.6)}, toneMap4K(2), playback.NoWorkerWithFreeCores},
		{"a dearer job alone", held, nil, hevc, ""},
		{"a second small job", held, []capJob{jobOn(1, "a", 1.4)}, sdr, ""},
		{"a copy beside the dearest", held, []capJob{jobOn(1, "a", 3.6)}, newCopy, ""},
		{"a dearer job beside a copy", held, []capJob{copyJob}, hevc, ""},
		{"a worker its samples supported", classNode("a", 16, 16, nil), []capJob{jobOn(1, "a", 3.6)}, toneMap4K(2), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := judge([]capNode{c.node}, c.running, c.job); got.Reason != c.reason {
				t.Errorf("reason %q %s, want %q", got.Reason, got.Text, c.reason)
			}
		})
	}
}

func TestARefusalUnderAHoldSaysWhatTheHoldLeavesFree(t *testing.T) {
	got := judge([]capNode{heldAtOne(classNode("a", 16, 16, nil))}, []capJob{jobOn(1, "a", 3.6)}, toneMap4K(2))
	if got.Reason != playback.NoWorkerWithFreeCores || !strings.Contains(got.Text, "has free is 0.4 ") {
		t.Errorf("refused %q: %q, want the 0.4 cores the hold leaves free", got.Reason, got.Text)
	}
}

// A row's doubt that is no positive figure says nothing: it neither refuses a job nor divides one.
func TestADoubtThatIsNoFigureRestrictsNothing(t *testing.T) {
	for _, figure := range []float64{0, -1, math.NaN()} {
		node := classNode("a", 16, 16, map[string]float64{"rehearsal": figure, "unconfirmed": figure})
		if got := judge([]capNode{node}, []capJob{jobOn(1, "a", 3.6)}, toneMap4K(2)); got.How != AdmittedOnOneWorker {
			t.Errorf("a row that says %v: %q %s", figure, got.Reason, got.Text)
		}
	}
	if speed, ok := rehearsed(classNode("a", 4, 4, nil), 0.5).rehearsal(capJob{Class: rehearsedClass}); ok {
		t.Errorf("a job with no price was rehearsed at %v", speed)
	}
}

func TestTheClaimLeavesAJobPastTheHoldToAWorkerWithinItsOwn(t *testing.T) {
	nodes := []capNode{heldAtOne(classNode("a", 16, 16, nil)), heldAtOne(classNode("b", 16, 16, nil))}
	queued := toneMap4K(2)
	jobs := []capJob{jobOn(1, "a", 3.6), queued}
	if claims("a", nodes, jobs, queued) {
		t.Error("the worker already holding a dearest job took a job the idle one holds")
	}
	if !claims("b", nodes, jobs, queued) {
		t.Error("the idle worker does not take the job")
	}
	// Admitted work is not stranded: with no other worker to take it, the busy one does.
	if !claims("a", nodes[:1], jobs, queued) {
		t.Error("a lone worker leaves an admitted job unclaimed")
	}
}

func TestAHelperIsNotPlacedPastTheHold(t *testing.T) {
	helper := toneMap4K(2)
	helper.Helper, helper.Share = true, true
	nodes := []capNode{heldAtOne(classNode("a", 16, 16, nil))}
	if _, ok := helperFits(nodes, []capJob{jobOn(1, "a", 3.6)}, helper, nil, everyJob); ok {
		t.Error("a helper is placed beside a dearest job on a worker nothing has proven")
	}
}

// While a worker or a pair has room within what rehearsals and unproven starts say, no other worker takes the job; where
// none has, the figures alone decide.
func TestAClaimStaysWithTheWorkersNothingSpeaksAgainst(t *testing.T) {
	node := func(id string, cores float64) capNode { return classNode(id, cores, 4, nil) }
	slow := func(id string, cores, speed float64) capNode { return rehearsed(node(id, cores), speed) }
	busy := []capJob{jobOn(1, "a", 3.6)}
	helping := []capJob{{ID: 1, Worker: "a", Cost: 3.6, Helper: true, Share: true, Spec: "queued", Memory: 1, Scratch: 1}}
	cases := []struct {
		name    string
		nodes   []capNode
		running []capJob
		takes   []string
		leaves  []string
	}{
		{"a 0.5x worker too small alone, beside two at 0.7x", []capNode{slow("a", 3, 0.5), slow("b", 3, 0.7), slow("c", 3, 0.7)}, nil, []string{"b", "c"}, []string{"a"}},
		{"a busy worker held at one job, beside an idle pair", []capNode{heldAtOne(classNode("a", 16, 16, nil)), node("b", 3), node("c", 3)}, busy, []string{"b", "c"}, []string{"a"}},
		{"a 0.5x worker with room alone, beside a 0.7x host", []capNode{slow("a", 4, 0.5), slow("b", 4, 0.7), node("c", 3)}, nil, []string{"b", "c"}, []string{"a"}},
		{"two 0.5x workers and nobody else", []capNode{slow("a", 3, 0.5), slow("b", 3, 0.5)}, nil, []string{"a", "b"}, nil},
		// Nothing doubted: a host yields to a worker that holds the job beside the play's own helpers, which then hosts.
		{"a worker running the play's helper, beside an idle pair", []capNode{node("a", 5), node("b", 3), node("c", 3)}, helping, []string{"a"}, []string{"b", "c"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			queued := toneMap4K(2)
			queued.Spec = "queued"
			jobs := append(slices.Clone(c.running), queued)
			for _, id := range c.takes {
				if !claims(id, c.nodes, jobs, queued) {
					t.Errorf("worker %s does not take the job", id)
				}
			}
			for _, id := range c.leaves {
				if claims(id, c.nodes, jobs, queued) {
					t.Errorf("worker %s took the job", id)
				}
			}
		})
	}
}

// The worker making the spec's own job never claims its helper, so no doubt about another worker leaves the helper to it.
func TestAHelperIsNotLeftToTheWorkerThatMayNotClaimIt(t *testing.T) {
	nodes := []capNode{classNode("a", 16, 16, nil), rehearsed(classNode("b", 4, 4, nil), 0.5)}
	viewer := jobOn(1, "a", 3.6)
	helper := toneMap4K(2)
	helper.Helper, helper.Share = true, true
	viewer.Spec, helper.Spec = "s", "s"
	if !claims("b", nodes, []capJob{viewer, helper}, helper) {
		t.Error("the only worker that may claim the helper leaves it unclaimed")
	}
}

// Play admission judges a GPU-decoded 4K HDR tone map at its restart price
// (0.91x cost) even from segment 0, because any play can seek; helper placement
// and preemption keep the from-start price so an admitted pair always gets its
// helper and doubts never delay admitted work.
func TestPlayAdmissionUsesTheRestartGPUPriceForRehearsals(t *testing.T) {
	first := gpuNode(rehearsed(classNode("a", 3.344, 3.344, nil), 0.739))
	second := gpuNode(rehearsed(classNode("b", 3.031, 3.031, nil), 0.805))
	start := gpuToneMap4K(1, 0)
	start.GPUCost, start.RestartGPUCost = 2.628, 3.276
	restart := gpuToneMap4K(2, 430)
	restart.GPUCost, restart.RestartGPUCost = 2.628, 3.276

	for name, job := range map[string]capJob{"from start": start, "restart": restart} {
		if got := judge([]capNode{first}, nil, job); got.Reason != playback.NoWorkerHoldsIt || !strings.Contains(got.Text, "rehearsed") {
			t.Fatalf("%s on single worker: got %q/%q %q, want %s saying what was rehearsed", name, got.How, got.Reason, got.Text, playback.NoWorkerHoldsIt)
		}
		if got := judge([]capNode{first, second}, nil, job); got.How != AdmittedShared {
			t.Fatalf("%s on pair: got %q/%q %q, want %s", name, got.How, got.Reason, got.Text, AdmittedShared)
		}
	}
	// Helper placement stays at the from-start price (not stricter than Play admission).
	if speed, ok := first.rehearsal(restart); !ok || math.Abs(speed-0.739*3.6/2.628) > 1e-6 {
		t.Fatalf("helper rehearsal speed on restart = %v (ok=%v), want from-start GPU speed %v", speed, ok, 0.739*3.6/2.628)
	}
	if first.tooSlow(restart) {
		t.Fatal("tooSlow outside judge doubted a restart that from-start rehearsal clears")
	}
}

func TestQueuedReservationRespectsDoubt(t *testing.T) {
	t.Run("rehearsed slow worker does not leave reserved 4K play exposed to SDR claim", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5), classNode("b", 4, 4, nil)}
		reserved4K := toneMap4K(1)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		sdr := capJob{ID: 2, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		jobs := []capJob{reserved4K, sdr}

		if claims("b", nodes, jobs, sdr) {
			t.Error("healthy worker b claimed live-sdr-hd, leaving reserved live-tonemap-4k on slow worker a")
		}
		if !claims("a", nodes, jobs, sdr) {
			t.Error("worker a did not claim live-sdr-hd even though the reservation belongs on healthy worker b")
		}
		if got := judge(nodes, []capJob{reserved4K}, sdr); got.Reason != "" || !slices.Equal(got.Workers, []string{"a"}) {
			t.Errorf("judge(sdr) beside reserved 4K = %+v, want admitted on worker a", got)
		}
		second4K := toneMap4K(3)
		second4K.Spec = "hdr4k-2"
		if got := judge(nodes, []capJob{reserved4K}, second4K); got.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("judge(second 4K) beside reserved 4K = %+v, want %s", got, playback.NoWorkerWithFreeCores)
		}
	})

	t.Run("unproven start hold keeps reserved 4K play off busy held worker", func(t *testing.T) {
		nodes := []capNode{heldAtOne(classNode("a", 20, 20, nil)), heldAtOne(classNode("b", 16, 16, nil))}
		running := jobOn(1, "a", 2.0)
		reserved4K := toneMap4K(2)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		sdr := capJob{ID: 3, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		jobs := []capJob{running, reserved4K, sdr}

		if claims("b", nodes, jobs, sdr) {
			t.Error("idle worker b claimed live-sdr-hd, pushing reserved live-tonemap-4k past worker a's hold")
		}
		if !claims("a", nodes, jobs, sdr) {
			t.Error("worker a did not claim live-sdr-hd even though it fits under its hold while b holds the reservation")
		}
	})

	t.Run("rehearsed 0.7x pair keeps reserved 4K off 0.5x worker", func(t *testing.T) {
		slow := func(id string, cores, speed float64) capNode {
			return rehearsed(classNode(id, cores, cores, nil), speed)
		}
		nodes := []capNode{slow("a", 4, 0.5), slow("b", 3, 0.7), slow("c", 3, 0.7)}
		reserved4K := toneMap4K(1)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		sdr := capJob{ID: 2, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		jobs := []capJob{reserved4K, sdr}

		if claims("b", nodes, jobs, sdr) || claims("c", nodes, jobs, sdr) {
			t.Error("a 0.7x worker claimed live-sdr-hd, stealing the pair reserved for live-tonemap-4k")
		}
		if !claims("a", nodes, jobs, sdr) {
			t.Error("worker a did not claim live-sdr-hd even though b and c hold the reserved 4K pair")
		}
	})

	t.Run("reserved 4K still protects its room when every worker is doubted", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5)}
		reserved4K := toneMap4K(1)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		sdr := capJob{ID: 2, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		jobs := []capJob{reserved4K, sdr}

		if claims("a", nodes, jobs, sdr) {
			t.Error("worker a claimed live-sdr-hd, dropping the reservation for live-tonemap-4k")
		}
	})

	t.Run("cautious pass does not settle for a lone share and strand a reserved 4K play", func(t *testing.T) {
		// a can hold a 0.65 share (2.34) of 4K but not 4K alone; b is busy with 3.0.
		// Falling through to a lone share on a would leave 1.66 free for SDR and strand 4K.
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.7), classNode("b", 4, 4, nil)}
		runningOnB := jobOn(1, "b", 3.0)
		reserved4K := toneMap4K(2)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		sdr := capJob{ID: 3, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		jobs := []capJob{runningOnB, reserved4K, sdr}

		if claims("a", nodes, jobs, sdr) || claims("b", nodes, jobs, sdr) {
			t.Error("a worker claimed live-sdr-hd, stranding the reserved 4K job on a lone 0.65 share")
		}
		if got := judge(nodes, []capJob{runningOnB, reserved4K}, sdr); got.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("judge(sdr) beside reserved 4K on lone-share fallback = %+v, want %s", got, playback.NoWorkerWithFreeCores)
		}
	})

	t.Run("helperFits places queued reservations cautiously to match claiming", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5), classNode("b", 3, 3, nil), classNode("c", 4, 4, nil)}
		sharedViewer := toneMap4K(1)
		sharedViewer.Spec, sharedViewer.Worker, sharedViewer.Share = "shared", "b", true
		reserved4K := toneMap4K(2)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		helper := toneMap4K(3)
		helper.Spec, helper.Helper, helper.Share = "shared", true, true
		jobs := []capJob{sharedViewer, reserved4K}
		barred := map[string]bool{"b": true}

		if _, ok := helperFits(nodes, jobs, helper, barred, everyJob); ok {
			t.Error("helperFits placed reserved 4K on slow worker a instead of c, falsely reporting room for the helper")
		}
	})

	t.Run("older queued SDR does not steal healthy worker from newer reserved 4K", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5), classNode("b", 4, 4, nil)}
		sdr := capJob{ID: 1, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		reserved4K := toneMap4K(2)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		jobs := []capJob{sdr, reserved4K}

		if claims("b", nodes, jobs, sdr) {
			t.Error("healthy worker b claimed older live-sdr-hd, leaving newer reserved live-tonemap-4k on slow worker a")
		}
		if !claims("a", nodes, jobs, sdr) {
			t.Error("worker a did not claim older live-sdr-hd while healthy worker b holds newer reserved 4K")
		}
	})

	t.Run("cautious-first applies only to reserved jobs, not unreserved queued jobs", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5), classNode("b", 4, 4, nil)}
		unreserved4K := toneMap4K(1)
		unreserved4K.Spec = "hdr4k"
		sdr := capJob{ID: 2, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}

		if got := judge(nodes, []capJob{unreserved4K}, sdr); got.Reason != "" || !slices.Equal(got.Workers, []string{"b"}) {
			t.Errorf("judge(sdr) beside unreserved queued 4K = %+v, want admitted on worker b", got)
		}
	})

	t.Run("claimOthers places reservations cautiously on the healthy worker", func(t *testing.T) {
		nodes := []capNode{rehearsed(classNode("a", 4, 4, nil), 0.5), classNode("b", 4, 4, nil)}
		reserved4K := toneMap4K(1)
		reserved4K.Spec, reserved4K.Reserved = "hdr4k", true
		queued := capJob{ID: 2, Spec: "other", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		others := (&Worker{ID: "a"}).claimOthers(nodes, []capJob{reserved4K, queued}, queued, true, true)
		if others.free["b"] >= 1.4 {
			t.Errorf("claimOthers left %g free on healthy worker b; expected reserved 4K on b", others.free["b"])
		}
		if others.free["a"] < 4-coresSlack {
			t.Errorf("claimOthers used cores on slow worker a (free=%g); expected reserved 4K on healthy worker b", others.free["a"])
		}
	})
}

// A viewer job from start=0 on GPU workers rehearsed between the from-start
// price and the restart price (too slow for solo under restart pricing, fast
// enough to share) must be treated as shared by sharedSpec and must not be
// claimed solo by cautiousClaim.
func TestSharedSpecAndCautiousClaimUseRestartGPUPriceForViewerJobs(t *testing.T) {
	a := gpuNode(rehearsed(classNode("a", 2.569, 2.635, nil), 0.735))
	b := gpuNode(rehearsed(classNode("b", 3.411, 3.476, nil), 0.730))
	nodes := []capNode{a, b}
	viewer := gpuToneMap4K(1, 0)
	viewer.Spec, viewer.GPUCost, viewer.RestartGPUCost = "s", 2.628, 3.276

	if got := judge(nodes, nil, viewer); got.Reason != "" || got.How != AdmittedShared {
		t.Fatalf("judge = %+v, want %s", got, AdmittedShared)
	}
	if !sharedSpec(nodes, nil, viewer) {
		t.Error("sharedSpec(queued viewer) = false, want true under restart GPU rehearsal pricing")
	}
	runningViewer := viewer
	runningViewer.Worker = "a"
	helper := viewer
	helper.ID, helper.Helper, helper.Start = 2, true, 4
	if !sharedSpec(nodes, []capJob{runningViewer, helper}, helper) {
		t.Error("sharedSpec(helper beside running viewer on a) = false, want true under restart GPU rehearsal pricing")
	}
	mine := newLedger(nodes, []capJob{viewer}, func(j capJob) bool { return j.Worker == "a" })
	take, shared, held := (&Worker{ID: "a"}).cautiousClaim(mine, nodes, []capJob{viewer}, viewer)
	if !take || !shared || !held {
		t.Errorf("cautiousClaim on a = (take=%v, shared=%v, held=%v), want (true, true, true)", take, shared, held)
	}
}

// A partner helper always starts at a later chunk (start >= chunk size > 0)
// and pays RestartGPUCost, so a start=0 play must not be admitted as shared
// when no partner holds 0.65 * RestartGPUCost even if it holds 0.65 * GPUCost.
func TestSharedPairPricesPartnerAtRestartGPUCostFromStart(t *testing.T) {
	job := gpuToneMap4K(1, 0)
	job.Spec, job.GPUCost, job.RestartGPUCost = "s", 2.628, 3.276
	// 2.0 > 0.65*2.628 (1.7082) and 2.0 < 0.65*3.276 (2.1294).
	cases := []struct {
		name  string
		nodes []capNode
	}{
		{
			name: "two 2.0-core GPU workers",
			nodes: []capNode{
				gpuNode(classNode("a", 2.0, 2.0, nil)),
				gpuNode(classNode("b", 2.0, 2.0, nil)),
			},
		},
		{
			name: "rehearsed host and 2.0-core no-helpers partner",
			nodes: func() []capNode {
				host := gpuNode(rehearsed(classNode("a", 2.5, 2.5, nil), 0.735))
				partner := gpuNode(classNode("b", 2.0, 2.0, nil))
				partner.NoHelpers = true
				return []capNode{host, partner}
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := judge(tc.nodes, nil, job); got.Reason != playback.NoWorkerHoldsIt {
				t.Errorf("judge = %+v, want %s because no partner holds 0.65*RestartGPUCost (%.4f)", got, playback.NoWorkerHoldsIt, shareFraction*job.RestartGPUCost)
			}
		})
	}
}

// A reserved start=0 GPU 4K job on workers rehearsed between the from-start
// price and the restart price (0.73..0.91) must reserve both host and partner
// under restart rehearsal pricing and be treated as doubted by doubtedOnAny so
// concurrent Plays, claims, and helpers cannot steal its partner or healthy
// worker.
func TestReservedGPUFourKJobUsesRestartRehearsalPricing(t *testing.T) {
	t.Run("placeReserved reserves pair so judge, claims, and helperFits keep partner", func(t *testing.T) {
		a := gpuNode(rehearsed(classNode("a", 2.569, 2.635, nil), 0.735))
		b := gpuNode(rehearsed(classNode("b", 3.411, 3.476, nil), 0.730))
		nodes := []capNode{a, b}
		reserved4K := gpuToneMap4K(1, 0)
		reserved4K.Spec, reserved4K.GPUCost, reserved4K.RestartGPUCost, reserved4K.Reserved = "hdr4k", 2.628, 3.276, true

		// Verify placeReserved places the reserved job on both workers (not solo on a).
		l := newLedger(nodes, nil, everyJob)
		placed := l.placeReserved([]capJob{reserved4K}, reserved4K)
		if len(placed) != 2 {
			t.Fatalf("placeReserved placed on %v, want 2 workers (shared pair)", placed)
		}
		if l.cautious || l.rehearseRestart {
			t.Fatalf("placeReserved leaked flags: cautious=%v rehearseRestart=%v", l.cautious, l.rehearseRestart)
		}

		// A new 4K tone-map must see both workers' shares held by the reservation.
		second4K := gpuToneMap4K(2, 0)
		second4K.Spec, second4K.GPUCost, second4K.RestartGPUCost = "hdr4k-2", 2.628, 3.276
		if got := judge(nodes, []capJob{reserved4K}, second4K); got.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("judge(second 4K) beside reserved pair = %+v, want %s", got, playback.NoWorkerWithFreeCores)
		}

		// A queued SDR job (Cost 1.5, share 0.975) exceeds a's unreserved
		// remainder (2.635 - 1.7082 = 0.9268) and b's (3.476 - 2.1294 = 1.3466),
		// so neither worker may claim it solo or as a shared pair.
		sdr := capJob{ID: 3, Spec: "sdr", Cost: 1.5, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		if claims("b", nodes, []capJob{reserved4K, sdr}, sdr) {
			t.Error("worker b claimed SDR, stealing reserved 4K job's partner share")
		}
		if claims("a", nodes, []capJob{reserved4K, sdr}, sdr) {
			t.Error("worker a claimed SDR, stealing reserved 4K job's host share")
		}

		// helperFits must also see b's partner share reserved (3.476 - 2.1294 =
		// 1.3466 < 1.4).
		helper := capJob{ID: 4, Spec: "other", Helper: true, Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		if used, ok := helperFits(nodes, []capJob{reserved4K}, helper, nil, everyJob); ok {
			t.Errorf("helperFits placed helper on %v, stealing reserved 4K job's room", used)
		}
	})

	t.Run("doubtedOnAny uses restart pricing for viewer jobs and from-start for helpers", func(t *testing.T) {
		a := gpuNode(rehearsed(classNode("a", 2.569, 2.635, nil), 0.735))
		b := gpuNode(classNode("b", 4.0, 4.0, nil))
		nodes := []capNode{a, b}
		reserved4K := gpuToneMap4K(2, 0)
		reserved4K.Spec, reserved4K.GPUCost, reserved4K.RestartGPUCost, reserved4K.Reserved = "hdr4k", 2.628, 3.276, true
		if !doubtedOnAny(nodes, reserved4K) {
			t.Fatal("doubtedOnAny(reserved viewer 4K) = false, want true under restart GPU rehearsal pricing")
		}
		helper4K := reserved4K
		helper4K.Helper = true
		if doubtedOnAny(nodes, helper4K) {
			t.Fatal("doubtedOnAny(helper 4K) = true, want false under from-start GPU rehearsal pricing")
		}
		// An older queued SDR job must leave healthy worker b for the newer
		// reserved 4K job instead of claiming b.
		sdr := capJob{ID: 1, Spec: "sdr", Cost: 1.4, Class: "live-sdr-hd", Memory: 1, Scratch: 1}
		if claims("b", nodes, []capJob{sdr, reserved4K}, sdr) {
			t.Error("healthy worker b claimed older SDR, stealing it from newer reserved 4K GPU job")
		}
		if !claims("a", nodes, []capJob{sdr, reserved4K}, sdr) {
			t.Error("worker a did not claim older SDR while healthy worker b holds newer reserved 4K GPU job")
		}
	})
}
