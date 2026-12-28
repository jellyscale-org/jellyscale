//go:build integration && linux

package watch_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/watch"
)

type watchRig struct {
	pool    *pgxpool.Pool
	root    string
	staging string
	locks   *db.SessionLocks
	hub     *collection.Hub
	scanner *collection.Scanner
	reader  *collection.Reader
	manager *watch.Manager
	cancel  context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	emitted []watch.Hint
}

func startWatchRig(t *testing.T, interval time.Duration, withReader bool, precreate ...string) *watchRig {
	t.Helper()
	testDB := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	initCtx, initCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer initCancel()
	pool, err := db.Open(initCtx, db.Settings{
		Host:     host,
		Port:     port,
		Name:     testDB.Name,
		User:     testDB.User,
		Password: testDB.Password,
		TLS:      "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	root := t.TempDir()
	for _, rel := range precreate {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	staging := t.TempDir()
	diskStore := store.NewPosix(root)
	diskStore.Name = "films"
	films := []collection.Location{{Name: "films", Files: diskStore}}

	hub := &collection.Hub{Pool: pool}
	scanner := &collection.Scanner{
		Pool:      pool,
		Locations: films,
		Worker:    "worker-1",
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		Out:       io.Discard,
		Interval:  interval,
		Hub:       hub,
	}
	var reader *collection.Reader
	if withReader {
		reader = &collection.Reader{
			Pool:      pool,
			Locations: films,
			Worker:    "worker-1",
			Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
			Hub:       hub,
		}
	}

	locks := db.NewSessionLocks(pool)
	rig := &watchRig{
		pool:    pool,
		root:    root,
		staging: staging,
		locks:   locks,
		hub:     hub,
		scanner: scanner,
		reader:  reader,
	}
	manager := &watch.Manager{
		Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: root, Watch: watch.ModeAuto}},
		Locks:          locks,
		ScheduledScans: interval > 0,
		LockPoll:       100 * time.Millisecond,
		FlushWindow:    watch.DefaultFlushWindow,
		Emit: func(emitCtx context.Context, hints []watch.Hint) error {
			rig.mu.Lock()
			rig.emitted = append(rig.emitted, hints...)
			rig.mu.Unlock()
			converted := make([]collection.Hint, len(hints))
			for i, h := range hints {
				converted[i] = collection.Hint{
					Location:       h.Location,
					Folder:         h.Folder,
					Kind:           collection.HintFolder,
					NeedsStability: h.NeedsStability,
					OpenFiles:      h.OpenFiles,
					DescendantOpen: h.DescendantOpen,
				}
			}
			return collection.AddHints(emitCtx, pool, converted)
		},
		OnOpenFiles: func(openCtx context.Context, hints []watch.Hint) error {
			var firstErr error
			for _, h := range hints {
				if err := collection.MarkOpenFiles(openCtx, pool, h.Location, h.Folder, h.OpenFiles); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			return firstErr
		},
		OnReconcile: func(reconcileCtx context.Context, location, _ string) error {
			return collection.AddHint(reconcileCtx, pool, collection.Hint{
				Location: location,
				Kind:     collection.HintReconcile,
			})
		},
	}
	rig.manager = manager

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); hub.Run(ctx) }()
	go func() { defer wg.Done(); scanner.Run(ctx) }()
	go func() { defer wg.Done(); manager.Run(ctx) }()
	if reader != nil {
		wg.Add(1)
		go func() { defer wg.Done(); reader.Run(ctx) }()
	}
	go func() {
		wg.Wait()
		locks.Close()
		close(done)
	}()

	rig.cancel = cancel
	rig.done = done
	t.Cleanup(func() {
		cancel()
		<-done
	})

	waitForCondition(t, 10*time.Second, "watcher becomes healthy", func() bool {
		for _, s := range manager.Statuses() {
			if s.Location == "films" && s.Health == watch.HealthHealthy {
				return true
			}
		}
		return false
	})
	if interval > 0 {
		waitForCondition(t, 20*time.Second, "initial scheduled scan finishes", func() bool {
			var finished bool
			err := pool.QueryRow(context.Background(), `SELECT EXISTS (
				SELECT 1 FROM scans WHERE trigger = 'scheduled' AND state = 'finished'
			)`).Scan(&finished)
			return err == nil && finished
		})
	}
	return rig
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-ticker.C:
			if time.Now().After(deadline) {
				t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
			}
		}
	}
}

func nonBlankBytes(seed byte, size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((int(seed)*31 + i*17 + (i>>8)*7) & 0xff)
	}
	return buf
}

func writeOrStageRename(t *testing.T, staging, dst string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(staging, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(dst)))
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		dot := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp")
		if err := os.WriteFile(dot, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dot, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func makeHardLink(t *testing.T, root, staging, dst string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(staging, fmt.Sprintf("hl-%d-%s", time.Now().UnixNano(), filepath.Base(dst)))
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		src = filepath.Join(root, fmt.Sprintf(".hl-%d-%s", time.Now().UnixNano(), filepath.Base(dst)))
		if err := os.WriteFile(src, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(src, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func testPosterPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 100, 150))
	for y := range 150 {
		for x := range 100 {
			img.Set(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sourcePresent(ctx context.Context, pool *pgxpool.Pool, storeKey string) (present bool, finishedState string) {
	err := pool.QueryRow(ctx, `SELECT state = 'present', COALESCE(finished_state, '')
		FROM media_sources WHERE location = 'films' AND store_key = $1`, storeKey).Scan(&present, &finishedState)
	if err != nil {
		return false, ""
	}
	return present, finishedState
}

func itemVisible(ctx context.Context, pool *pgxpool.Pool, storeKey string) bool {
	var ok bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM media_sources m
		JOIN items i ON i.id = m.item_id
		WHERE m.location = 'films' AND m.store_key = $1
			AND m.state = 'present' AND i.hidden_since IS NULL AND i.merged_into IS NULL
	)`, storeKey).Scan(&ok)
	return err == nil && ok
}

func itemReady(ctx context.Context, pool *pgxpool.Pool, storeKey string) bool {
	var ok bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM media_sources
		WHERE location = 'films' AND store_key = $1
			AND state = 'present' AND reading_id IS NOT NULL AND NOT unchecked
	)`, storeKey).Scan(&ok)
	return err == nil && ok
}

func percentile(d []time.Duration, p float64) time.Duration {
	cp := slices.Clone(d)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * p)
	return cp[idx].Round(time.Millisecond)
}

func TestEndToEndImportPatternsAndLatencies(t *testing.T) {
	renameDir := "Films/Silver Orchard (2024)"
	copyDir := "Films/Copper Ridge (2024)"
	linkDir := "Films/Brass Anchor (2023)"
	rig := startWatchRig(t, 15*time.Minute, true, renameDir, copyDir, linkDir)
	ctx := context.Background()

	mkvBytes := testenv.FFmpegFixture(t, ".mkv",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
	)

	// 1. Atomic rename import: measure discovery, catalogue visibility, and playback readiness separately.
	renameKey := renameDir + "/Silver Orchard (2024).mkv"
	renameStart := time.Now()
	writeOrStageRename(t, rig.staging, filepath.Join(rig.root, renameKey), mkvBytes)

	var renameDisc, renameVis, renameReady time.Duration
	waitForCondition(t, 15*time.Second, "atomic rename discovered with finished_state=targeted", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, renameKey)
		if present && fin == "targeted" {
			renameDisc = time.Since(renameStart)
			return true
		}
		return false
	})
	waitForCondition(t, 15*time.Second, "atomic rename visible in catalogue", func() bool {
		if itemVisible(ctx, rig.pool, renameKey) {
			renameVis = time.Since(renameStart)
			return true
		}
		return false
	})
	waitForCondition(t, 20*time.Second, "atomic rename probed and playback ready", func() bool {
		if itemReady(ctx, rig.pool, renameKey) {
			renameReady = time.Since(renameStart)
			return true
		}
		return false
	})

	// 2. Direct copy (open 1-link write + Close -> IN_CLOSE_WRITE).
	copyKey := copyDir + "/Copper Ridge (2024).mkv"
	copyStart := time.Now()
	if err := os.WriteFile(filepath.Join(rig.root, copyKey), nonBlankBytes(19, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	var copyDisc time.Duration
	waitForCondition(t, 15*time.Second, "direct copy discovered with finished_state=targeted", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, copyKey)
		if present && fin == "targeted" {
			copyDisc = time.Since(copyStart)
			return true
		}
		return false
	})

	// 3. Hard link import (nlink >= 2, IN_CREATE only -> needs_stability=true).
	linkKey := linkDir + "/Brass Anchor (2023).mkv"
	linkStart := time.Now()
	makeHardLink(t, rig.root, rig.staging, filepath.Join(rig.root, linkKey), nonBlankBytes(21, 8192))
	var linkDisc time.Duration
	waitForCondition(t, 20*time.Second, "hard link discovered with finished_state=targeted", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, linkKey)
		if present && fin == "targeted" {
			linkDisc = time.Since(linkStart)
			return true
		}
		return false
	})

	// 4. Move-in of a pre-existing populated folder from outside watched root.
	moveInDir := filepath.Join(rig.staging, "Slate Canyon (2024)")
	if err := os.MkdirAll(moveInDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moveInDir, "Slate Canyon (2024).mkv"), nonBlankBytes(22, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	moveInKey := "Films/Slate Canyon (2024)/Slate Canyon (2024).mkv"
	moveInDst := filepath.Join(rig.root, "Films", "Slate Canyon (2024)")
	if err := os.MkdirAll(filepath.Dir(moveInDst), 0o755); err != nil {
		t.Fatal(err)
	}
	moveInStart := time.Now()
	if err := os.Rename(moveInDir, moveInDst); err != nil {
		// Cross-device fallback: write as hidden staging dir inside root and rename.
		hiddenStage := filepath.Join(rig.root, ".stage-slate-canyon")
		if err := os.MkdirAll(hiddenStage, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hiddenStage, "Slate Canyon (2024).mkv"), nonBlankBytes(22, 8192), 0o644); err != nil {
			t.Fatal(err)
		}
		moveInStart = time.Now()
		if err := os.Rename(hiddenStage, moveInDst); err != nil {
			t.Fatal(err)
		}
	}
	var moveInDisc time.Duration
	waitForCondition(t, 20*time.Second, "move-in folder discovered with finished_state=targeted", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, moveInKey)
		if present && fin == "targeted" {
			moveInDisc = time.Since(moveInStart)
			return true
		}
		return false
	})

	// 5. New folder created and filled immediately.
	newFolderKey := "Films/Quartz Harbor (2025)/Quartz Harbor (2025).mkv"
	newFolderStart := time.Now()
	writeOrStageRename(t, rig.staging, filepath.Join(rig.root, newFolderKey), nonBlankBytes(23, 8192))
	var newFolderDisc time.Duration
	waitForCondition(t, 20*time.Second, "new folder import discovered with finished_state=targeted", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, newFolderKey)
		if present && fin == "targeted" {
			newFolderDisc = time.Since(newFolderStart)
			return true
		}
		return false
	})

	all := []time.Duration{renameDisc, copyDisc, linkDisc, moveInDisc, newFolderDisc}
	t.Logf("production-timing latencies (500ms flush, 1.5s settle): atomic_rename=(discovery=%s visibility=%s readiness=%s) copy=%s hard_link=%s move_in=%s new_folder=%s p50=%s p95=%s max=%s",
		renameDisc.Round(time.Millisecond),
		renameVis.Round(time.Millisecond),
		renameReady.Round(time.Millisecond),
		copyDisc.Round(time.Millisecond),
		linkDisc.Round(time.Millisecond),
		moveInDisc.Round(time.Millisecond),
		newFolderDisc.Round(time.Millisecond),
		percentile(all, 0.50),
		percentile(all, 0.95),
		percentile(all, 1.00),
	)
}

func TestEndToEndOpenVideoWithClosingSiblings(t *testing.T) {
	dirA := "Shows/Harbor Mist (2024)/Season 01"
	retryDir := "Shows/Slate Mist (2024)/Season 01"
	revDir := "Shows/Frost Cove (2025)/Season 01"
	rig := startWatchRig(t, 15*time.Minute, false, dirA, retryDir, revDir)
	ctx := context.Background()

	// (a) Open 1-link video + sibling subtitle closes -> video NOT listed until closed.
	openEp1Key := dirA + "/Harbor Mist - S01E01.mkv"
	ep1, err := os.Create(filepath.Join(rig.root, openEp1Key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ep1.Write(nonBlankBytes(61, 4096)); err != nil {
		_ = ep1.Close()
		t.Fatal(err)
	}
	// Write & close sibling subtitle.
	subPath := filepath.Join(rig.root, dirA, "Harbor Mist - S01E01.en.srt")
	if err := os.WriteFile(subPath, []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o644); err != nil {
		_ = ep1.Close()
		t.Fatal(err)
	}
	// (b) Write & close a second video in the same folder -> only the closed video commits.
	closedEp2Key := dirA + "/Harbor Mist - S01E02.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, closedEp2Key), nonBlankBytes(62, 4096), 0o644); err != nil {
		_ = ep1.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "closed sibling video E02 discovered", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, closedEp2Key)
		return present && fin == "targeted"
	})
	if present, _ := sourcePresent(ctx, rig.pool, openEp1Key); present {
		_ = ep1.Close()
		t.Fatal("open growing video E01 was listed when sibling subtitle/video closed")
	}
	// Append more bytes and close E01 -> now discovered cleanly.
	if _, err := ep1.Write(nonBlankBytes(63, 4096)); err != nil {
		_ = ep1.Close()
		t.Fatal(err)
	}
	if err := ep1.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "open video E01 discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openEp1Key)
		return present && fin == "targeted"
	})

	// (c) Brand-new folder created, open growing video + closed subtitle -> video NOT listed until closed.
	newDir := "Films/Glass Meridian (2025)"
	newDirAbs := filepath.Join(rig.root, newDir)
	if err := os.MkdirAll(newDirAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	openFilmKey := newDir + "/Glass Meridian (2025).mkv"
	filmFile, err := os.Create(filepath.Join(rig.root, openFilmKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filmFile.Write(nonBlankBytes(64, 4096)); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDirAbs, "Glass Meridian (2025).en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nLine\n"), 0o644); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	// Use a canary in dirA to ensure the watcher flushed past the new folder's subtitle close.
	canaryKey := dirA + "/Harbor Mist - S01E03.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, canaryKey), nonBlankBytes(65, 4096), 0o644); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "canary E03 discovered", func() bool {
		present, _ := sourcePresent(ctx, rig.pool, canaryKey)
		return present
	})
	if present, _ := sourcePresent(ctx, rig.pool, openFilmKey); present {
		_ = filmFile.Close()
		t.Fatal("open growing video in new folder was listed when sibling subtitle closed")
	}
	if err := filmFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "open video in new folder discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openFilmKey)
		return present && fin == "targeted"
	})

	// Open video E01 + hard-linked sibling E02 (stability retry) -> E01
	// stays marked open and unlisted across the sibling's requeue while E02 commits cleanly.
	openRetryKey := retryDir + "/Slate Mist - S01E01.mkv"
	openRetryFile, err := os.Create(filepath.Join(rig.root, openRetryKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openRetryFile.Write(nonBlankBytes(71, 4096)); err != nil {
		_ = openRetryFile.Close()
		t.Fatal(err)
	}
	hardLinkKey := retryDir + "/Slate Mist - S01E02.mkv"
	makeHardLink(t, rig.root, rig.staging, filepath.Join(rig.root, hardLinkKey), nonBlankBytes(72, 4096))
	// Wait until the first inspection pass requeues E02 as pending stability,
	// and assert E01's open marker survived the requeue.
	waitForCondition(t, 15*time.Second, "hard-linked E02 requeued as pending", func() bool {
		var pending bool
		err := rig.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scan_hints
			WHERE location = 'films' AND folder = $1 AND kind = 'folder'
				AND COALESCE((observed->$2->>'pending')::boolean, false) = true
		)`, retryDir, hardLinkKey).Scan(&pending)
		return err == nil && pending
	})
	var openKeptAfterRequeue bool
	if err := rig.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM scan_hints
		WHERE location = 'films' AND folder = $1 AND kind = 'folder'
			AND COALESCE((observed->$2->>'open')::boolean, false) = true
	)`, retryDir, openRetryKey).Scan(&openKeptAfterRequeue); err != nil {
		_ = openRetryFile.Close()
		t.Fatal(err)
	}
	if !openKeptAfterRequeue {
		_ = openRetryFile.Close()
		t.Fatal("open marker for E01 was dropped when sibling E02 requeued")
	}
	waitForCondition(t, 20*time.Second, "hard-linked sibling E02 discovered", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, hardLinkKey)
		return present && fin == "targeted"
	})
	// Close a sibling subtitle after E02 commits to trigger one more
	// inspection cycle while E01 is still open.
	if err := os.WriteFile(filepath.Join(rig.root, retryDir, "Slate Mist - S01E02.en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nSub\n"), 0o644); err != nil {
		_ = openRetryFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "sibling subtitle for E02 attached", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM side_files s
			JOIN media_sources m ON m.id = s.media_source_id
			WHERE m.store_key = $1`, hardLinkKey).Scan(&n)
		return n == 1
	})
	if present, _ := sourcePresent(ctx, rig.pool, openRetryKey); present {
		_ = openRetryFile.Close()
		t.Fatal("open video E01 was listed after hard-linked sibling stability retry")
	}
	if err := openRetryFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "open video E01 discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openRetryKey)
		return present && fin == "targeted"
	})

	// Reverse order: close sibling first, wait past 500ms flush (before
	// 1.5s settle inspection runs), then open a new growing 1-link video ->
	// the newly opened video is NOT listed until closed.
	closedFirstKey := revDir + "/Frost Cove - S01E01.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, closedFirstKey), nonBlankBytes(73, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	// Wait until the folder hint row exists in scan_hints (flushed, not yet inspected).
	waitForCondition(t, 5*time.Second, "sibling hint flushed to scan_hints", func() bool {
		var exists bool
		err := rig.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scan_hints WHERE location = 'films' AND folder = $1 AND kind = 'folder'
		)`, revDir).Scan(&exists)
		return err == nil && exists
	})
	lateOpenKey := revDir + "/Frost Cove - S01E02.mkv"
	lateOpenFile, err := os.Create(filepath.Join(rig.root, lateOpenKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lateOpenFile.Write(nonBlankBytes(74, 4096)); err != nil {
		_ = lateOpenFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "closed-first sibling E01 discovered", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, closedFirstKey)
		return present && fin == "targeted"
	})
	if present, _ := sourcePresent(ctx, rig.pool, lateOpenKey); present {
		_ = lateOpenFile.Close()
		t.Fatal("late-opened growing video E02 was listed when earlier sibling hint ran")
	}
	if err := lateOpenFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "late-opened video E02 discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, lateOpenKey)
		return present && fin == "targeted"
	})
}

func TestEndToEndNestedSubfolderOpenMarkersScopedProperly(t *testing.T) {
	filmDir := "Films/Cinder Harbor (2024)"
	extrasDir := filmDir + "/Extras"
	showDir := "Shows/Pine Glass (2024)"
	seasonDir := showDir + "/Season 01"
	rig := startWatchRig(t, 15*time.Minute, false, filmDir, extrasDir, showDir, seasonDir)
	ctx := context.Background()

	// (i) Open Film/Film.mkv, then open and close Film/Extras/Trailer.mkv ->
	// Extras's open-marker update must not clear Film/Film.mkv's open marker.
	filmKey := filmDir + "/Cinder Harbor (2024).mkv"
	filmFile, err := os.Create(filepath.Join(rig.root, filmKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filmFile.Write(nonBlankBytes(81, 4096)); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	trailerKey := extrasDir + "/Trailer.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, trailerKey), nonBlankBytes(82, 4096), 0o644); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	// Wait until the watcher has flushed the Extras hint and the scanner has
	// processed past it (hint row cleared).
	waitForCondition(t, 15*time.Second, "extras hint emitted", func() bool {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		for _, h := range rig.emitted {
			if h.Folder == extrasDir {
				return true
			}
		}
		return false
	})
	waitForCondition(t, 15*time.Second, "extras hint processed", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1`, filmDir).Scan(&n)
		return n == 0
	})
	if present, _ := sourcePresent(ctx, rig.pool, filmKey); present {
		_ = filmFile.Close()
		t.Fatal("open Film/Film.mkv was listed after closing Film/Extras/Trailer.mkv")
	}
	if err := filmFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "Film/Film.mkv discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, filmKey)
		return present && fin == "targeted"
	})

	// (ii) Open Show/Season 01/E02.mkv, then close Show/poster.png ->
	// recursive inspection of Show must honor Season 01's open video marker.
	seedEpKey := seasonDir + "/Pine Glass - S01E01.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, seedEpKey), nonBlankBytes(83, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "seed episode E01 discovered", func() bool {
		present, _ := sourcePresent(ctx, rig.pool, seedEpKey)
		return present
	})
	openEpKey := seasonDir + "/Pine Glass - S01E02.mkv"
	openEpFile, err := os.Create(filepath.Join(rig.root, openEpKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openEpFile.Write(nonBlankBytes(84, 4096)); err != nil {
		_ = openEpFile.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rig.root, showDir, "poster.png"), testPosterPNG(t), 0o644); err != nil {
		_ = openEpFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "show poster attached after closing Show/poster.png", func() bool {
		var pic string
		_ = rig.pool.QueryRow(ctx, `SELECT COALESCE(picture_key, '') FROM items WHERE kind = 'show' AND name = 'Pine Glass'`).Scan(&pic)
		return pic == showDir+"/poster.png"
	})
	if present, _ := sourcePresent(ctx, rig.pool, openEpKey); present {
		_ = openEpFile.Close()
		t.Fatal("open Show/Season 01/E02.mkv was listed when Show/poster.png closed")
	}
	if err := openEpFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "open Show/Season 01/E02.mkv discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openEpKey)
		return present && fin == "targeted"
	})
}

func TestEndToEndAncestorAndDescendantOpenMarkers(t *testing.T) {
	showADir := "Shows/Alder Tide (2024)"
	seasonADir := showADir + "/Season 01"
	showBDir := "Shows/Brine Loom (2024)"
	seasonBDir := showBDir + "/Season 01"
	filmDir := "Films/Moss Lantern (2024)"
	extrasDir := filmDir + "/Extras"
	rig := startWatchRig(t, 15*time.Minute, false, showADir, seasonADir, showBDir, seasonBDir, filmDir, extrasDir)
	ctx := context.Background()

	// Seed both shows so poster.png attaches to existing show rows.
	seedA := seasonADir + "/Alder Tide - S01E01.mkv"
	seedB := seasonBDir + "/Brine Loom - S01E01.mkv"
	if err := os.WriteFile(filepath.Join(rig.root, seedA), nonBlankBytes(91, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rig.root, seedB), nonBlankBytes(92, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "seed episodes discovered", func() bool {
		pA, _ := sourcePresent(ctx, rig.pool, seedA)
		pB, _ := sourcePresent(ctx, rig.pool, seedB)
		return pA && pB
	})

	// Case 1: Show/poster.png closes (queues hint on Show), then
	// Show/Season 01/E02.mkv opens 0.7s later (after 500ms flush, before 1.5s
	// settle) -> ancestor-row MarkOpenFiles keeps E02 unlisted until closed.
	if err := os.WriteFile(filepath.Join(rig.root, showADir, "poster.png"), testPosterPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showA poster hint queued", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1 AND kind = 'folder'`, showADir).Scan(&n)
		return n == 1
	})
	openAKey := seasonADir + "/Alder Tide - S01E02.mkv"
	openAFile, err := os.Create(filepath.Join(rig.root, openAKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openAFile.Write(nonBlankBytes(93, 4096)); err != nil {
		_ = openAFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showA poster attached", func() bool {
		var pic string
		_ = rig.pool.QueryRow(ctx, `SELECT COALESCE(picture_key, '') FROM items WHERE kind = 'show' AND name = 'Alder Tide'`).Scan(&pic)
		return pic == showADir+"/poster.png"
	})
	if present, _ := sourcePresent(ctx, rig.pool, openAKey); present {
		_ = openAFile.Close()
		t.Fatal("open Show/Season 01/E02.mkv opened after Show/poster.png was listed before closing")
	}
	if err := openAFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showA E02 discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openAKey)
		return present && fin == "targeted"
	})

	// Case 2: Show/poster.png closes, then Show/Season 01/E01.en.srt closes,
	// then Show/Season 01/E02.mkv opens -> E02 stays unlisted until closed
	// across both parent and descendant hint rows.
	if err := os.WriteFile(filepath.Join(rig.root, showBDir, "poster.png"), testPosterPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showB poster hint queued", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1 AND kind = 'folder'`, showBDir).Scan(&n)
		return n == 1
	})
	srtB := seasonBDir + "/Brine Loom - S01E01.en.srt"
	if err := os.WriteFile(filepath.Join(rig.root, srtB), []byte("1\n00:00:00,000 --> 00:00:01,000\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showB Season 01 hint queued", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1 AND kind = 'folder'`, seasonBDir).Scan(&n)
		return n == 1
	})
	openBKey := seasonBDir + "/Brine Loom - S01E02.mkv"
	openBFile, err := os.Create(filepath.Join(rig.root, openBKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openBFile.Write(nonBlankBytes(94, 4096)); err != nil {
		_ = openBFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showB poster and subtitle processed", func() bool {
		var pic string
		var subs int
		_ = rig.pool.QueryRow(ctx, `SELECT COALESCE(picture_key, '') FROM items WHERE kind = 'show' AND name = 'Brine Loom'`).Scan(&pic)
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM side_files s JOIN media_sources m ON m.id = s.media_source_id WHERE m.store_key = $1`, seedB).Scan(&subs)
		return pic == showBDir+"/poster.png" && subs == 1
	})
	if present, _ := sourcePresent(ctx, rig.pool, openBKey); present {
		_ = openBFile.Close()
		t.Fatal("open Show/Season 01/E02.mkv was listed after Show/poster.png and E01.en.srt closed")
	}
	if err := openBFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "showB E02 discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, openBKey)
		return present && fin == "targeted"
	})

	// Case 3: Film/Film.en.srt closes beside open Film/Film.mkv, then
	// Film/Extras/Trailer.mkv opens -> Extras's open-marker update must not
	// overwrite Film/Film.mkv's marker on the Film row.
	filmKey := filmDir + "/Moss Lantern (2024).mkv"
	filmFile, err := os.Create(filepath.Join(rig.root, filmKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filmFile.Write(nonBlankBytes(95, 4096)); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rig.root, filmDir, "Moss Lantern (2024).en.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nline\n"), 0o644); err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "Film hint queued with Film.mkv open", func() bool {
		var ok bool
		_ = rig.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scan_hints
			WHERE location = 'films' AND folder = $1 AND kind = 'folder'
				AND COALESCE((observed->$2->>'open')::boolean, false) = true
		)`, filmDir, filmKey).Scan(&ok)
		return ok
	})
	trailerKey := extrasDir + "/Trailer.mkv"
	trailerFile, err := os.Create(filepath.Join(rig.root, trailerKey))
	if err != nil {
		_ = filmFile.Close()
		t.Fatal(err)
	}
	if _, err := trailerFile.Write(nonBlankBytes(96, 4096)); err != nil {
		_ = trailerFile.Close()
		_ = filmFile.Close()
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "Extras trailer open marker written on Film row", func() bool {
		var ok bool
		_ = rig.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM scan_hints
			WHERE location = 'films' AND folder = $1 AND kind = 'folder'
				AND COALESCE((observed->$2->>'open')::boolean, false) = true
		)`, filmDir, trailerKey).Scan(&ok)
		return ok
	})
	waitForCondition(t, 15*time.Second, "Film hint processed", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE location = 'films' AND folder = $1 AND kind = 'folder'`, filmDir).Scan(&n)
		return n == 0
	})
	if present, _ := sourcePresent(ctx, rig.pool, filmKey); present {
		_ = trailerFile.Close()
		_ = filmFile.Close()
		t.Fatal("open Film/Film.mkv was listed after Film/Extras/Trailer.mkv opened")
	}
	_ = trailerFile.Close()
	if err := filmFile.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "Film/Film.mkv discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, filmKey)
		return present && fin == "targeted"
	})
}

type unreadableLostFoundStore struct {
	store.Store
}

func (unreadableLostFoundStore) Check(context.Context) string { return "" }

func (u unreadableLostFoundStore) List(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error) {
	objs, skipped, err := u.Store.List(ctx, folder)
	if folder == "" {
		skipped = append(skipped, store.Skipped{Key: "lost+found", Kind: "unreadable"})
	}
	return objs, skipped, err
}

func TestEndToEndReconcileClearsWithUnreadableLostAndFound(t *testing.T) {
	testDB := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: testDB.Name, User: testDB.User, Password: testDB.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	root := t.TempDir()
	diskStore := store.NewPosix(root)
	diskStore.Name = "films"
	wrapped := unreadableLostFoundStore{Store: diskStore}

	// Enqueue a reconcile hint and run Scanner against an answering location
	// that reports lost+found as unreadable.
	if err := collection.AddHint(ctx, pool, collection.Hint{Location: "films", Kind: collection.HintReconcile}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp()"); err != nil {
		t.Fatal(err)
	}

	scCtx, scCancel := context.WithCancel(ctx)
	scDone := make(chan struct{})
	scanner := &collection.Scanner{
		Pool:      pool,
		Locations: []collection.Location{{Name: "films", Files: wrapped}},
		Worker:    "scanner-1",
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		Out:       io.Discard,
		Interval:  15 * time.Minute,
	}
	go func() { defer close(scDone); scanner.Run(scCtx) }()
	t.Cleanup(func() {
		scCancel()
		<-scDone
	})

	waitForCondition(t, 15*time.Second, "catch-up scan finishes", func() bool {
		var n int
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'").Scan(&n)
		return n == 1
	})
	var remaining int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND kind = 'reconcile'").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("reconcile hint stayed behind after answering scan with unreadable lost+found: count=%d", remaining)
	}
}

func TestEndToEndIncompleteCopyNotListedUntilComplete(t *testing.T) {
	openDir := "Films/Lantern Fog (2024)"
	canaryDir := "Films/Canary Harbor (2024)"
	rig := startWatchRig(t, 15*time.Minute, false, openDir, canaryDir)
	ctx := context.Background()

	relKey := openDir + "/Lantern Fog (2024).mkv"
	absPath := filepath.Join(rig.root, relKey)
	f, err := os.Create(absPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(nonBlankBytes(33, 4096)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}

	// Complete a canary film in another watched folder so we know the watcher
	// processed past the open file's IN_CREATE without emitting a hint for it.
	canaryKey := canaryDir + "/Canary Harbor (2024).mkv"
	writeOrStageRename(t, rig.staging, filepath.Join(rig.root, canaryKey), nonBlankBytes(35, 4096))
	waitForCondition(t, 15*time.Second, "canary discovered", func() bool {
		present, _ := sourcePresent(ctx, rig.pool, canaryKey)
		return present
	})

	if present, _ := sourcePresent(ctx, rig.pool, relKey); present {
		_ = f.Close()
		t.Fatal("incomplete open file was committed before completion")
	}
	rig.mu.Lock()
	for _, h := range rig.emitted {
		if h.Folder == openDir {
			rig.mu.Unlock()
			_ = f.Close()
			t.Fatalf("still-open 1-link file emitted premature hint: %+v", h)
		}
	}
	rig.mu.Unlock()

	// Append more bytes while still open; still must not be listed.
	if _, err := f.Write(nonBlankBytes(34, 4096)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if present, _ := sourcePresent(ctx, rig.pool, relKey); present {
		_ = f.Close()
		t.Fatal("incomplete growing file was committed before close")
	}

	// Close finishes the write (IN_CLOSE_WRITE) -> discovered cleanly.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "completed file discovered after close", func() bool {
		present, fin := sourcePresent(ctx, rig.pool, relKey)
		return present && fin == "targeted"
	})
}

func TestEndToEndFolderRenameStagingAndBulk20Episodes(t *testing.T) {
	rig := startWatchRig(t, 15*time.Minute, false)
	ctx := context.Background()

	// 1. Folder move: staging folder renamed into watched root is watched and discovered.
	staged := filepath.Join(rig.root, ".incoming-show")
	if err := os.MkdirAll(filepath.Join(staged, "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "Season 01", "Show Delta - S01E01.mkv"), nonBlankBytes(40, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, filepath.Join(rig.root, "Shows", "Show Delta (2024)")); err == nil {
		waitForCondition(t, 15*time.Second, "staged folder rename discovered", func() bool {
			present, _ := sourcePresent(ctx, rig.pool, "Shows/Show Delta (2024)/Season 01/Show Delta - S01E01.mkv")
			return present
		})
	}

	// 2. Moved show folder: watcher removes old watches, watches and hints new path.
	oldShow := filepath.Join(rig.root, "Shows", "Inbox", "Copper Wave (2022)")
	oldSeason := filepath.Join(oldShow, "Season 01")
	if err := os.MkdirAll(oldSeason, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOrStageRename(t, rig.staging, filepath.Join(oldSeason, "Copper Wave - S01E01.mkv"), nonBlankBytes(41, 4096))
	waitForCondition(t, 15*time.Second, "initial episode discovered", func() bool {
		present, _ := sourcePresent(ctx, rig.pool, "Shows/Inbox/Copper Wave (2022)/Season 01/Copper Wave - S01E01.mkv")
		return present
	})

	movedShow := filepath.Join(rig.root, "Shows", "Library", "Copper Wave (2022)")
	if err := os.MkdirAll(filepath.Dir(movedShow), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldShow, movedShow); err != nil {
		t.Fatal(err)
	}
	newEpKey := "Shows/Library/Copper Wave (2022)/Season 01/Copper Wave - S01E02.mkv"
	writeOrStageRename(t, rig.staging, filepath.Join(rig.root, newEpKey), nonBlankBytes(42, 4096))
	waitForCondition(t, 15*time.Second, "watcher emitted hint for moved folder path", func() bool {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		for _, h := range rig.emitted {
			if h.Folder == "Shows/Library/Copper Wave (2022)/Season 01" {
				return true
			}
		}
		return false
	})

	// 3. New subfolder created inside the moved show and filled immediately.
	immediateSeason := filepath.Join(movedShow, "Season 02")
	if err := os.Mkdir(immediateSeason, 0o755); err != nil {
		t.Fatal(err)
	}
	immediateKey := "Shows/Library/Copper Wave (2022)/Season 02/Copper Wave - S02E01.mkv"
	writeOrStageRename(t, rig.staging, filepath.Join(rig.root, immediateKey), nonBlankBytes(43, 4096))
	waitForCondition(t, 15*time.Second, "episode in immediately filled new subfolder discovered", func() bool {
		present, _ := sourcePresent(ctx, rig.pool, immediateKey)
		return present
	})

	// 4. Bulk import: 20 episodes + sidecars + artwork in one folder.
	bulkFolder := "Shows/Amber Field (2025)/Season 01"
	bulkShowDir := filepath.Join(rig.root, "Shows", "Amber Field (2025)")
	bulkDir := filepath.Join(rig.root, bulkFolder)
	if err := os.MkdirAll(bulkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOrStageRename(t, rig.staging, filepath.Join(bulkShowDir, "poster.png"), testPosterPNG(t))
	for i := 1; i <= 20; i++ {
		base := fmt.Sprintf("Amber Field - S01E%02d", i)
		writeOrStageRename(t, rig.staging, filepath.Join(bulkDir, base+".mkv"), nonBlankBytes(byte(100+i), 4096))
		writeOrStageRename(t, rig.staging, filepath.Join(bulkDir, base+".en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"))
	}
	waitForCondition(t, 20*time.Second, "all 20 episodes present", func() bool {
		var count int
		err := rig.pool.QueryRow(ctx, `SELECT count(*) FROM media_sources
			WHERE location = 'films' AND store_key LIKE 'Shows/Amber Field (2025)/Season 01/%'
				AND state = 'present' AND finished_state = 'targeted'`).Scan(&count)
		return err == nil && count == 20
	})
	var sidecarCount int
	if err := rig.pool.QueryRow(ctx, `SELECT count(*) FROM side_files s
		JOIN media_sources m ON m.id = s.media_source_id
		WHERE m.location = 'films' AND s.key LIKE 'Shows/Amber Field (2025)/Season 01/%.srt'`).Scan(&sidecarCount); err != nil {
		t.Fatal(err)
	}
	if sidecarCount != 20 {
		t.Fatalf("sidecarCount = %d, want 20", sidecarCount)
	}
	var showPoster string
	if err := rig.pool.QueryRow(ctx, `SELECT COALESCE(picture_key, '') FROM items WHERE kind = 'show' AND name = 'Amber Field'`).Scan(&showPoster); err != nil {
		t.Fatal(err)
	}
	if showPoster != "Shows/Amber Field (2025)/poster.png" {
		t.Fatalf("show poster_key = %q, want Shows/Amber Field (2025)/poster.png", showPoster)
	}
}

func TestEndToEndTargetedAdditionsDoNotDiluteMassLossBaseline(t *testing.T) {
	// Start with scheduled scans disabled so only our explicit requested scan
	// establishes and checks the mass-loss baseline.
	rig := startWatchRig(t, 0, false)
	ctx := context.Background()

	// Seed 10 baseline films and run a full scan to establish finished_state='present'.
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("Baseline %02d (2020)", i)
		writeOrStageRename(t, rig.staging, filepath.Join(rig.root, "Films", name, name+".mkv"), nonBlankBytes(byte(i), 4096))
	}
	if _, err := collection.Request(ctx, rig.pool, nil); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "baseline scan finishes", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, "SELECT count(*) FROM media_sources WHERE finished_state = 'present'").Scan(&n)
		return n == 10
	})

	// Add 15 new films via local watching (finished_state='targeted').
	for i := 1; i <= 15; i++ {
		name := fmt.Sprintf("Watched %02d (2025)", i)
		writeOrStageRename(t, rig.staging, filepath.Join(rig.root, "Films", name, name+".mkv"), nonBlankBytes(byte(50+i), 4096))
	}
	waitForCondition(t, 20*time.Second, "all 15 watched additions committed as targeted", func() bool {
		var n int
		_ = rig.pool.QueryRow(ctx, "SELECT count(*) FROM media_sources WHERE finished_state = 'targeted'").Scan(&n)
		return n == 15
	})

	// Remove 6 of the 10 baseline films (>50% of baseline, <50% if diluted by targeted additions).
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("Baseline %02d (2020)", i)
		if err := os.RemoveAll(filepath.Join(rig.root, "Films", name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := collection.Request(ctx, rig.pool, nil); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "next full scan holds the 6 missing baseline films", func() bool {
		var held int
		_ = rig.pool.QueryRow(ctx, "SELECT count(*) FROM media_sources WHERE state = 'held'").Scan(&held)
		return held == 6
	})
	var hidden int
	if err := rig.pool.QueryRow(ctx, "SELECT count(*) FROM media_sources WHERE state = 'hidden'").Scan(&hidden); err != nil {
		t.Fatal(err)
	}
	if hidden != 0 {
		t.Fatalf("hidden = %d, want 0 (watched additions diluted mass-loss baseline)", hidden)
	}
	// After that full scan finished, the 15 targeted additions are promoted to finished_state='present'.
	var promoted int
	if err := rig.pool.QueryRow(ctx, "SELECT count(*) FROM media_sources WHERE store_key LIKE '%Watched %' AND finished_state = 'present'").Scan(&promoted); err != nil {
		t.Fatal(err)
	}
	if promoted != 15 {
		t.Fatalf("promoted targeted rows = %d, want 15", promoted)
	}
}

func metricCounter(t *testing.T, collector prometheus.Collector, name, location string) float64 {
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
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "location" && lp.GetValue() == location {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

type stubControlWatcher struct {
	ready     chan watch.Hooks
	overflows chan struct{}
	failWith  chan error
}

func (s *stubControlWatcher) Run(ctx context.Context, _ func(context.Context, []watch.Hint) error, hooks watch.Hooks) error {
	hooks.OnStatus(watch.HealthHealthy, "", 1)
	select {
	case s.ready <- hooks:
	default:
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.overflows:
			hooks.OnOverflow()
			return watch.ErrOverflow
		case err := <-s.failWith:
			return err
		}
	}
}

func TestEndToEndOverflowAndTakeoverScheduledOnAndOff(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		name := "scheduled_on"
		if !scheduled {
			name = "scheduled_off"
		}
		t.Run(name, func(t *testing.T) {
			testDB := servertest.NewDatabase(t)
			host, port := servertest.PostgresAddress(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pool, err := db.Open(ctx, db.Settings{
				Host: host, Port: port, Name: testDB.Name, User: testDB.User, Password: testDB.Password, TLS: "disable",
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)

			root := t.TempDir()
			diskStore := store.NewPosix(root)
			diskStore.Name = "films"
			interval := time.Duration(0)
			if scheduled {
				interval = 15 * time.Minute
			}

			w1Ctrl := &stubControlWatcher{ready: make(chan watch.Hooks, 2), overflows: make(chan struct{}, 2), failWith: make(chan error, 1)}
			w2Ctrl := &stubControlWatcher{ready: make(chan watch.Hooks, 2), overflows: make(chan struct{}, 2), failWith: make(chan error, 1)}
			var w1Count, w2Count atomic.Int32

			locks1 := db.NewSessionLocks(pool)
			defer locks1.Close()
			locks2 := db.NewSessionLocks(pool)
			defer locks2.Close()

			onReconcile := func(rctx context.Context, loc, _ string) error {
				return collection.AddHint(rctx, pool, collection.Hint{Location: loc, Kind: collection.HintReconcile})
			}

			m1 := &watch.Manager{
				Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: root, Watch: watch.ModeAuto}},
				Locks:          locks1,
				ScheduledScans: scheduled,
				LockPoll:       80 * time.Millisecond,
				RetryInterval:  2 * time.Second,
				ProbeFS:        func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
				OnReconcile:    onReconcile,
				NewWatcher: func(watch.Location, bool) watch.Watcher {
					w1Count.Add(1)
					return w1Ctrl
				},
			}
			m2 := &watch.Manager{
				Locations:      []watch.Location{{Name: "films", Kind: "disk", Path: root, Watch: watch.ModeAuto}},
				Locks:          locks2,
				ScheduledScans: scheduled,
				LockPoll:       80 * time.Millisecond,
				RetryInterval:  2 * time.Second,
				ProbeFS:        func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
				OnReconcile:    onReconcile,
				NewWatcher: func(watch.Location, bool) watch.Watcher {
					w2Count.Add(1)
					return w2Ctrl
				},
			}

			m1Ctx, m1Cancel := context.WithCancel(ctx)
			m2Ctx, m2Cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); m1.Run(m1Ctx) }()
			go func() { defer wg.Done(); m2.Run(m2Ctx) }()
			t.Cleanup(func() {
				m1Cancel()
				m2Cancel()
				wg.Wait()
			})

			var leaderCtrl *stubControlWatcher
			var leaderManager *watch.Manager
			var leaderLocks *db.SessionLocks
			var standbyCtrl *stubControlWatcher
			var standbyManager *watch.Manager
			select {
			case <-w1Ctrl.ready:
				leaderCtrl, leaderManager, leaderLocks, standbyCtrl, standbyManager = w1Ctrl, m1, locks1, w2Ctrl, m2
			case <-w2Ctrl.ready:
				leaderCtrl, leaderManager, leaderLocks, standbyCtrl, standbyManager = w2Ctrl, m2, locks2, w1Ctrl, m1
			case <-time.After(5 * time.Second):
				t.Fatal("neither worker acquired leadership")
			}

			if w1Count.Load()+w2Count.Load() != 1 {
				t.Fatalf("both workers started watchers: w1=%d w2=%d", w1Count.Load(), w2Count.Load())
			}

			if _, err := pool.Exec(ctx, "DELETE FROM scan_hints"); err != nil {
				t.Fatal(err)
			}

			// Trigger overflow -> watcher rebuilds (even when scheduled scans are OFF).
			leaderCtrl.overflows <- struct{}{}
			select {
			case <-leaderCtrl.ready:
			case <-time.After(5 * time.Second):
				t.Fatal("watcher did not rebuild after overflow")
			}
			waitForCondition(t, 5*time.Second, "overflow metric incremented", func() bool {
				return metricCounter(t, leaderManager, "jellyscale_watch_overflows_total", "films") == 1
			})

			if scheduled {
				waitForCondition(t, 5*time.Second, "reconcile hint enqueued on overflow", func() bool {
					var n int
					_ = pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND kind = 'reconcile'").Scan(&n)
					return n == 1
				})
				if _, err := pool.Exec(ctx, "UPDATE scan_hints SET settle_after = clock_timestamp()"); err != nil {
					t.Fatal(err)
				}
				scCtx, scCancel := context.WithCancel(ctx)
				scDone := make(chan struct{})
				scanner := &collection.Scanner{
					Pool:      pool,
					Locations: []collection.Location{{Name: "films", Files: diskStore}},
					Worker:    "scanner-1",
					Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
					Out:       io.Discard,
					Interval:  interval,
				}
				go func() { defer close(scDone); scanner.Run(scCtx) }()
				waitForCondition(t, 10*time.Second, "scheduled catch-up scan finishes", func() bool {
					var n int
					_ = pool.QueryRow(ctx, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'").Scan(&n)
					return n == 1
				})
				scCancel()
				<-scDone
			} else {
				var n int
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE kind = 'reconcile'").Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Fatalf("scheduled=false: overflow enqueued %d reconcile hints, want 0", n)
				}
			}

			// Trigger takeover by terminating leader's lock session.
			if _, err := pool.Exec(ctx, "DELETE FROM scan_hints"); err != nil {
				t.Fatal(err)
			}
			pid := leaderLocks.BackendPID()
			if _, err := pool.Exec(ctx, "SELECT pg_terminate_backend($1)", pid); err != nil {
				t.Fatal(err)
			}
			select {
			case <-standbyCtrl.ready:
			case <-time.After(10 * time.Second):
				t.Fatal("standby worker did not take over leadership after session termination")
			}

			if scheduled {
				waitForCondition(t, 5*time.Second, "reconcile hint enqueued on takeover", func() bool {
					var n int
					_ = pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE location = 'films' AND kind = 'reconcile'").Scan(&n)
					return n == 1
				})
			} else {
				var n int
				if err := pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE kind = 'reconcile'").Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Fatalf("scheduled=false: takeover enqueued %d reconcile hints, want 0", n)
				}
			}

			// On ENOSPC, the leader releases its lock immediately so the other
			// worker can take over without waiting for RetryInterval (2s).
			standbyCtrl.failWith <- watch.ErrWatchLimit
			waitForCondition(t, 5*time.Second, "watch retry metric incremented after ENOSPC", func() bool {
				return metricCounter(t, standbyManager, "jellyscale_watch_retries_total", "films") >= 1
			})
			select {
			case <-leaderCtrl.ready:
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("healthy worker did not take over immediately after leader hit ENOSPC")
			}
		})
	}
}
