//go:build linux

package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	return 99, nil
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

func (f *faultInotifySys) close(int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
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
	sys := &faultInotifySys{}
	_, _ = sys.init()
	sys.watched[1] = "/root"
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
	sys := &faultInotifySys{}
	_, _ = sys.init()
	sys.watched[1] = "/root"
	sys.watched[2] = "/root/nested"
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
