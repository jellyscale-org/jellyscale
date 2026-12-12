package transcode

import (
	"log/slog"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// The measured classes, as Spec.Price gives them.
const (
	sdJob    = 160 * playback.MiB
	hdJob    = 850 * playback.MiB
	fourKJob = 19 * playback.GiB / 10
	copyJob  = 100 * playback.MiB
)

// budgetNode is a worker with plenty of cores and the budgets given.
func budgetNode(id string, memory, scratch int64) capNode {
	return capNode{ID: id, Cores: 16, Start: 16, Memory: memory, Scratch: scratch}
}

// heldJob is a viewer's job held on a worker.
func heldJob(id int64, worker string, cost float64, memory, scratch int64) capJob {
	return capJob{ID: id, Worker: worker, Cost: cost, Memory: memory, Scratch: scratch, Spec: "held"}
}

// A second viewer whose priced job fits what the first viewer's job leaves of every budget is admitted.
func TestASecondViewerWhoseJobFitsTheRemainingBudgetsIsAdmitted(t *testing.T) {
	nodes := []capNode{budgetNode("w", 3*playback.GiB, 2*playback.GiB)}
	jobs := []capJob{heldJob(1, "w", 1.6, fourKJob, 200*playback.MiB)}
	a := judge(nodes, jobs, capJob{Cost: 1.4, Memory: hdJob, Scratch: 200 * playback.MiB, Spec: "new"})
	if a.Reason != "" || a.How != AdmittedOnOneWorker {
		t.Errorf("refused with %s (%s), want admitted on the worker", a.Reason, a.Text)
	}
}

// When the first viewer's charge plus the newcomer's passes the memory budget the start is refused as busy, though
// the cores are free, and the refusal names memory.
func TestANewStartPastTheMemoryBudgetIsRefusedAsBusy(t *testing.T) {
	nodes := []capNode{budgetNode("w", 2*playback.GiB, 10*playback.GiB)}
	jobs := []capJob{heldJob(1, "w", 1.6, fourKJob, 0)}
	a := judge(nodes, jobs, capJob{Cost: 1.4, Memory: hdJob, Spec: "new"})
	if a.Reason != playback.NoWorkerWithFreeMemory || !strings.Contains(a.Text, "memory is short") {
		t.Errorf("got %s (%s), want %s naming memory", a.Reason, a.Text, playback.NoWorkerWithFreeMemory)
	}
}

// The same for scratch space: a copy's scratch past what the first viewer's job leaves is refused as busy.
func TestANewStartPastTheScratchBudgetIsRefusedAsBusy(t *testing.T) {
	nodes := []capNode{budgetNode("w", 8*playback.GiB, playback.GiB)}
	jobs := []capJob{heldJob(1, "w", 0.05, copyJob, 700*playback.MiB)}
	a := judge(nodes, jobs, capJob{Cost: 0.05, Copy: true, Memory: copyJob, Scratch: 400 * playback.MiB, Spec: "new"})
	if a.Reason != playback.NoWorkerWithFreeScratch || !strings.Contains(a.Text, "scratch space is short") {
		t.Errorf("got %s (%s), want %s naming scratch", a.Reason, a.Text, playback.NoWorkerWithFreeScratch)
	}
}

// Cores short with budgets to spare is still the cores refusal, worded as before.
func TestCoresShortIsStillRefusedForCores(t *testing.T) {
	nodes := []capNode{{ID: "w", Cores: 2, Start: 2, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB}}
	jobs := []capJob{heldJob(1, "w", 1.6, fourKJob, 0)}
	a := judge(nodes, jobs, capJob{Cost: 1.4, Memory: hdJob, Whole: true, Spec: "new"})
	if a.Reason != playback.NoWorkerWithFreeCores || !strings.HasPrefix(a.Text, "cores are short") {
		t.Errorf("got %s (%s), want %s", a.Reason, a.Text, playback.NoWorkerWithFreeCores)
	}
}

// A job no worker's budget holds even empty is refused as such, which waiting does not change.
func TestAJobPastEveryWorkersBudgetIsRefusedForTheBudget(t *testing.T) {
	nodes := []capNode{budgetNode("a", playback.GiB, 8*playback.GiB), budgetNode("b", playback.GiB, 8*playback.GiB)}
	a := judge(nodes, nil, capJob{Cost: 1.6, Memory: fourKJob, Spec: "new"})
	if a.Reason != playback.NoWorkerHasTheMemory || !strings.Contains(a.Text, "memory is short") {
		t.Errorf("got %s (%s), want %s naming memory", a.Reason, a.Text, playback.NoWorkerHasTheMemory)
	}
	nodes = []capNode{budgetNode("a", 8*playback.GiB, playback.MiB)}
	if a := judge(nodes, nil, capJob{Cost: 0.05, Copy: true, Memory: copyJob, Scratch: 2 * playback.MiB, Spec: "new"}); a.Reason != playback.NoWorkerHasTheScratch {
		t.Errorf("got %s (%s), want %s", a.Reason, a.Text, playback.NoWorkerHasTheScratch)
	}
}

// A worker that publishes no budget, as a release before budgets does, holds nothing: zero is never unlimited.
func TestAWorkerWithNoBudgetHoldsNothing(t *testing.T) {
	for _, n := range []capNode{budgetNode("w", 0, 8*playback.GiB), budgetNode("w", 8*playback.GiB, 0)} {
		if a := judge([]capNode{n}, nil, capJob{Cost: 0.05, Copy: true, Memory: copyJob, Scratch: playback.MiB, Spec: "new"}); a.Reason == "" {
			t.Errorf("a worker with memory %d and scratch %d took a job", n.Memory, n.Scratch)
		}
	}
}

// A helper needs only a share of its play's cores but all of its memory: its ffmpeg holds the full frame and filter
// state. A partner with the share of cores and too little memory takes no helper.
func TestAHelperIsChargedItsWholeMemory(t *testing.T) {
	helper := capJob{Cost: 3.2, Helper: true, Share: true, Memory: fourKJob, Spec: "s"}
	l := newLedger([]capNode{{ID: "p", Cores: 2.1, Start: 2.1, Memory: fourKJob - 1, Scratch: playback.GiB}}, nil, func(capJob) bool { return true })
	if l.fits("p", helper) {
		t.Error("a partner with the cores share and less than the whole memory took the helper")
	}
	l.memory["p"] = fourKJob
	if !l.fits("p", helper) {
		t.Error("a partner with the cores share and the whole memory refused the helper")
	}
}

// A helper the first viewer's next fall-behind window depends on (Kept) does not give way: the newcomer is refused.
// One that does not gives way, and the newcomer is admitted.
func TestOnlyAHelperNoViewerDependsOnGivesWay(t *testing.T) {
	nodes := []capNode{budgetNode("w", 2*playback.GiB, 8*playback.GiB)}
	newcomer := capJob{Cost: 1.4, Memory: hdJob, Spec: "new"}
	for _, kept := range []bool{false, true} {
		helper := capJob{ID: 2, Worker: "w", Cost: 1.6, Helper: true, Memory: fourKJob, Spec: "first", Kept: kept}
		a := judge(nodes, []capJob{helper}, newcomer)
		if admitted := a.Reason == ""; admitted == kept {
			t.Errorf("kept %v: admitted %v (%s)", kept, admitted, a.Text)
		}
	}
}

// A worker's budgets are what it is configured with, else its cgroup memory limit and the space free in its scratch
// folder, its memory less the reserve for its slotted jobs whatever the source. With neither a setting nor a limit its
// memory budget is 0, never the machine's whole memory: it takes nothing and says so as an error.
func TestAWorkersBudgetsComeFromItsSettingOrLimitLessTheSlotReserve(t *testing.T) {
	for _, c := range []struct {
		name                    string
		w                       *Worker
		wantMemory, wantScratch int64
		wantError               bool
	}{
		{"its cgroup limit and free space", &Worker{Kernel: &fakeKernel{memory: 4 * playback.GiB, free: 3 * playback.GiB}},
			4*playback.GiB - 800*playback.MiB, 3 * playback.GiB, false},
		{"configured, over a larger limit", &Worker{MemoryBudget: 2 * playback.GiB, ScratchBudget: 2 * playback.GiB, Kernel: &fakeKernel{memory: 64 * playback.GiB}},
			2*playback.GiB - 800*playback.MiB, 2 * playback.GiB, false},
		{"configured, with no limit", &Worker{MemoryBudget: 2 * playback.GiB, Kernel: &fakeKernel{memory: -1}},
			2*playback.GiB - 800*playback.MiB, 1 << 40, false},
		{"neither configured nor limited", &Worker{Kernel: &fakeKernel{memory: -1}}, 0, 1 << 40, true},
		{"a limit under the reserve", &Worker{Kernel: &fakeKernel{memory: 512 * playback.MiB}}, 0, 1 << 40, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var logged strings.Builder
			c.w.Log = slog.New(slog.NewTextHandler(&logged, nil))
			memory, scratch := c.w.budgets()
			if memory != c.wantMemory || scratch != c.wantScratch {
				t.Errorf("budgets %d and %d, want %d and %d", memory, scratch, c.wantMemory, c.wantScratch)
			}
			if got := strings.Contains(logged.String(), "level=ERROR"); got != c.wantError {
				t.Errorf("logged an error %v, want %v:\n%s", got, c.wantError, logged.String())
			}
		})
	}
}
