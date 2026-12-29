//go:build integration

package watch_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/watch"
)

type leaderStubWatcher struct {
	ready chan struct{}
}

func (w *leaderStubWatcher) Run(ctx context.Context, _ func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
	hooks.OnStatus(watch.HealthHealthy, "", 4)
	select {
	case w.ready <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestTwoManagersMixedProbeLeaderProtectsPersistedStatus(t *testing.T) {
	ctx := context.Background()
	d := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: d.Name, User: d.User, Password: d.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	save := func(sctx context.Context, s watch.Status) error {
		return collection.SaveWatchStatus(sctx, pool, s.Owner, collection.WatchStatus{
			Location:       s.Location,
			ConfiguredMode: s.Configured,
			EffectiveMode:  s.EffectiveMode,
			Health:         s.Health,
			Reason:         s.Reason,
			WatchCount:     s.WatchCount,
			IsLeader:       s.IsLeader,
		})
	}

	locksA := db.NewSessionLocks(pool)
	defer locksA.Close()
	ready := make(chan struct{}, 1)
	mA := &watch.Manager{
		Owner:          "worker-a",
		Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: t.TempDir(), Watch: watch.ModeAuto}},
		Locks:          locksA,
		ScheduledScans: true,
		LockPoll:       50 * time.Millisecond,
		ProbeFS:        func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		OnStatus:       save,
		NewWatcher:     func(watch.Location, bool) watch.Watcher { return &leaderStubWatcher{ready: ready} },
	}

	ctxA, cancelA := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); mA.Run(ctxA) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not become ready")
	}
	waitForCondition(t, 5*time.Second, "leader healthy status persisted", func() bool {
		rows, err := collection.ListWatchStatus(ctx, pool)
		return err == nil && len(rows) == 1 && rows[0].Health == watch.HealthHealthy && rows[0].IsLeader
	})

	// Worker B probes degraded (retryable) on another node; it must NOT
	// overwrite Worker A's active leader row.
	locksB := db.NewSessionLocks(pool)
	defer locksB.Close()
	bDegraded := make(chan struct{}, 1)
	mB := &watch.Manager{
		Owner:          "worker-b",
		Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: "/missing", Watch: watch.ModeAuto}},
		Locks:          locksB,
		ScheduledScans: true,
		RetryInterval:  time.Minute,
		ProbeFS: func(string) watch.Capability {
			select {
			case bDegraded <- struct{}{}:
			default:
			}
			return watch.Capability{Watchable: false, Retryable: true, FSType: "unknown", Reason: "statfs failed"}
		},
		OnStatus: save,
	}
	ctxB, cancelB := context.WithCancel(ctx)
	wg.Add(1)
	go func() { defer wg.Done(); mB.Run(ctxB) }()
	select {
	case <-bDegraded:
	case <-time.After(5 * time.Second):
		t.Fatal("worker B did not probe")
	}

	// Worker C sees unsupported (nfs) on another node; it must NOT overwrite
	// Worker A's active leader row either.
	cUnsupported := make(chan struct{}, 1)
	mC := &watch.Manager{
		Owner:          "worker-c",
		Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: "/nfs", Watch: watch.ModeAuto}},
		ScheduledScans: true,
		ProbeFS: func(string) watch.Capability {
			select {
			case cUnsupported <- struct{}{}:
			default:
			}
			return watch.Capability{Watchable: false, FSType: "nfs", Reason: "nfs mount detected via statfs"}
		},
		OnStatus: save,
	}
	ctxC, cancelC := context.WithCancel(ctx)
	wg.Add(1)
	go func() { defer wg.Done(); mC.Run(ctxC) }()
	select {
	case <-cUnsupported:
	case <-time.After(5 * time.Second):
		t.Fatal("worker C did not probe")
	}

	// Wait for B and C to flush their non-leader statuses, then verify A's row survived.
	waitForCondition(t, 5*time.Second, "worker B and C recorded local non-leader statuses", func() bool {
		sb, sc := mB.Statuses(), mC.Statuses()
		return len(sb) == 1 && sb[0].Health == watch.HealthDegraded &&
			len(sc) == 1 && sc[0].Health == watch.HealthUnsupported
	})
	rows, err := collection.ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != watch.HealthHealthy || !rows[0].IsLeader || rows[0].WatchCount != 4 {
		t.Fatalf("non-leader workers overwrote leader status: %+v", rows)
	}

	// Direct SaveWatchStatus from a disabled non-leader must also be rejected.
	if err := collection.SaveWatchStatus(ctx, pool, "worker-d", collection.WatchStatus{
		Location:       "films",
		ConfiguredMode: "off",
		EffectiveMode:  "scheduled-only",
		Health:         watch.HealthDisabled,
		Reason:         "disabled by configuration",
		IsLeader:       false,
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = collection.ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Health != watch.HealthHealthy || !rows[0].IsLeader {
		t.Fatalf("disabled non-leader overwrote leader status: %+v", rows)
	}

	cancelC()
	cancelB()
	cancelA()
	wg.Wait()
}
