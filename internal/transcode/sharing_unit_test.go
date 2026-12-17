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

// A queued shared job reserves its pair shares only when some worker could
// claim it. When the jobs running leave no partner able to take its helper
// share, no worker could claim it, so it reserves nothing and a play that
// fits the free room on one worker is admitted. A claimable queued shared
// job, reserved or not, still reserves its pair and refuses a play that
// cannot fit alongside it.
func TestJudgeQueuedSharedJobReservesOnlyWhenClaimable(t *testing.T) {
	const budget = 1 << 40
	nodes := []capNode{
		{ID: "a", Cores: 3.07, Start: 3.07, Memory: budget, Scratch: budget},
		{ID: "b", Cores: 3.07, Start: 3.07, Memory: budget, Scratch: budget},
	}
	play := capJob{Cost: 2.0, Spec: "play"}
	shared := capJob{ID: 1, Cost: 3.6, Spec: "shared"}

	refused := func(name string, jobs []capJob) {
		t.Helper()
		if !claimableBySomeWorker(nodes, jobs, shared) {
			t.Fatalf("%s: queued shared job is claimable, want the claimable case", name)
		}
		if got := judge(nodes, jobs, play); got.Reason != playback.NoWorkerWithFreeCores {
			t.Errorf("%s: play beside claimable queued shared job = %+v, want %s", name, got, playback.NoWorkerWithFreeCores)
		}
	}
	admitted := func(name string, jobs []capJob) {
		t.Helper()
		if claimableBySomeWorker(nodes, jobs, shared) {
			t.Fatalf("%s: queued shared job is claimable, want the unclaimable case", name)
		}
		if got := judge(nodes, jobs, play); got.Reason != "" || got.How != AdmittedOnOneWorker {
			t.Errorf("%s: play beside unclaimable queued shared job = %+v, want admitted on one worker", name, got)
		}
	}

	t.Run("claimable queued shared job still reserves its pair", func(t *testing.T) {
		refused(t.Name(), []capJob{shared})
	})
	t.Run("claimable reserved shared job still reserves its pair", func(t *testing.T) {
		reserved := shared
		reserved.Reserved = true
		refused(t.Name(), []capJob{reserved})
	})
	t.Run("partner blocked by a running helper", func(t *testing.T) {
		// The helper runs shared (readCapacity marks it Share), leaving b
		// 3.07-0.91 free: no partner for the queued job's helper share.
		helper := capJob{ID: 2, Worker: "b", Cost: 1.4, Spec: "other", Helper: true, Share: true}
		admitted(t.Name(), []capJob{helper, shared})
	})
	t.Run("partner blocked by a running viewer job", func(t *testing.T) {
		viewer := capJob{ID: 2, Worker: "b", Cost: 1.6, Spec: "other"}
		admitted(t.Name(), []capJob{viewer, shared})
	})
}
