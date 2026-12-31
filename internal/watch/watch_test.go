package watch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestClassifyFSMagic(t *testing.T) {
	watchable := []struct {
		magic  uint64
		fsType string
	}{
		{0xef53, "ext4"},
		{0x58465342, "xfs"},
		{0x9123683e, "btrfs"},
		{0x2fc12fc1, "zfs"},
		{0x1021994, "tmpfs"},
		{0x794c7630, "overlayfs"},
		{0xf2f52010, "f2fs"},
		{0xca451a4e, "bcachefs"},
	}
	for _, tc := range watchable {
		got := ClassifyFSMagic(tc.magic)
		if !got.Watchable || got.FSType != tc.fsType {
			t.Errorf("ClassifyFSMagic(0x%x) = %+v, want watchable %s", tc.magic, got, tc.fsType)
		}
	}

	nonWatchable := []struct {
		magic  uint64
		fsType string
	}{
		{0x6969, "nfs"},
		{0xff534d42, "cifs"},
		{0xfe534d42, "smb2"},
		{0x1021997, "9p"},
		{0xc36400, "ceph"},
		{0x65735546, "fuse"},
		{0xdeadbeef, "unknown"},
	}
	for _, tc := range nonWatchable {
		got := ClassifyFSMagic(tc.magic)
		if got.Watchable || got.FSType != tc.fsType || got.Reason == "" {
			t.Errorf("ClassifyFSMagic(0x%x) = %+v, want non-watchable %s with reason", tc.magic, got, tc.fsType)
		}
	}
}

func TestIgnoreNameAndPath(t *testing.T) {
	ignored := []string{
		"",
		".hidden.mkv",
		".put-abc123",
		".DS_Store",
		"film.mkv.part",
		"film.mkv.partial~",
		"film.mkv.tmp",
		"film.mkv.!qB",
		"film.mkv.crdownload",
		"#recycle",
		"@eaDir",
		"$Recycle.Bin",
	}
	for _, name := range ignored {
		if !IgnoreName(name) {
			t.Errorf("IgnoreName(%q) = false, want true", name)
		}
	}
	kept := []string{
		"Harbor Glass (2024).mkv",
		"Harbor Glass (2024).en.srt",
		"poster.jpg",
		"fanart.png",
		"partial-recall.mkv",
		"Recycle",
	}
	for _, name := range kept {
		if IgnoreName(name) {
			t.Errorf("IgnoreName(%q) = true, want false", name)
		}
	}
	if !IgnorePath("Shows/.staging/Season 01") {
		t.Error("IgnorePath should ignore dot-directories")
	}
	if IgnorePath("Shows/Harbor Glass (2024)/Season 01") {
		t.Error("IgnorePath should allow normal directories")
	}
}

func TestBatcherCoalescing(t *testing.T) {
	var overflows atomic.Int64
	b := newBatcher("films", func() { overflows.Add(1) })

	// Create followed by close-write in same window settles with NeedsStability=false.
	b.addFileCreate("Show/S01", "ep01.mkv")
	b.addFileReady("Show/S01", "ep01.mkv")
	got := b.drain()
	if len(got) != 1 || got[0].Folder != "Show/S01" || got[0].NeedsStability {
		t.Fatalf("create+close-write = %+v, want 1 hint NeedsStability=false", got)
	}

	// Create-only (hard link or still-copying) keeps NeedsStability=true.
	b.addFileCreate("Show/S02", "ep01.mkv")
	got = b.drain()
	if len(got) != 1 || got[0].Folder != "Show/S02" || !got[0].NeedsStability {
		t.Fatalf("create-only = %+v, want 1 hint NeedsStability=true", got)
	}

	// Atomic rename (MOVED_TO) uses NeedsStability=false.
	b.addFileReady("Films/Cobalt Lantern (2024)", "Cobalt Lantern (2024).mkv")
	got = b.drain()
	if len(got) != 1 || got[0].NeedsStability {
		t.Fatalf("moved-to = %+v, want 1 hint NeedsStability=false", got)
	}

	// Mixed batch keeps NeedsStability=true so the unclosed file is checked safely.
	b.addFileCreate("Show/S03", "ep01.mkv")
	b.addFileReady("Show/S03", "ep02.mkv")
	got = b.drain()
	if len(got) != 1 || !got[0].NeedsStability {
		t.Fatalf("mixed = %+v, want 1 hint NeedsStability=true", got)
	}

	// 20 episodes + sidecars + artwork in one folder coalesce to 1 hint.
	for i := range 20 {
		name := string(rune('a'+i)) + ".mkv"
		b.addFileReady("Show/Bulk", name)
		b.addFileReady("Show/Bulk", name+".srt")
	}
	b.addFileReady("Show/Bulk", "poster.jpg")
	got = b.drain()
	if len(got) != 1 || got[0].Folder != "Show/Bulk" || got[0].NeedsStability {
		t.Fatalf("bulk = %+v, want 1 coalesced hint NeedsStability=false", got)
	}

	// Restore preserves hints after a transient emit failure.
	b.restore(got)
	restored := b.drain()
	if len(restored) != len(got) || restored[0].Location != got[0].Location || restored[0].Folder != got[0].Folder || restored[0].NeedsStability != got[0].NeedsStability {
		t.Fatalf("restore = %+v, want %+v", restored, got)
	}

	// Overflow cap drops runaway backlog and fires callback.
	for i := range maxBatchFolders + 1 {
		b.addDir("dir/"+strings.Repeat("x", 1)+string(rune(i%26+'a'))+"/"+itoa(i), false)
	}
	if overflows.Load() != 1 {
		t.Fatalf("overflows = %d, want 1", overflows.Load())
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

type fakeWatcher struct {
	run func(ctx context.Context, emit func(context.Context, []Hint) error, hooks Hooks) error
}

func (f fakeWatcher) Run(ctx context.Context, emit func(context.Context, []Hint) error, hooks Hooks) error {
	return f.run(ctx, emit, hooks)
}

func gatherMetricValue(t *testing.T, collector prometheus.Collector, name string, labels map[string]string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(collector)
	fams, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, fam := range fams {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			if matchLabels(m.GetLabel(), labels) {
				if m.GetGauge() != nil {
					return m.GetGauge().GetValue()
				}
				if m.GetCounter() != nil {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return -1
}

func matchLabels(got []*dto.LabelPair, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, lp := range got {
		if v, ok := want[lp.GetName()]; !ok || v != lp.GetValue() {
			return false
		}
	}
	return true
}

func waitUntil(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-ticker.C:
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting: %s", msg)
			}
		}
	}
}

func TestManagerModesAndAutoFallback(t *testing.T) {
	var started atomic.Int32
	m := &Manager{
		Locations: []Location{
			{Name: "offloc", Kind: "disk", Path: "/off", Watch: ModeOff},
			{Name: "s3loc", Kind: "s3"},
			{Name: "nfsloc", Kind: "disk", Path: "/nfs", Watch: ModeAuto},
			{Name: "optin", Kind: "disk", Path: "/mergerfs", Watch: ModeOn},
		},
		ScheduledScans: true,
		ProbeFS: func(path string) Capability {
			if path == "/nfs" {
				return Capability{Watchable: false, FSType: "nfs", Reason: "nfs mount detected via statfs"}
			}
			return Capability{Watchable: false, FSType: "fuse", Reason: "fuse mount detected via statfs"}
		},
		NewWatcher: func(loc Location, autoMode bool) Watcher {
			if loc.Name != "optin" {
				t.Errorf("unexpected watcher started for %s", loc.Name)
			}
			started.Add(1)
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthHealthy, "", 3)
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()

	waitUntil(t, func() bool { return started.Load() == 1 }, "optin watcher starts")
	statuses := m.Statuses()
	byName := map[string]Status{}
	for _, s := range statuses {
		byName[s.Location] = s
	}
	if byName["offloc"].Health != HealthDisabled || byName["offloc"].EffectiveMode != EffectiveScheduledOnly {
		t.Errorf("offloc status = %+v", byName["offloc"])
	}
	if byName["s3loc"].Health != HealthUnsupported || byName["s3loc"].EffectiveMode != EffectiveScheduledOnly {
		t.Errorf("s3loc status = %+v", byName["s3loc"])
	}
	if byName["nfsloc"].Health != HealthUnsupported || !strings.Contains(byName["nfsloc"].Reason, "nfs") {
		t.Errorf("nfsloc status = %+v", byName["nfsloc"])
	}
	if byName["optin"].Health != HealthHealthy || byName["optin"].EffectiveMode != EffectiveInotify || byName["optin"].WatchCount != 3 {
		t.Errorf("optin status = %+v", byName["optin"])
	}

	cancel()
	<-done
}

func TestManagerOverflowAndWatchLimitRetry(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		name := "scheduled_on"
		if !scheduled {
			name = "scheduled_off"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			var attempts atomic.Int32
			ready := make(chan struct{}, 2)

			m := &Manager{
				Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
				ScheduledScans: scheduled,
				RetryInterval:  20 * time.Millisecond,
				ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
				OnReconcile: func(_ context.Context, loc, reason string) error {
					mu.Lock()
					events = append(events, "reconcile:"+reason)
					mu.Unlock()
					return nil
				},
				NewWatcher: func(Location, bool) Watcher {
					n := attempts.Add(1)
					return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
						switch n {
						case 1:
							hooks.OnStatus(HealthHealthy, "", 4)
							hooks.OnOverflow()
							return ErrOverflow
						case 2:
							mu.Lock()
							events = append(events, "walk:overflow-rebuild")
							mu.Unlock()
							hooks.OnStatus(HealthHealthy, "", 4)
							return ErrWatchLimit
						default:
							mu.Lock()
							events = append(events, "walk:restart")
							mu.Unlock()
							hooks.OnStatus(HealthHealthy, "", 4)
							ready <- struct{}{}
							<-ctx.Done()
							return ctx.Err()
						}
					}}
				},
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				m.Run(ctx)
			}()

			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("watcher did not rebuild and recover after ErrOverflow and ErrWatchLimit")
			}

			waitUntil(t, func() bool {
				return gatherMetricValue(t, m, "jellyscale_watch_overflows_total", map[string]string{"location": "films"}) == 1 &&
					gatherMetricValue(t, m, "jellyscale_watch_retries_total", map[string]string{"location": "films"}) == 2
			}, "overflow and retry metrics recorded")

			mu.Lock()
			gotEvents := slices.Clone(events)
			mu.Unlock()
			if scheduled {
				// OnReconcile for overflow and restart must fire AFTER the
				// rebuilt watch tree reports healthy.
				idxOverflowWalk := slices.Index(gotEvents, "walk:overflow-rebuild")
				idxOverflowRec := slices.Index(gotEvents, "reconcile:inotify queue overflow")
				if idxOverflowWalk < 0 || idxOverflowRec < 0 || idxOverflowRec < idxOverflowWalk {
					t.Errorf("scheduled=true: overflow reconcile must follow rebuild walk, got %v", gotEvents)
				}
				idxRestartWalk := slices.Index(gotEvents, "walk:restart")
				idxRestartRec := slices.Index(gotEvents, "reconcile:watcher restarted after failure")
				if idxRestartWalk < 0 || idxRestartRec < 0 || idxRestartRec < idxRestartWalk {
					t.Errorf("scheduled=true: restart reconcile must follow restart walk, got %v", gotEvents)
				}
			} else {
				for _, ev := range gotEvents {
					if strings.HasPrefix(ev, "reconcile:") {
						t.Errorf("scheduled=false: unexpected reconcile event in %v", gotEvents)
					}
				}
			}

			cancel()
			<-done
		})
	}
}

func TestManagerMissingRootIsRetryableDegraded(t *testing.T) {
	var probes atomic.Int32
	started := make(chan struct{}, 1)
	m := &Manager{
		Locations:     []Location{{Name: "films", Kind: "disk", Path: "/missing", Watch: ModeAuto}},
		RetryInterval: 20 * time.Millisecond,
		ProbeFS: func(string) Capability {
			if probes.Add(1) == 1 {
				return Capability{Watchable: false, Retryable: true, FSType: "unknown", Reason: "statfs failed: no such file or directory"}
			}
			return Capability{Watchable: true, FSType: "ext4"}
		},
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthHealthy, "", 1)
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not retry missing root and start watching once present")
	}
	if probes.Load() < 2 {
		t.Fatalf("probes = %d, want >= 2", probes.Load())
	}
	cancel()
	<-done
}

func TestManagerStopCancelsWatcher(t *testing.T) {
	watcherStopped := make(chan struct{})
	m := &Manager{
		Locations: []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
		ProbeFS:   func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthHealthy, "", 1)
				<-ctx.Done()
				close(watcherStopped)
				return ctx.Err()
			}}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	waitUntil(t, func() bool {
		return gatherMetricValue(t, m, "jellyscale_watch_state", map[string]string{"location": "films", "state": HealthHealthy}) == 1
	}, "healthy state reported")
	cancel()
	select {
	case <-watcherStopped:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher was not stopped on cancel")
	}
	<-done
}

func TestManagerOpenFilesPreservedAcrossSiblingClose(t *testing.T) {
	b := newBatcher("films", nil)
	b.addOpenFile("Show/S01", "ep01.mkv")
	b.addFileReady("Show/S01", "ep01.en.srt")
	got := b.drain()
	if len(got) != 1 || got[0].NeedsStability || !slices.Equal(got[0].OpenFiles, []string{"ep01.mkv"}) {
		t.Fatalf("sibling close drain = %+v, want OpenFiles=[ep01.mkv] NeedsStability=false", got)
	}
	// Closing the open file clears OpenFiles to a non-nil empty slice.
	b.addFileReady("Show/S01", "ep01.mkv")
	got = b.drain()
	if len(got) != 1 || got[0].OpenFiles == nil || len(got[0].OpenFiles) != 0 {
		t.Fatalf("file close drain = %+v, want non-nil empty OpenFiles", got)
	}
	// Removing a subtree clears tracked open files under it.
	b.addOpenFile("Show/S02", "ep02.mkv")
	b.removeOpenSubtree("Show")
	b.addFileReady("Show/S02", "other.en.srt")
	got = b.drain()
	if len(got) != 1 || len(got[0].OpenFiles) != 0 {
		t.Fatalf("after removeOpenSubtree drain = %+v, want empty OpenFiles", got)
	}
}

func TestManagerMountChangedRebuildsPromptlyWithoutRetryInterval(t *testing.T) {
	var attempts atomic.Int32
	rebuilt := make(chan struct{}, 1)
	reconciled := make(chan string, 2)
	m := &Manager{
		Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
		ScheduledScans: true,
		// Huge RetryInterval proves ErrMountChanged rebuilds immediately.
		RetryInterval: 10 * time.Minute,
		ProbeFS:       func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		OnReconcile: func(_ context.Context, _, reason string) error {
			reconciled <- reason
			return nil
		},
		NewWatcher: func(Location, bool) Watcher {
			n := attempts.Add(1)
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthHealthy, "", 2)
				if n == 1 {
					return ErrMountChanged
				}
				rebuilt <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	select {
	case <-rebuilt:
	case <-time.After(5 * time.Second):
		t.Fatal("ErrMountChanged waited for RetryInterval instead of rebuilding immediately")
	}
	waitUntil(t, func() bool {
		return gatherMetricValue(t, m, "jellyscale_watch_retries_total", map[string]string{"location": "films"}) == 1
	}, "retry metric incremented on mount change")
	cancel()
	<-done
}

func TestErrorSentinelCheck(t *testing.T) {
	if !errors.Is(ErrWatchLimit, ErrWatchLimit) {
		t.Fatal("ErrWatchLimit sentinel check failed")
	}
}

func TestManagerDiscoveryModeMetricAndPrivacy(t *testing.T) {
	m := &Manager{
		Locations: []Location{
			{Name: "local", Kind: "disk", Path: "/srv/secret/Cobalt Lantern (2024)/film.mkv", Watch: ModeAuto},
			{Name: "archive", Kind: "disk", Path: "/srv/nfs/Harbor Glass (2023)", Watch: ModeAuto},
			{Name: "manual", Kind: "disk", Path: "/srv/manual", Watch: ModeOff},
		},
		ScheduledScans: false,
		ProbeFS: func(p string) Capability {
			if strings.Contains(p, "nfs") {
				return Capability{Watchable: false, FSType: "nfs", Reason: "nfs mount detected via statfs"}
			}
			return Capability{Watchable: true, FSType: "ext4"}
		},
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthPartial, "unreadable subdirectory skipped: /srv/secret/Cobalt Lantern (2024)", 5)
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()

	waitUntil(t, func() bool {
		return gatherMetricValue(t, m, "jellyscale_watch_discovery_mode", map[string]string{"location": "local", "mode": EffectiveInotify}) == 1 &&
			gatherMetricValue(t, m, "jellyscale_watch_discovery_mode", map[string]string{"location": "archive", "mode": EffectiveNone}) == 1 &&
			gatherMetricValue(t, m, "jellyscale_watch_discovery_mode", map[string]string{"location": "manual", "mode": EffectiveNone}) == 1
	}, "discovery mode metrics emitted")

	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(m)
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("pedantic gather failed: %v", err)
	}
	forbidden := []string{"Cobalt", "Lantern", "Harbor", "Glass", "/srv/", ".mkv"}
	for _, fam := range fams {
		for _, metric := range fam.GetMetric() {
			for _, lp := range metric.GetLabel() {
				for _, bad := range forbidden {
					if strings.Contains(lp.GetValue(), bad) {
						t.Fatalf("metric %s label %s=%q leaked %q", fam.GetName(), lp.GetName(), lp.GetValue(), bad)
					}
				}
			}
		}
	}

	cancel()
	<-done
}

func TestManagerMissedEventsOnlyWhenScheduledOffAndRealLoss(t *testing.T) {
	t.Run("scheduled_off_records_overflow_and_degraded_not_initial_start", func(t *testing.T) {
		var mu sync.Mutex
		var missed []string
		var attempts atomic.Int32
		ready := make(chan struct{}, 2)

		m := &Manager{
			Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
			ScheduledScans: false,
			RetryInterval:  20 * time.Millisecond,
			ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
			OnMissedEvents: func(_ context.Context, loc, reason string) error {
				mu.Lock()
				missed = append(missed, loc+":"+reason)
				mu.Unlock()
				return nil
			},
			NewWatcher: func(Location, bool) Watcher {
				n := attempts.Add(1)
				return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
					switch n {
					case 1:
						hooks.OnStatus(HealthHealthy, "", 2)
						return ErrOverflow
					case 2:
						hooks.OnStatus(HealthHealthy, "", 2)
						return ErrWatchLimit
					default:
						hooks.OnStatus(HealthHealthy, "", 2)
						ready <- struct{}{}
						<-ctx.Done()
						return ctx.Err()
					}
				}}
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Run(ctx)
		}()

		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not recover")
		}
		waitUntil(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(missed) >= 3
		}, "missed events recorded for overflow, ENOSPC, and restart")

		mu.Lock()
		got := slices.Clone(missed)
		mu.Unlock()
		if slices.Contains(got, "films:leadership acquired") {
			t.Fatalf("clean initial start falsely recorded missed events: %v", got)
		}
		if !slices.Contains(got, "films:inotify queue overflow") {
			t.Fatalf("overflow missed event not recorded: %v", got)
		}
		if !slices.Contains(got, "films:inotify watch limit exhausted (ENOSPC)") {
			t.Fatalf("ENOSPC missed event not recorded: %v", got)
		}
		if !slices.Contains(got, "films:watcher restarted after failure") {
			t.Fatalf("restart missed event not recorded: %v", got)
		}
		statuses := m.Statuses()
		if len(statuses) != 1 || !statuses[0].MissedEvents {
			t.Fatalf("status MissedEvents = false, want true: %+v", statuses)
		}
		cancel()
		<-done
	})

	t.Run("scheduled_off_probe_failure_records_missed_events", func(t *testing.T) {
		var mu sync.Mutex
		var missed []string
		var probes atomic.Int32
		started := make(chan struct{}, 1)

		m := &Manager{
			Locations:      []Location{{Name: "films", Kind: "disk", Path: "/missing", Watch: ModeAuto}},
			ScheduledScans: false,
			RetryInterval:  20 * time.Millisecond,
			ProbeFS: func(string) Capability {
				if probes.Add(1) == 1 {
					return Capability{Watchable: false, Retryable: true, FSType: "unknown", Reason: "statfs failed: no such file or directory"}
				}
				return Capability{Watchable: true, FSType: "ext4"}
			},
			OnMissedEvents: func(_ context.Context, loc, reason string) error {
				mu.Lock()
				missed = append(missed, loc+":"+reason)
				mu.Unlock()
				return nil
			},
			NewWatcher: func(Location, bool) Watcher {
				return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
					hooks.OnStatus(HealthHealthy, "", 1)
					started <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				}}
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Run(ctx)
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not start after retry")
		}
		mu.Lock()
		got := slices.Clone(missed)
		mu.Unlock()
		if len(got) == 0 || !strings.Contains(got[0], "statfs failed") {
			t.Fatalf("expected probe failure missed event, got %v", got)
		}
		cancel()
		<-done
	})

	t.Run("scheduled_on_does_not_record_missed_events", func(t *testing.T) {
		var calls atomic.Int32
		var attempts atomic.Int32
		ready := make(chan struct{}, 1)

		m := &Manager{
			Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
			ScheduledScans: true,
			RetryInterval:  20 * time.Millisecond,
			ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
			OnMissedEvents: func(context.Context, string, string) error {
				calls.Add(1)
				return nil
			},
			NewWatcher: func(Location, bool) Watcher {
				n := attempts.Add(1)
				return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
					hooks.OnStatus(HealthHealthy, "", 2)
					if n == 1 {
						return ErrOverflow
					}
					ready <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				}}
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Run(ctx)
		}()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not recover")
		}
		cancel()
		<-done
		if calls.Load() != 0 {
			t.Fatalf("OnMissedEvents called %d times with scheduled scans on, want 0", calls.Load())
		}
	})
}

func TestManagerOnStatusMarksActiveLocationStandbyOnStop(t *testing.T) {
	var mu sync.Mutex
	history := map[string][]Status{}
	m := &Manager{
		Owner: "worker-1",
		Locations: []Location{
			{Name: "local", Kind: "disk", Path: "/local", Watch: ModeAuto},
			{Name: "remote", Kind: "s3"},
		},
		ScheduledScans: true,
		ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		OnStatus: func(_ context.Context, s Status) error {
			mu.Lock()
			history[s.Location] = append(history[s.Location], s)
			mu.Unlock()
			return nil
		},
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthHealthy, "", 3)
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		local := history["local"]
		return len(local) > 0 && local[len(local)-1].Health == HealthHealthy &&
			len(history["remote"]) > 0 && history["remote"][len(history["remote"])-1].Health == HealthUnsupported
	}, "initial healthy and unsupported statuses persisted")

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	local := history["local"]
	if last := local[len(local)-1]; last.Health != HealthStandby || last.Reason != "worker stopped" {
		t.Fatalf("local final status = %+v, want standby (worker stopped)", last)
	}
	if local[0].Owner != "worker-1" {
		t.Fatalf("status Owner = %q, want worker-1", local[0].Owner)
	}
	remote := history["remote"]
	if last := remote[len(remote)-1]; last.Health != HealthUnsupported {
		t.Fatalf("remote final status = %+v, want unsupported", last)
	}
}

func TestManagerPartialWithScheduledOffRecordsMissedEvents(t *testing.T) {
	var mu sync.Mutex
	var missed []string
	triggerRuntime := make(chan struct{}, 1)
	m := &Manager{
		Owner:          "worker-1",
		Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
		ScheduledScans: false,
		ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		OnMissedEvents: func(_ context.Context, loc, reason string) error {
			mu.Lock()
			missed = append(missed, loc+":"+reason)
			mu.Unlock()
			return nil
		},
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(ctx context.Context, _ func(context.Context, []Hint) error, hooks Hooks) error {
				hooks.OnStatus(HealthPartial, "unreadable subdirectory skipped", 2)
				select {
				case <-triggerRuntime:
					hooks.OnStatus(HealthHealthy, "", 3)
					hooks.OnStatus(HealthPartial, "nested non-watchable mount skipped", 3)
				case <-ctx.Done():
					return ctx.Err()
				}
				<-ctx.Done()
				return ctx.Err()
			}}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()

	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(missed) == 1 && strings.Contains(missed[0], "unreadable subdirectory skipped")
	}, "initial partial recorded missed events")

	triggerRuntime <- struct{}{}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(missed) == 2 && strings.Contains(missed[1], "nested non-watchable mount skipped")
	}, "runtime partial recorded missed events")
	if !m.Statuses()[0].MissedEvents {
		t.Fatalf("status MissedEvents = false, want true: %+v", m.Statuses())
	}
	cancel()
	<-done
}

func TestManagerDegradedTransitionsToStandbyOnCleanStop(t *testing.T) {
	var mu sync.Mutex
	var history []Status
	degraded := make(chan struct{}, 1)
	m := &Manager{
		Owner:          "worker-1",
		Locations:      []Location{{Name: "films", Kind: "disk", Path: "/films", Watch: ModeAuto}},
		ScheduledScans: true,
		RetryInterval:  time.Minute,
		ProbeFS:        func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		OnStatus: func(_ context.Context, s Status) error {
			mu.Lock()
			history = append(history, s)
			if s.Health == HealthDegraded {
				select {
				case degraded <- struct{}{}:
				default:
				}
			}
			mu.Unlock()
			return nil
		},
		NewWatcher: func(Location, bool) Watcher {
			return fakeWatcher{run: func(context.Context, func(context.Context, []Hint) error, Hooks) error {
				return ErrWatchLimit
			}}
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	select {
	case <-degraded:
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not persist degraded status")
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if last := history[len(history)-1]; last.Health != HealthStandby || last.Reason != "worker stopped" {
		t.Fatalf("degraded final status on clean stop = %+v, want standby (worker stopped)", last)
	}
}
