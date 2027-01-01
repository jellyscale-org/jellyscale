package transcode

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

func counterVal(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestUploadWatchDistinguishesSlowMadeStoreFromSlowCPUAndStalledFFmpeg(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	makeProgress := func(speed float64) *progress {
		p := &progress{now: clock, began: now.Add(-10 * time.Second)}
		p.samples = []sample{
			{film: 0, active: 0},
			{film: 10 * speed, active: 10},
		}
		return p
	}

	t.Run("Put blocked in flight while ffmpeg runs at real time is store", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(1.5)
		u.beginPut()
		now = now.Add(5 * time.Second)
		p.samples = append(p.samples, sample{film: 22.5, active: 15})
		if got := u.slowCause(p); got != "store" {
			t.Errorf("slowCause = %q, want store", got)
		}
	})

	t.Run("Put blocked in flight after ffmpeg exited cleanly is store even as speed decays", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(2.0)
		u.noteFFmpegDone()
		u.beginPut()
		// 25 s after ffmpeg exited, progress.speed() has decayed below 1.0,
		// because ffmpeg is already done and uploads are all that remain.
		now = now.Add(25 * time.Second)
		if got := u.slowCause(p); got != "store" {
			t.Errorf("slowCause = %q, want store", got)
		}
	})

	t.Run("Cumulative slow Puts below real time while ffmpeg keeps up is store", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(2.0)
		for range 2 {
			u.beginPut()
			now = now.Add(6 * time.Second)
			u.endPut(false)
			u.noteStored()
		}
		p.samples = []sample{{film: 0, active: 0}, {film: 24, active: 12}}
		p.began = now.Add(-12 * time.Second)
		if got := u.slowCause(p); got != "store" {
			t.Errorf("slowCause = %q, want store (12 s of Put for 8 s of film)", got)
		}
	})

	t.Run("Made-store Put error is store", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		u.beginPut()
		u.endPut(true)
		if got := u.slowCause(nil); got != "store" {
			t.Errorf("slowCause = %q, want store", got)
		}
	})

	t.Run("Slow CPU with fast Puts is not store", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(0.5)
		for range 3 {
			u.beginPut()
			now = now.Add(20 * time.Millisecond)
			u.endPut(false)
			u.noteStored()
		}
		if got := u.slowCause(p); got != "" {
			t.Errorf("slowCause = %q, want empty (machine, not store)", got)
		}
	})

	t.Run("Completing 8 s Put on a 0.85x shared worker stays store between Puts and clears after recovery", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(0.85) // Below 1.0x, as a shared worker runs.
		for range 6 {
			u.beginPut()
			now = now.Add(20 * time.Millisecond)
			u.endPut(false)
			u.noteStored()
		}
		u.beginPut()
		now = now.Add(8 * time.Second)
		u.endPut(false)
		u.noteStored()
		// Start next Put, 2 s in (inFlight < 4 s): must still report "store" so heartbeat never clears it.
		u.beginPut()
		now = now.Add(2 * time.Second)
		if got := u.slowCause(p); got != "store" {
			t.Errorf("slowCause between completing slow Puts on 0.85x worker = %q, want store", got)
		}
		u.endPut(false)
		// Store recovers: after slowPutHold passes with fast Puts, slowCause clears.
		now = now.Add(slowPutHold + time.Second)
		if got := u.slowCause(p); got != "" {
			t.Errorf("slowCause after store recovery = %q, want empty", got)
		}
	})

	t.Run("Stalled ffmpeg with fast Puts is not store", func(t *testing.T) {
		u := &uploadWatch{now: clock}
		p := makeProgress(1.5)
		u.beginPut()
		now = now.Add(15 * time.Millisecond)
		u.endPut(false)
		u.noteStored()
		// ffmpeg stops writing progress for 15 s (SIGSTOP / hang).
		now = now.Add(15 * time.Second)
		if got := u.slowCause(p); got != "" {
			t.Errorf("slowCause = %q, want empty (stalled ffmpeg, not store)", got)
		}
	})
}

type fakeCheckStore struct {
	present map[string]bool
	stats   int
	opens   int
}

func (f *fakeCheckStore) Stat(_ context.Context, key string) (store.Object, error) {
	f.stats++
	if f.present[key] {
		return store.Object{Key: key, Size: 1}, nil
	}
	return store.Object{}, store.ErrNotFound
}
func (f *fakeCheckStore) Open(_ context.Context, key string, _ int64, _ string) (io.ReadCloser, store.Object, error) {
	f.opens++
	return nil, store.Object{}, store.ErrRefused
}
func (f *fakeCheckStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, store.ErrNotFound
}
func (f *fakeCheckStore) Put(context.Context, string, io.Reader) error { return nil }
func (f *fakeCheckStore) Delete(context.Context, string) error         { return nil }
func (f *fakeCheckStore) Holds(context.Context) (bool, error)          { return true, nil }
func (f *fakeCheckStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, nil
}

func TestFirstMissingMakesAtMostFourOpensAndCountsThem(t *testing.T) {
	loc := "check-opens-unit"
	cases := []struct {
		name        string
		present     []int
		wantMissing bool
		wantSeg     int
		wantOpens   int
	}{
		{"all stored", []int{0, 1, 2, 3}, false, 0, 2},
		{"first missing", []int{1, 2, 3}, true, 0, 1},
		{"second missing", []int{0, 2}, true, 1, 3},
		{"third missing", []int{0, 1}, true, 2, 4},
		{"last missing", []int{0, 1, 2}, true, 3, 4},
		{"none stored", nil, true, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeCheckStore{present: map[string]bool{}}
			for _, n := range tc.present {
				st.present[pieceKey("h", 0, n)] = true
			}
			w := &Worker{Segments: st, SegmentsURI: loc}
			beforeOK := counterVal(t, checkOpens.WithLabelValues(loc, "ok"))
			beforeNF := counterVal(t, checkOpens.WithLabelValues(loc, "not_found"))

			seg, missing := w.firstMissing(context.Background(), "h", 0, 0, 4)
			if missing != tc.wantMissing || seg != tc.wantSeg {
				t.Errorf("firstMissing = (%d, %v), want (%d, %v)", seg, missing, tc.wantSeg, tc.wantMissing)
			}
			if st.opens != 0 {
				t.Errorf("Open called %d times during firstMissing, want 0 (must use Stat)", st.opens)
			}
			if st.stats != tc.wantOpens || st.stats > 4 {
				t.Errorf("stats = %d, want %d (<= 4)", st.stats, tc.wantOpens)
			}
			delta := (counterVal(t, checkOpens.WithLabelValues(loc, "ok")) - beforeOK) +
				(counterVal(t, checkOpens.WithLabelValues(loc, "not_found")) - beforeNF)
			if int(delta) != tc.wantOpens {
				t.Errorf("checkOpens counter delta = %v, want %d", delta, tc.wantOpens)
			}
		})
	}
}

func TestLedgerPairReservationAndWorkersList(t *testing.T) {
	nodes := []capNode{
		{ID: "w1", Cores: 2.72},
		{ID: "w2", Cores: 2.72},
		{ID: "w3", Cores: 2.72},
	}
	queued := []capJob{
		{ID: 1, Cost: 3.2, Spec: "filmA"},
	}
	// One queued shared 3.2 job reserves 2.08 on two workers, leaving 0.64 on
	// two and 2.72 on w3.
	l := newLedger(nodes, queued, viewerJobs)
	l.placeQueued(queued, viewerJobs)
	free := []float64{l.free["w1"], l.free["w2"], l.free["w3"]}
	slices.Sort(free)
	if free[0] < 0.63 || free[0] > 0.65 || free[1] < 0.63 || free[1] > 0.65 || free[2] < 2.71 {
		t.Fatalf("unexpected free cores after queued pair reservation: %v", free)
	}

	// Admission on 3 idle 2.72 workers names the host and BOTH other workers
	// that have a helper's share free.
	idle := newLedger(nodes, nil, viewerJobs)
	adm := idle.admit(capJob{Cost: 3.2, Spec: "filmA"})
	if adm.How != AdmittedShared || adm.Reason != "" {
		t.Fatalf("admit = %+v, want shared", adm)
	}
	if len(adm.Workers) != 3 {
		t.Errorf("Workers = %v, want all 3 workers with host + free helper shares", adm.Workers)
	}

	// Two workers at 2.72 with one busy: pairCouldHold is true -> busy, not too slow.
	twoNodes := []capNode{{ID: "a", Cores: 2.72}, {ID: "b", Cores: 2.72}}
	busy := newLedger(twoNodes, []capJob{{ID: 2, Worker: "b", Cost: 3.2, Spec: "other"}}, viewerJobs)
	refused := busy.admit(capJob{Cost: 3.2, Spec: "filmA"})
	if refused.Reason != playback.NoWorkerWithFreeCores {
		t.Errorf("busy pair reason = %q (%s), want %s", refused.Reason, refused.Text, playback.NoWorkerWithFreeCores)
	}

	// Two workers at 2.05: neither alone nor pair holds 3.2 -> NoWorkerHoldsIt.
	small := newLedger([]capNode{{ID: "a", Cores: 2.05}, {ID: "b", Cores: 2.05}}, nil, viewerJobs)
	tooSlow := small.admit(capJob{Cost: 3.2, Spec: "filmA"})
	if tooSlow.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("too-small pair reason = %q (%s), want %s", tooSlow.Reason, tooSlow.Text, playback.NoWorkerHoldsIt)
	}
}

// An unreserved queued shared job reserves its pair shares only when some
// worker could claim it. When the jobs running leave no partner able to
// take its helper share, no worker could claim it, so it reserves nothing
// and a play that fits the free room on one worker is admitted. A reserved
// shared job always reserves its pair (or its lone host share where a
// blocker it counts leaves no pair): the preemptible helpers blocking it
// are cancelled when its first media request promotes it, so concurrent
// Plays still serialize and workers still cannot spend its room, beside a
// running helper or Prepare job exactly as beside none.
func TestJudgeQueuedSharedJobReservesOnlyWhenClaimable(t *testing.T) {
	const budget = 1 << 40
	node := func(id string) capNode {
		return capNode{ID: id, Cores: 3.07, Start: 3.07, Memory: budget, Scratch: budget}
	}
	nodes := []capNode{node("a"), node("b")}
	play2 := capJob{Cost: 2.0, Spec: "play"}    // hdr1080-sized newcomer
	play36 := capJob{Cost: 3.6, Spec: "play36"} // hdr4k-sized newcomer
	shared := capJob{ID: 1, Cost: 3.6, Spec: "shared"}
	reserved := shared
	reserved.Reserved = true

	// couldClaim is the claim rule's own answer, per worker: the premise
	// that no worker (or some worker) could claim a job right now.
	couldClaim := func(ns []capNode, jobs []capJob, queued capJob) bool {
		for _, n := range ns {
			w := &Worker{ID: n.ID, NoHelpers: n.NoHelpers}
			mine := newLedger(ns, jobs, func(j capJob) bool { return j.Worker == n.ID })
			if w.mayClaim(mine, ns, jobs, queued) {
				return true
			}
		}
		return false
	}
	wantRefused := func(t *testing.T, ns []capNode, jobs []capJob, job capJob) {
		t.Helper()
		if got := judge(ns, jobs, job); got.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("judge(%s) beside queued shared job = %+v, want %s", job.Spec, got, playback.NoWorkerWithFreeCores)
		}
	}
	wantAdmitted := func(t *testing.T, ns []capNode, jobs []capJob, job capJob) {
		t.Helper()
		if got := judge(ns, jobs, job); got.Reason != "" || got.How != AdmittedOnOneWorker {
			t.Errorf("judge(%s) beside queued shared job = %+v, want admitted on one worker", job.Spec, got)
		}
	}
	// wantProtected says no worker may claim queued beside the reserved job.
	wantProtected := func(t *testing.T, ns []capNode, jobs []capJob, queued capJob) {
		t.Helper()
		if couldClaim(ns, jobs, queued) {
			t.Errorf("some worker could claim %s (%+v) beside the reserved shared job, stealing its room", queued.Spec, queued)
		}
	}

	t.Run("claimable queued shared job still reserves its pair", func(t *testing.T) {
		jobs := []capJob{shared}
		if !couldClaim(nodes, jobs, shared) {
			t.Fatal("premise: queued shared job is not claimable, want the claimable case")
		}
		wantRefused(t, nodes, jobs, play2)
	})
	t.Run("claimable reserved shared job still reserves its pair", func(t *testing.T) {
		jobs := []capJob{reserved}
		if !couldClaim(nodes, jobs, reserved) {
			t.Fatal("premise: reserved shared job is not claimable as-if promoted, want the claimable case")
		}
		wantRefused(t, nodes, jobs, play2)
	})
	t.Run("partner blocked by a running helper", func(t *testing.T) {
		// The helper runs shared (readCapacity marks it Share), leaving b
		// 3.07-0.91 free: no partner for the queued job's helper share.
		helper := capJob{ID: 2, Worker: "b", Cost: 1.4, Spec: "other", Helper: true, Share: true}
		jobs := []capJob{helper, shared}
		if couldClaim(nodes, jobs, shared) {
			t.Fatal("premise: queued shared job is claimable, want the unclaimable case")
		}
		wantAdmitted(t, nodes, jobs, play2)
	})
	t.Run("partner blocked by a running viewer job", func(t *testing.T) {
		viewer := capJob{ID: 2, Worker: "b", Cost: 1.6, Spec: "other"}
		jobs := []capJob{viewer, shared}
		if couldClaim(nodes, jobs, shared) {
			t.Fatal("premise: queued shared job is claimable, want the unclaimable case")
		}
		wantAdmitted(t, nodes, jobs, play2)
	})
	t.Run("partner blocked by a running kept helper", func(t *testing.T) {
		kept := capJob{ID: 2, Worker: "b", Cost: 3.0, Spec: "other", Helper: true, Share: true, Kept: true}
		jobs := []capJob{kept, shared}
		if couldClaim(nodes, jobs, shared) {
			t.Fatal("premise: queued shared job is claimable, want the unclaimable case")
		}
		wantAdmitted(t, nodes, jobs, play2)
	})
	t.Run("reserved shared job keeps its pair beside a running helper", func(t *testing.T) {
		// Reserve placed the row without preempting: the helper is still
		// running, so the claim rule cannot take the reserved job yet.
		// Its pair room is nevertheless reserved until promotion cancels
		// the helper, and no later job may claim onto either worker.
		helper := capJob{ID: 2, Worker: "b", Cost: 1.4, Spec: "other", Helper: true, Share: true}
		jobs := []capJob{helper, reserved}
		if couldClaim(nodes, jobs, reserved) {
			t.Fatal("premise: reserved job claimable before promotion preempts the helper")
		}
		wantRefused(t, nodes, jobs, play36)
		wantRefused(t, nodes, jobs, play2)
		wantProtected(t, nodes, jobs, capJob{ID: 3, Cost: 2.0, Spec: "next"})
		wantProtected(t, nodes, jobs, capJob{ID: 4, Cost: 1.4, Spec: "next-helper", Helper: true})
	})
	t.Run("reserved shared job keeps its pair beside a running prepare job", func(t *testing.T) {
		prepare := capJob{ID: 2, Worker: "b", Cost: 1.4, Spec: "other", Helper: true, Prepare: true}
		jobs := []capJob{prepare, reserved}
		if couldClaim(nodes, jobs, reserved) {
			t.Fatal("premise: reserved job claimable before promotion preempts the prepare job")
		}
		wantRefused(t, nodes, jobs, play36)
		wantRefused(t, nodes, jobs, play2)
		wantProtected(t, nodes, jobs, capJob{ID: 3, Cost: 2.0, Spec: "next"})
		wantProtected(t, nodes, jobs, capJob{ID: 4, Cost: 1.4, Spec: "next-prepare", Helper: true, Prepare: true})
	})
	t.Run("reserved shared job keeps its host share beside a kept helper blocking its pair", func(t *testing.T) {
		// A kept helper cannot be preempted at promotion, so the reserved
		// job cannot reserve its partner share on b; it still holds its host
		// share on a rather than disappearing from the ledger.
		kept := capJob{ID: 2, Worker: "b", Cost: 3.0, Spec: "other", Helper: true, Share: true, Kept: true}
		jobs := []capJob{kept, reserved}
		wantRefused(t, nodes, jobs, play2)
	})
	t.Run("reserved pair stands beside the asker's own running job", func(t *testing.T) {
		// The asking viewer's own job on b is replaced by its new play, so
		// it must not make another viewer's reservation look unclaimable.
		own := capJob{ID: 2, Worker: "b", Cost: 1.6, Spec: "own", Own: true}
		wantRefused(t, nodes, []capJob{own, reserved}, play36)
	})
	t.Run("queued shared claim check follows the asker's keep beside its own job", func(t *testing.T) {
		// The own job on b will be replaced, so the claim check does not
		// count it; the queued shared job is claimable and reserves its pair.
		own := capJob{ID: 2, Worker: "b", Cost: 1.6, Spec: "own", Own: true}
		wantRefused(t, nodes, []capJob{own, shared}, play2)
	})
	t.Run("second queued shared job takes no lone share without a running shared play", func(t *testing.T) {
		three := []capNode{node("a"), node("b"), node("c")}
		second := shared
		second.ID = 2
		jobs := []capJob{shared, second}
		// The first job reserves its pair on two workers; the second fits
		// nowhere as a pair, and no play of its spec is running shared, so
		// it reserves no lone share on the third worker either.
		wantAdmitted(t, three, jobs, play2)
	})
	t.Run("queued shared job keeps its host share beside a running same-spec helper", func(t *testing.T) {
		// The claim rule ignores helpers of the job's own spec, so host a
		// can still claim its share beside b's helper; the admission ledger
		// counts the kept helper on b and takes the lone host share on a.
		helper := capJob{ID: 2, Worker: "b", Cost: 2.0, Spec: "shared", Helper: true, Share: true, Kept: true}
		second := shared
		second.ID = 3
		wantRefused(t, nodes, []capJob{helper, second}, play2)
	})
	t.Run("queued shared job behind a queued solo job takes no lone share", func(t *testing.T) {
		solo := capJob{ID: 1, Cost: 1.6, Spec: "solo"}
		jobs := []capJob{solo, shared}
		wantAdmitted(t, nodes, jobs, play2)
	})
	t.Run("many concurrent reservations still refuse the next play", func(t *testing.T) {
		var ns []capNode
		var jobs []capJob
		for i := range 7 {
			ns = append(ns, node(string(rune('a'+i))))
			ns = append(ns, node(string(rune('h'+i))))
		}
		for i := range 7 {
			jobs = append(jobs, capJob{ID: int64(i + 1), Cost: 3.6, Spec: "shared", Reserved: true})
		}
		wantRefused(t, ns, jobs, play36)
	})
	t.Run("preempt ledger keeps a reserved job's host share beside a running helper", func(t *testing.T) {
		// preemptHelpers counts every running job, including the helper the
		// reserved job's promotion will cancel, so no pair fits; the
		// reserved job still reserves its host share instead of vanishing
		// from the preemption ledger.
		helper := capJob{ID: 2, Worker: "b", Cost: 1.4, Spec: "other", Helper: true, Share: true}
		jobs := []capJob{helper, reserved}
		l := newLedger(nodes, jobs, func(capJob) bool { return true })
		l.placeQueued(jobs, func(capJob) bool { return true })
		if l.free["a"] < 0.72 || l.free["a"] > 0.74 {
			t.Errorf("free on host a = %g, want 0.73 reserved for the shared job", l.free["a"])
		}
		if l.free["b"] < 2.15 || l.free["b"] > 2.17 {
			t.Errorf("free on partner b = %g, want 2.16 after the running helper", l.free["b"])
		}
	})
}

func TestHDRHEVC4KAdmissionByWorkerPairCapacity(t *testing.T) {
	spec := playback.Spec{
		SourceCodec:  "hevc",
		SourceHeight: 2160,
		AudioBitrate: 192_000,
	}.FramedHDR(1920, 1080, 120, "hevc", "hevc", playback.PQ)
	job, err := capOf(spec)
	if err != nil {
		t.Fatalf("capOf: %v", err)
	}
	if job.Cost != 7.2 {
		t.Fatalf("4K HDR->1080p HDR10 HEVC cost = %g, want 7.2", job.Cost)
	}
	node := func(id string, cores float64) capNode {
		return capNode{ID: id, Cores: cores, Start: cores, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB}
	}

	t.Run("3.0 and 3.5 core pair refuses up front", func(t *testing.T) {
		nodes := []capNode{node("a", 3.0), node("b", 3.5)}
		got := judge(nodes, nil, job)
		if got.Reason != playback.NoWorkerHoldsIt {
			t.Fatalf("judge(3.0+3.5) = %+v, want %s", got, playback.NoWorkerHoldsIt)
		}
	})

	t.Run("5.0 and 5.0 core pair admits shared", func(t *testing.T) {
		nodes := []capNode{node("a", 5.0), node("b", 5.0)}
		got := judge(nodes, nil, job)
		if got.Reason != "" || got.How != AdmittedShared {
			t.Fatalf("judge(5.0+5.0) = %+v, want shared admission", got)
		}
	})

	t.Run("single 8.0 core worker admits alone", func(t *testing.T) {
		nodes := []capNode{node("a", 8.0)}
		got := judge(nodes, nil, job)
		if got.Reason != "" || got.How != AdmittedOnOneWorker {
			t.Fatalf("judge(8.0) = %+v, want one_worker admission", got)
		}
	})
}
