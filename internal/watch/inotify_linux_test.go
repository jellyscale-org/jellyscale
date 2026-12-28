//go:build linux

package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type faultInotifySys struct {
	mu      sync.Mutex
	failAt  int
	added   int
	watched map[int]string
	removed []int
	closed  bool
}

func (f *faultInotifySys) init() (int, error) {
	f.watched = make(map[int]string)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return 0, err
	}
	return fd, nil
}

func (f *faultInotifySys) addWatch(_ int, path string, _ uint32) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added++
	if f.added == f.failAt {
		return 0, syscall.ENOSPC
	}
	wd := f.added
	f.watched[wd] = path
	return wd, nil
}

func (f *faultInotifySys) rmWatch(_ int, wd int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, wd)
	delete(f.watched, wd)
	return nil
}

func (f *faultInotifySys) close(fd int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return unix.Close(fd)
}

func TestInotifyENOSPCTearsDownAllPartialWatches(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "b", "c", "d"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sys := &faultInotifySys{failAt: 4}
	w := &InotifyWatcher{
		Location: "films",
		Root:     root,
		AutoMode: true,
		ProbeFS:  func(string) Capability { return Capability{Watchable: true, FSType: "ext4"} },
		sys:      sys,
	}
	err := w.Run(context.Background(), func(context.Context, []Hint) error { return nil }, Hooks{})
	if !errors.Is(err, ErrWatchLimit) {
		t.Fatalf("Run() error = %v, want ErrWatchLimit", err)
	}
	sys.mu.Lock()
	defer sys.mu.Unlock()
	if len(sys.watched) != 0 {
		t.Fatalf("left %d partial watches after ENOSPC: %v", len(sys.watched), sys.watched)
	}
	if len(sys.removed) != 3 {
		t.Fatalf("removed %d watches, want all 3 previously added watches", len(sys.removed))
	}
	if !sys.closed {
		t.Fatal("inotify fd was not closed after ENOSPC")
	}
}

func TestInotifyOverflowTearsDownAndReturnsErrOverflow(t *testing.T) {
	var count atomic.Int64
	sys := &faultInotifySys{watched: map[int]string{1: "/root"}}
	state := &inotifyState{
		sys:     sys,
		fd:      99,
		wdToRel: map[int32]string{1: ""},
		relToWD: map[string]int32{"": 1},
		dirDevs: map[string]uint64{"": 1},
		batch:   newBatcher("films", nil),
		hooks:   Hooks{OnOverflow: func() { count.Add(1) }},
	}
	err := state.handleEvent(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW})
	if !errors.Is(err, ErrOverflow) {
		t.Fatalf("handleEvent(IN_Q_OVERFLOW) = %v, want ErrOverflow", err)
	}
	if count.Load() != 1 {
		t.Fatalf("OnOverflow count = %d, want 1", count.Load())
	}
	if len(state.wdToRel) != 0 || len(sys.removed) != 1 {
		t.Fatalf("overflow did not tear down watches: wdToRel=%v removed=%v", state.wdToRel, sys.removed)
	}
}

func TestInotifyIgnoredReportsDecrementedWatchCount(t *testing.T) {
	var lastCount atomic.Int32
	lastCount.Store(-1)
	state := &inotifyState{
		wdToRel:   map[int32]string{1: "", 2: "Show"},
		relToWD:   map[string]int32{"": 1, "Show": 2},
		dirDevs:   map[string]uint64{"": 1, "Show": 1},
		batch:     newBatcher("films", nil),
		lastCount: 2,
		hooks: Hooks{
			OnStatus: func(_, _ string, count int) {
				lastCount.Store(int32(count))
			},
		},
	}
	if err := state.handleEvent(rawEvent{wd: 2, mask: unix.IN_IGNORED}); err != nil {
		t.Fatal(err)
	}
	if got := lastCount.Load(); got != 1 {
		t.Fatalf("watch count after IN_IGNORED = %d, want 1", got)
	}
}

func TestInotifyNestedUnmountReturnsErrMountChanged(t *testing.T) {
	sys := &faultInotifySys{watched: map[int]string{1: "/root", 2: "/root/nested"}}
	var lastHealth string
	state := &inotifyState{
		sys:     sys,
		fd:      99,
		wdToRel: map[int32]string{1: "", 2: "nested"},
		relToWD: map[string]int32{"": 1, "nested": 2},
		dirDevs: map[string]uint64{"": 1, "nested": 2},
		batch:   newBatcher("films", nil),
		hooks: Hooks{
			OnStatus: func(health, _ string, _ int) {
				lastHealth = health
			},
		},
	}
	err := state.handleEvent(rawEvent{wd: 2, mask: unix.IN_UNMOUNT})
	if !errors.Is(err, ErrMountChanged) {
		t.Fatalf("handleEvent(nested IN_UNMOUNT) = %v, want ErrMountChanged", err)
	}
	if lastHealth != HealthPartial {
		t.Fatalf("health after nested unmount = %q, want %q", lastHealth, HealthPartial)
	}
	if len(state.wdToRel) != 0 {
		t.Fatalf("nested unmount did not tear down watches: %v", state.wdToRel)
	}
}

func TestInotifyStartupSymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "LinkedAtStart")); err != nil {
		t.Fatal(err)
	}
	canaryDir := filepath.Join(root, "Canary (2024)")
	if err := os.MkdirAll(canaryDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []Hint
	healthy := make(chan struct{}, 1)
	w := NewInotifyWatcher("films", root, true, 50*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(_ context.Context, hints []Hint) error {
			mu.Lock()
			got = append(got, hints...)
			mu.Unlock()
			return nil
		}, Hooks{
			OnStatus: func(health, _ string, _ int) {
				if health == HealthHealthy {
					select {
					case healthy <- struct{}{}:
					default:
					}
				}
			},
		})
	}()
	select {
	case <-healthy:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not become healthy")
	}

	if err := os.WriteFile(filepath.Join(outside, "outside.mkv"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canaryDir, "canary.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, h := range got {
			if h.Folder == "Canary (2024)" {
				return true
			}
		}
		return false
	}, "canary event processed")

	mu.Lock()
	defer mu.Unlock()
	for _, h := range got {
		if h.Folder == "LinkedAtStart" {
			t.Fatalf("watcher followed symlink present at startup: %+v", got)
		}
	}
	cancel()
	<-done
}

func TestInotifySymlinkedRootSupported(t *testing.T) {
	realRoot := t.TempDir()
	filmDir := filepath.Join(realRoot, "Film (2024)")
	if err := os.MkdirAll(filmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(t.TempDir(), "films-link")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []Hint
	healthy := make(chan struct{}, 1)
	w := NewInotifyWatcher("films", linkRoot, true, 50*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(_ context.Context, hints []Hint) error {
			mu.Lock()
			got = append(got, hints...)
			mu.Unlock()
			return nil
		}, Hooks{
			OnStatus: func(health, _ string, _ int) {
				if health == HealthHealthy {
					select {
					case healthy <- struct{}{}:
					default:
					}
				}
			},
		})
	}()
	select {
	case <-healthy:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher on symlinked root did not become healthy")
	}

	if err := os.WriteFile(filepath.Join(filmDir, "Film (2024).mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, h := range got {
			if h.Folder == "Film (2024)" {
				return true
			}
		}
		return false
	}, "file inside symlinked root discovered")
	cancel()
	<-done
}

func TestInotifyRealFilesystemEvents(t *testing.T) {
	root := t.TempDir()
	staging := t.TempDir()
	showDir := filepath.Join(root, "Show Alpha (2024)", "Season 01")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canaryDir := filepath.Join(root, "Canary (2024)")
	if err := os.MkdirAll(canaryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-create a source file for hard-link test outside watched root (fallback inside root as dot-file).
	linkSrc := filepath.Join(staging, "hardlink-source.mkv")
	if err := os.WriteFile(linkSrc, []byte("video-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkProbe := filepath.Join(root, ".link-probe")
	if err := os.Link(linkSrc, linkProbe); err != nil {
		linkSrc = filepath.Join(root, ".hardlink-source.mkv")
		if err := os.WriteFile(linkSrc, []byte("video-data"), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		_ = os.Remove(linkProbe)
	}

	var mu sync.Mutex
	var got []Hint
	healthy := make(chan struct{}, 1)
	w := NewInotifyWatcher("films", root, true, 50*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(_ context.Context, hints []Hint) error {
			mu.Lock()
			got = append(got, hints...)
			mu.Unlock()
			return nil
		}, Hooks{
			OnStatus: func(health, _ string, _ int) {
				if health == HealthHealthy {
					select {
					case healthy <- struct{}{}:
					default:
					}
				}
			},
		})
	}()
	select {
	case <-healthy:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not become healthy")
	}

	hasHint := func(folder string, checkStable bool, wantStable bool) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, h := range got {
			if h.Folder == folder && (!checkStable || h.NeedsStability == wantStable) {
				return true
			}
		}
		return false
	}
	clearHints := func() {
		mu.Lock()
		got = nil
		mu.Unlock()
	}
	flushCanary := func(name string) {
		if err := os.WriteFile(filepath.Join(canaryDir, name), []byte("c"), 0o644); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, func() bool { return hasHint("Canary (2024)", false, false) }, "canary flushed: "+name)
	}

	// 1. Dot-files, partial suffixes, and open 1-link regular files emit NO hint until closed.
	if err := os.WriteFile(filepath.Join(showDir, ".hidden.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "downloading.mkv.part"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "downloading.mkv.!qB"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	openFile, err := os.Create(filepath.Join(showDir, "open-copy.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openFile.Write([]byte("partial-bytes")); err != nil {
		_ = openFile.Close()
		t.Fatal(err)
	}
	flushCanary("c1.mkv")
	if hasHint("Show Alpha (2024)/Season 01", false, false) {
		_ = openFile.Close()
		t.Fatalf("ignored or still-open 1-link file emitted hint: %+v", got)
	}
	// Closing the 1-link file triggers IN_CLOSE_WRITE with NeedsStability=false.
	clearHints()
	if err := openFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Alpha (2024)/Season 01", true, false)
	}, "closed 1-link file emitted NeedsStability=false")

	// 2. Hard link (nlink >= 2, IN_CREATE without IN_CLOSE_WRITE) emits NeedsStability=true.
	clearHints()
	if err := os.Link(linkSrc, filepath.Join(showDir, "S01E01.mkv")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Alpha (2024)/Season 01", true, true)
	}, "hard link emitted NeedsStability=true")

	// 3. Atomic rename (IN_MOVED_TO) emits NeedsStability=false.
	clearHints()
	tmpFile := filepath.Join(staging, "S01E02.mkv")
	if err := os.WriteFile(tmpFile, []byte("episode-two"), 0o644); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(showDir, "S01E02.mkv")
	if err := os.Rename(tmpFile, targetFile); err != nil {
		tmpFile = filepath.Join(root, ".S01E02.tmp")
		if err := os.WriteFile(tmpFile, []byte("episode-two"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpFile, targetFile); err != nil {
			t.Fatal(err)
		}
	}
	waitUntil(t, func() bool {
		return hasHint("Show Alpha (2024)/Season 01", true, false)
	}, "atomic rename emitted NeedsStability=false")

	// 4. Folder rename watches and hints new path, and new episode added inside is found.
	clearHints()
	if err := os.Rename(filepath.Join(root, "Show Alpha (2024)"), filepath.Join(root, "Show Beta (2024)")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Beta (2024)/Season 01", false, false)
	}, "renamed folder hinted under new path")
	clearHints()
	renamedSeason := filepath.Join(root, "Show Beta (2024)", "Season 01")
	if err := os.WriteFile(filepath.Join(renamedSeason, "S01E03.mkv"), []byte("episode-three"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Beta (2024)/Season 01", false, false)
	}, "new episode inside renamed folder discovered")

	// 5. Staging folder renamed into watched root is watched and hinted.
	clearHints()
	staged := filepath.Join(root, ".incoming-show")
	if err := os.MkdirAll(filepath.Join(staged, "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "Season 01", "S01E01.mkv"), []byte("staged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, filepath.Join(root, "Show Staged (2025)")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Staged (2025)/Season 01", false, false)
	}, "staging folder renamed into watched root hinted")

	// 6. New subfolder created and filled immediately misses nothing.
	clearHints()
	newSeason := filepath.Join(root, "Show Beta (2024)", "Season 02")
	if err := os.Mkdir(newSeason, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newSeason, "S02E01.mkv"), []byte("season-two"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Beta (2024)/Season 02", false, false)
	}, "new subfolder filled immediately discovered")

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() ended with unexpected error: %v", err)
	}
}

type permDenyInotifySys struct {
	faultInotifySys
	denySuffix string
	allow      atomic.Bool
}

func (p *permDenyInotifySys) addWatch(fd int, path string, mask uint32) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.allow.Load() && filepath.Base(path) == p.denySuffix {
		return 0, syscall.EACCES
	}
	wd, err := unix.InotifyAddWatch(fd, path, mask)
	if err != nil {
		return 0, err
	}
	p.watched[wd] = path
	return wd, nil
}

func (p *permDenyInotifySys) rmWatch(fd int, wd int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, wd)
	delete(p.watched, wd)
	_, err := unix.InotifyRmWatch(fd, uint32(wd))
	return err
}

func TestInotifyUnreadableSubdirRecoversToHealthy(t *testing.T) {
	root := t.TempDir()
	restricted := filepath.Join(root, "Restricted")
	if err := os.MkdirAll(restricted, 0o755); err != nil {
		t.Fatal(err)
	}
	sys := &permDenyInotifySys{denySuffix: "Restricted"}
	var mu sync.Mutex
	var gotHealth, gotReason string
	var gotHints []Hint
	w := &InotifyWatcher{
		Location:           "films",
		Root:               root,
		AutoMode:           true,
		FlushWindow:        20 * time.Millisecond,
		MountCheckInterval: 30 * time.Millisecond,
		ProbeFS:            func(string) Capability { return Capability{Watchable: true, FSType: "ext4", Magic: 0xef53} },
		sys:                sys,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(_ context.Context, hints []Hint) error {
			mu.Lock()
			gotHints = append(gotHints, hints...)
			mu.Unlock()
			return nil
		}, Hooks{
			OnStatus: func(health, reason string, _ int) {
				mu.Lock()
				gotHealth, gotReason = health, reason
				mu.Unlock()
			},
		})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return gotHealth == HealthPartial && gotReason == "unreadable subdirectory skipped"
	}, "initial partial status for unreadable subdirectory")

	// Restore access and add a file inside the recovered folder.
	sys.allow.Store(true)
	if err := os.WriteFile(filepath.Join(restricted, "recovered.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if gotHealth != HealthHealthy || gotReason != "" {
			return false
		}
		for _, h := range gotHints {
			if h.Folder == "Restricted" {
				return true
			}
		}
		return false
	}, "unreadable subdirectory recovered to healthy and emitted hint")
	cancel()
	<-done
}

func TestInotifySkippedNestedMountRecoversAndRemounts(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "NestedMount")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	resolvedNested := filepath.Join(resolvedRoot, "NestedMount")

	var nestedDev atomic.Uint64
	nestedDev.Store(2)
	var nestedNFS atomic.Bool
	nestedNFS.Store(true)

	newWatcher := func(sys *faultInotifySys) *InotifyWatcher {
		return &InotifyWatcher{
			Location:           "films",
			Root:               root,
			AutoMode:           true,
			MountCheckInterval: 30 * time.Millisecond,
			ProbeFS: func(p string) Capability {
				if p == resolvedNested && nestedNFS.Load() {
					return Capability{Watchable: false, FSType: "nfs", Magic: 0x6969, Reason: "nfs mount detected via statfs"}
				}
				return Capability{Watchable: true, FSType: "ext4", Magic: 0xef53}
			},
			statDev: func(p string) (uint64, bool) {
				if p == resolvedNested {
					return nestedDev.Load(), true
				}
				return 1, true
			},
			sys: sys,
		}
	}

	// Phase 1: nested NFS mount -> partial, then unmount -> ErrMountChanged.
	sys1 := &faultInotifySys{}
	var mu sync.Mutex
	var h1, r1 string
	done1 := make(chan error, 1)
	go func() {
		done1 <- newWatcher(sys1).Run(context.Background(), func(context.Context, []Hint) error { return nil }, Hooks{
			OnStatus: func(health, reason string, _ int) {
				mu.Lock()
				h1, r1 = health, reason
				mu.Unlock()
			},
		})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return h1 == HealthPartial && r1 == "nested non-watchable mount skipped"
	}, "nested NFS mount reported partial")
	nestedDev.Store(1)
	nestedNFS.Store(false)
	select {
	case err := <-done1:
		if !errors.Is(err, ErrMountChanged) {
			t.Fatalf("after unmount: Run() = %v, want ErrMountChanged", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not detect unmount of skipped nested mount")
	}

	// Phase 2: rebuild sees healthy, then remount NFS -> ErrMountChanged.
	sys2 := &faultInotifySys{}
	var h2 string
	done2 := make(chan error, 1)
	go func() {
		done2 <- newWatcher(sys2).Run(context.Background(), func(context.Context, []Hint) error { return nil }, Hooks{
			OnStatus: func(health, _ string, _ int) {
				mu.Lock()
				h2 = health
				mu.Unlock()
			},
		})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return h2 == HealthHealthy
	}, "unmounted nested folder rebuilt as healthy")
	nestedDev.Store(3)
	nestedNFS.Store(true)
	select {
	case err := <-done2:
		if !errors.Is(err, ErrMountChanged) {
			t.Fatalf("after remount: Run() = %v, want ErrMountChanged", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not detect remount over previously healthy folder")
	}

	// Phase 3: rebuild reports partial again.
	sys3 := &faultInotifySys{}
	var h3, r3 string
	ctx3, cancel3 := context.WithCancel(context.Background())
	done3 := make(chan error, 1)
	go func() {
		done3 <- newWatcher(sys3).Run(ctx3, func(context.Context, []Hint) error { return nil }, Hooks{
			OnStatus: func(health, reason string, _ int) {
				mu.Lock()
				h3, r3 = health, reason
				mu.Unlock()
			},
		})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return h3 == HealthPartial && r3 == "nested non-watchable mount skipped"
	}, "remounted NFS folder reported partial again")
	cancel3()
	<-done3
}

func TestInotifyUnreadableRootReturnsErrorNotPartial(t *testing.T) {
	root := t.TempDir()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sys := &permDenyInotifySys{denySuffix: filepath.Base(resolvedRoot)}
	var gotHealth string
	w := &InotifyWatcher{
		Location: "films",
		Root:     root,
		AutoMode: true,
		ProbeFS:  func(string) Capability { return Capability{Watchable: true, FSType: "ext4", Magic: 0xef53} },
		sys:      sys,
	}
	err = w.Run(context.Background(), func(context.Context, []Hint) error { return nil }, Hooks{
		OnStatus: func(health, _ string, _ int) {
			gotHealth = health
		},
	})
	if err == nil || !errors.Is(err, syscall.EACCES) {
		t.Fatalf("Run() error = %v, want EACCES", err)
	}
	if gotHealth == HealthPartial {
		t.Fatalf("unreadable root was reported as partial")
	}
}

func TestInotifyPartialUnreadableSubdir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Restricted"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Readable"), 0o755); err != nil {
		t.Fatal(err)
	}
	sys := &permDenyInotifySys{denySuffix: "Restricted"}
	var gotHealth, gotReason string
	var mu sync.Mutex
	reported := make(chan struct{}, 1)
	w := &InotifyWatcher{
		Location: "films",
		Root:     root,
		AutoMode: true,
		ProbeFS:  func(string) Capability { return Capability{Watchable: true, FSType: "ext4", Magic: 0xef53} },
		sys:      sys,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(context.Context, []Hint) error { return nil }, Hooks{
			OnStatus: func(health, reason string, _ int) {
				mu.Lock()
				gotHealth, gotReason = health, reason
				mu.Unlock()
				select {
				case reported <- struct{}{}:
				default:
				}
			},
		})
	}()
	select {
	case <-reported:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not report status")
	}
	mu.Lock()
	h, r := gotHealth, gotReason
	mu.Unlock()
	if h != HealthPartial {
		t.Fatalf("health = %q (reason %q), want %q", h, r, HealthPartial)
	}
	if r != "unreadable subdirectory skipped" {
		t.Fatalf("reason = %q, want %q", r, "unreadable subdirectory skipped")
	}
	cancel()
	<-done
}

func TestInotifyPartialNestedDifferentFSMount(t *testing.T) {
	cases := []struct {
		name       string
		autoMode   bool
		rootCap    Capability
		subCap     Capability
		wantHealth string
		wantSub    string
		wantSubDir bool // true if nested dir should still be watched
	}{
		{
			name:       "nested_non_watchable_nfs",
			autoMode:   true,
			rootCap:    Capability{Watchable: true, FSType: "ext4", Magic: 0xef53},
			subCap:     Capability{Watchable: false, FSType: "nfs", Magic: 0x6969, Reason: "nfs mount detected via statfs"},
			wantHealth: HealthPartial,
			wantSub:    "nested non-watchable mount skipped",
			wantSubDir: false,
		},
		{
			name:       "nested_watchable_different_fs",
			autoMode:   true,
			rootCap:    Capability{Watchable: true, FSType: "ext4", Magic: 0xef53},
			subCap:     Capability{Watchable: true, FSType: "tmpfs", Magic: 0x1021994},
			wantHealth: HealthPartial,
			wantSub:    "nested tmpfs mount inside ext4 location",
			wantSubDir: true,
		},
		{
			name:       "nested_same_fs_btrfs_subvolume",
			autoMode:   true,
			rootCap:    Capability{Watchable: true, FSType: "btrfs", Magic: 0x9123683e},
			subCap:     Capability{Watchable: true, FSType: "btrfs", Magic: 0x9123683e},
			wantHealth: HealthHealthy,
			wantSubDir: true,
		},
		{
			name:       "optin_mergerfs_same_fs_stays_healthy",
			autoMode:   false,
			rootCap:    Capability{Watchable: false, FSType: "fuse", Magic: 0x65735546, Reason: "fuse mount detected via statfs"},
			subCap:     Capability{Watchable: false, FSType: "fuse", Magic: 0x65735546, Reason: "fuse mount detected via statfs"},
			wantHealth: HealthHealthy,
			wantSubDir: true,
		},
		{
			name:       "optin_nfs_nested_marks_partial",
			autoMode:   false,
			rootCap:    Capability{Watchable: true, FSType: "ext4", Magic: 0xef53},
			subCap:     Capability{Watchable: false, FSType: "nfs", Magic: 0x6969, Reason: "nfs mount detected via statfs"},
			wantHealth: HealthPartial,
			wantSub:    "nested non-watchable mount skipped",
			wantSubDir: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			nested := filepath.Join(root, "NestedMount")
			if err := os.MkdirAll(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			resolvedRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			resolvedNested := filepath.Join(resolvedRoot, "NestedMount")
			sys := &faultInotifySys{}
			var mu sync.Mutex
			var gotHealth, gotReason string
			reported := make(chan struct{}, 1)
			w := &InotifyWatcher{
				Location: "films",
				Root:     root,
				AutoMode: tc.autoMode,
				ProbeFS: func(p string) Capability {
					if p == resolvedNested {
						return tc.subCap
					}
					return tc.rootCap
				},
				statDev: func(p string) (uint64, bool) {
					if p == resolvedNested {
						return 2, true
					}
					return 1, true
				},
				sys: sys,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- w.Run(ctx, func(context.Context, []Hint) error { return nil }, Hooks{
					OnStatus: func(health, reason string, _ int) {
						mu.Lock()
						gotHealth, gotReason = health, reason
						mu.Unlock()
						select {
						case reported <- struct{}{}:
						default:
						}
					},
				})
			}()
			select {
			case <-reported:
			case <-time.After(5 * time.Second):
				t.Fatal("watcher did not report status")
			}
			mu.Lock()
			h, r := gotHealth, gotReason
			mu.Unlock()
			if h != tc.wantHealth {
				t.Fatalf("health = %q (reason %q), want %q", h, r, tc.wantHealth)
			}
			if tc.wantSub != "" && r != tc.wantSub {
				t.Fatalf("reason = %q, want %q", r, tc.wantSub)
			}
			sys.mu.Lock()
			watchedNested := false
			for _, p := range sys.watched {
				if p == resolvedNested {
					watchedNested = true
				}
			}
			sys.mu.Unlock()
			if watchedNested != tc.wantSubDir {
				t.Fatalf("watchedNested = %v, want %v", watchedNested, tc.wantSubDir)
			}
			cancel()
			<-done
		})
	}
}

func TestInotifyPartialReasonsCombinedAndDeduplicated(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"RestrictedA", "RestrictedB", "NestedNFS"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	resolvedNested := filepath.Join(resolvedRoot, "NestedNFS")
	sys := &multiDenyInotifySys{denyNames: map[string]bool{"RestrictedA": true, "RestrictedB": true}}
	var mu sync.Mutex
	var gotHealth, gotReason string
	reported := make(chan struct{}, 2)
	w := &InotifyWatcher{
		Location: "films",
		Root:     root,
		AutoMode: true,
		ProbeFS: func(p string) Capability {
			if p == resolvedNested {
				return Capability{Watchable: false, FSType: "nfs", Magic: 0x6969, Reason: "nfs mount detected via statfs"}
			}
			return Capability{Watchable: true, FSType: "ext4", Magic: 0xef53}
		},
		statDev: func(p string) (uint64, bool) {
			if p == resolvedNested {
				return 2, true
			}
			return 1, true
		},
		sys: sys,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, func(context.Context, []Hint) error { return nil }, Hooks{
			OnStatus: func(health, reason string, _ int) {
				mu.Lock()
				gotHealth, gotReason = health, reason
				mu.Unlock()
				select {
				case reported <- struct{}{}:
				default:
				}
			},
		})
	}()
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return gotHealth == HealthPartial &&
			strings.Contains(gotReason, "unreadable subdirectory skipped") &&
			strings.Contains(gotReason, "nested non-watchable mount skipped")
	}, "combined partial reasons reported")
	mu.Lock()
	r := gotReason
	mu.Unlock()
	if strings.Count(r, "unreadable subdirectory skipped") != 1 {
		t.Fatalf("duplicate unreadable reason in %q", r)
	}
	if strings.Contains(r, "RestrictedA") || strings.Contains(r, "NestedNFS") {
		t.Fatalf("reason should not leak directory paths: %q", r)
	}
	cancel()
	<-done
}

type multiDenyInotifySys struct {
	faultInotifySys
	denyNames map[string]bool
}

func (p *multiDenyInotifySys) addWatch(_ int, path string, _ uint32) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.denyNames[filepath.Base(path)] {
		return 0, syscall.EACCES
	}
	p.added++
	wd := p.added
	p.watched[wd] = path
	return wd, nil
}
