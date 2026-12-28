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

func TestInotifyWatchMaskRequirements(t *testing.T) {
	required := []uint32{
		unix.IN_CLOSE_WRITE,
		unix.IN_MOVED_TO,
		unix.IN_MOVED_FROM,
		unix.IN_CREATE,
		unix.IN_DONT_FOLLOW,
		unix.IN_ONLYDIR,
		unix.IN_DELETE_SELF,
		unix.IN_MOVE_SELF,
		unix.IN_UNMOUNT,
	}
	for _, flag := range required {
		if watchMask&flag == 0 {
			t.Errorf("watchMask missing flag 0x%x", flag)
		}
	}
	if watchMask&unix.IN_MODIFY != 0 {
		t.Error("watchMask must never subscribe to IN_MODIFY")
	}
}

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

func TestInotifyOverflowTriggersHook(t *testing.T) {
	var count atomic.Int64
	state := &inotifyState{
		hooks: Hooks{OnOverflow: func() { count.Add(1) }},
	}
	if err := state.handleEvent(rawEvent{wd: -1, mask: unix.IN_Q_OVERFLOW}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 1 {
		t.Fatalf("OnOverflow count = %d, want 1", count.Load())
	}
}

func TestInotifyRealFilesystemEvents(t *testing.T) {
	root := t.TempDir()
	staging := t.TempDir()
	showDir := filepath.Join(root, "Show Alpha (2024)", "Season 01")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-create a source file for hard-link test outside watched root (same tmpfs or fallback inside staging).
	linkSrc := filepath.Join(staging, "hardlink-source.mkv")
	if err := os.WriteFile(linkSrc, []byte("video-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Fallback if staging is on another device.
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

	// Helper to find a hint matching folder and optionally stability.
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

	// 1. Dot-files and partial suffixes must be ignored.
	if err := os.WriteFile(filepath.Join(showDir, ".hidden.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "downloading.mkv.part"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "downloading.mkv.!qB"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Trigger a real rename in a separate folder to ensure watcher flushed above events.
	canaryDir := filepath.Join(root, "Canary (2024)")
	if err := os.MkdirAll(canaryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return os.WriteFile(filepath.Join(canaryDir, "c.mkv"), []byte("c"), 0o644) == nil && hasHint("Canary (2024)", false, false)
	}, "canary event processed")
	if hasHint("Show Alpha (2024)/Season 01", false, false) {
		t.Fatalf("ignored dot/partial files emitted hint: %+v", got)
	}

	// 2. Hard link (IN_CREATE without IN_CLOSE_WRITE) emits NeedsStability=true.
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
		// Cross-device fallback: write inside dot-file and rename.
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

	// 4. Folder rename updates wd->path prefix map so new episode inside renamed folder is found.
	clearHints()
	if err := os.Rename(filepath.Join(root, "Show Alpha (2024)"), filepath.Join(root, "Show Beta (2024)")); err != nil {
		t.Fatal(err)
	}
	renamedSeason := filepath.Join(root, "Show Beta (2024)", "Season 01")
	if err := os.WriteFile(filepath.Join(renamedSeason, "S01E03.mkv"), []byte("episode-three"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Show Beta (2024)/Season 01", false, false)
	}, "new episode inside renamed folder discovered")

	// 5. New subfolder created and filled immediately misses nothing.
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

	// 6. Symlink to outside directory is not followed.
	clearHints()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "LinkedShow")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "leak.mkv"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canaryDir, "c2.mkv"), []byte("c2"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasHint("Canary (2024)", false, false)
	}, "post-symlink canary")
	if hasHint("LinkedShow", false, false) {
		t.Fatalf("watcher followed symlink: %+v", got)
	}

	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() ended with unexpected error: %v", err)
	}
}
