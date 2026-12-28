//go:build integration

package collection_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

// countingStore wraps a store.Store to record every List/Stat/ReadRange call so
// tests can prove targeted inspection never enumerates the full library.
type countingStore struct {
	store.Store
	mu          sync.Mutex
	lists       []string
	stats       []string
	readRanges  []string
	listHook    func(folder string) ([]store.Object, []store.Skipped, error, bool)
	statHook    func(key string) (store.Object, error, bool)
	readHook    func(key string)
	blockListCh chan struct{}
	inListCh    chan struct{}
}

func (c *countingStore) Check(ctx context.Context) string { return "" }

func (c *countingStore) List(ctx context.Context, folder string) ([]store.Object, []store.Skipped, error) {
	c.mu.Lock()
	c.lists = append(c.lists, folder)
	hook := c.listHook
	inCh := c.inListCh
	blockCh := c.blockListCh
	c.mu.Unlock()
	if inCh != nil {
		select {
		case inCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if hook != nil {
		if objs, skipped, err, handled := hook(folder); handled {
			return objs, skipped, err
		}
	}
	return c.Store.List(ctx, folder)
}

func (c *countingStore) Stat(ctx context.Context, key string) (store.Object, error) {
	c.mu.Lock()
	c.stats = append(c.stats, key)
	hook := c.statHook
	c.mu.Unlock()
	if hook != nil {
		if obj, err, handled := hook(key); handled {
			return obj, err
		}
	}
	return c.Store.Stat(ctx, key)
}

func (c *countingStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	c.mu.Lock()
	c.readRanges = append(c.readRanges, key)
	hook := c.readHook
	c.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return c.Store.ReadRange(ctx, key, from, length, version)
}

func (c *countingStore) listCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.lists))
	copy(out, c.lists)
	return out
}

func (c *countingStore) readRangeCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.readRanges))
	copy(out, c.readRanges)
	return out
}

func (c *countingStore) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lists = nil
	c.stats = nil
	c.readRanges = nil
}

func nonBlankBytes(seed byte, size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((int(seed)*31 + i*17 + (i>>8)*7) & 0xff)
	}
	return buf
}

func widePNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8((x * 5) & 0xff), G: uint8((y * 7) & 0xff), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func openCountingScanner(t *testing.T, deploy *rig, interval time.Duration) (*collection.Scanner, *pgxpool.Pool, map[string]*countingStore) {
	t.Helper()
	cfgPath := deploy.config()
	cfg, err := config.Read(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.OpenMigrated(context.Background(), db.Settings{
		Host: cfg.Database.Host, Port: cfg.Database.Port, Name: cfg.Database.Name,
		User: cfg.Database.User, Password: deploy.db.Password, TLS: cfg.Database.TLS, CAFile: cfg.Database.CAFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	counts := map[string]*countingStore{}
	var films []collection.Location
	for name, p := range deploy.places {
		if name == "made" {
			continue
		}
		cs := &countingStore{Store: p.remote}
		counts[name] = cs
		films = append(films, collection.Location{Name: name, Files: cs})
	}
	scanner := &collection.Scanner{
		Pool: pool, Locations: films, Worker: "targeted-test-worker", Out: io.Discard,
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		Interval: interval,
	}
	return scanner, pool, counts
}

func runScannerUntil(t *testing.T, scanner *collection.Scanner, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner.Run(ctx)
	}()
	servertest.WaitUntil(t, "targeted scanner condition", cond)
	cancel()
	<-done
}

func settleNow(t *testing.T, pool *pgxpool.Pool, location, folder string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		"UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second' WHERE location = $1 AND folder = $2",
		location, folder); err != nil {
		t.Fatal(err)
	}
}

func settleAllNow(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		"UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
}

func runFullRequest(t *testing.T, deploy *rig, scanner *collection.Scanner) int64 {
	t.Helper()
	q, err := collection.Request(context.Background(), scanner.Pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	runScannerUntil(t, scanner, func() bool {
		var state string
		err := scanner.Pool.QueryRow(context.Background(), "SELECT state FROM scans WHERE id = $1", q.ID).Scan(&state)
		if err != nil {
			return false
		}
		if state == "stopped" {
			t.Fatalf("full scan %d stopped unexpectedly", q.ID)
		}
		return state == "finished"
	})
	return q.ID
}

func TestTargetedImportNeverListsWholeLibraryAndAddsFilmAndEpisode(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, counters := openCountingScanner(t, deploy, 0)
	cs := counters["films"]

	// Seed one existing film and one show via a full scan.
	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(1, 4096))
	deploy.put("films", "Shows/Harbor Glass/Season 01/Harbor Glass S01E01.mkv", nonBlankBytes(2, 4096))
	runFullRequest(t, deploy, scanner)
	cs.reset()

	// Add a brand-new film in its own folder and a new episode in the existing show.
	deploy.put("films", "Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv", nonBlankBytes(3, 4096))
	deploy.put("films", "Shows/Harbor Glass/Season 01/Harbor Glass S01E02.mkv", nonBlankBytes(4, 4096))

	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Cobalt Lantern (2024)", Kind: collection.HintFolder,
	}); err != nil {
		t.Fatal(err)
	}
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Shows/Harbor Glass/Season 01", Kind: collection.HintFolder,
	}); err != nil {
		t.Fatal(err)
	}
	settleAllNow(t, pool)

	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	// Prove List(ctx, "") was never called.
	lists := cs.listCalls()
	if len(lists) == 0 {
		t.Fatal("expected targeted List calls, got none")
	}
	for _, folder := range lists {
		if folder == "" {
			t.Fatalf("targeted import enumerated the whole library (List(\"\")): %v", lists)
		}
	}

	// Verify film inserted with finished_state='present' and finished_location='films'.
	var fState, fLoc, mState string
	if err := pool.QueryRow(context.Background(), `SELECT state, COALESCE(finished_state, ''), COALESCE(finished_location, '')
		FROM media_sources WHERE store_key = 'Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv'`).
		Scan(&mState, &fState, &fLoc); err != nil {
		t.Fatalf("new film missing from media_sources: %v", err)
	}
	if mState != "present" || fState != "present" || fLoc != "films" {
		t.Fatalf("new film state=%q finished_state=%q finished_location=%q, want present/present/films", mState, fState, fLoc)
	}

	// Verify episode joined existing show and season.
	var showCount, epCount int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM items WHERE kind = 'show' AND name = 'Harbor Glass'").Scan(&showCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM items WHERE kind = 'episode' AND season = 1 AND episode = 2").Scan(&epCount); err != nil {
		t.Fatal(err)
	}
	if showCount != 1 || epCount != 1 {
		t.Fatalf("shows=%d episodes(S01E02)=%d, want 1/1", showCount, epCount)
	}
}

func TestTargetedSamePathReplacementPreservesHistoryAndWakesReader(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, _ := openCountingScanner(t, deploy, 0)

	hub := &collection.Hub{Pool: pool}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		hub.Run(ctx)
	}()
	readCh, stopRead := hub.Subscribe(collection.ReadNotify)
	defer stopRead()
	// Ensure LISTEN is registered before triggering notifications.
	servertest.WaitUntil(t, "collection hub listening", func() bool {
		return servertest.CountRows(t, deploy.db.Name,
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'idle'") >= 1
	})

	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(10, 4096))
	runFullRequest(t, deploy, scanner)

	var itemID, sourceID, oldIdentity string
	if err := pool.QueryRow(context.Background(),
		`SELECT item_id::text, id::text, content_identity FROM media_sources WHERE store_key = 'Films/Amber Compass (2022)/Amber Compass (2022).mkv'`).
		Scan(&itemID, &sourceID, &oldIdentity); err != nil {
		t.Fatal(err)
	}
	// Mark checked and attach watch history (places).
	if _, err := pool.Exec(context.Background(), `UPDATE media_sources SET checked_token = object_etag WHERE id = $1::uuid`, sourceID); err != nil {
		t.Fatal(err)
	}
	profileID := uuid.NewString()
	if _, err := pool.Exec(context.Background(), `INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 420000)`, profileID, itemID); err != nil {
		t.Fatal(err)
	}

	// Replace file in place with new bytes and new size.
	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(20, 8192))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Amber Compass (2022)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Amber Compass (2022)")

	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	// No duplicate title; same item_id, unchecked copy, updated identity, history kept.
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film'"); n != 1 {
		t.Fatalf("expected 1 film title after same-path replacement, got %d", n)
	}
	var gotItemID, newIdentity string
	var checked *string
	var size int64
	if err := pool.QueryRow(context.Background(),
		`SELECT item_id::text, content_identity, checked_token, size FROM media_sources WHERE id = $1::uuid`, sourceID).
		Scan(&gotItemID, &newIdentity, &checked, &size); err != nil {
		t.Fatal(err)
	}
	if gotItemID != itemID {
		t.Fatalf("item_id changed from %s to %s", itemID, gotItemID)
	}
	if newIdentity == oldIdentity {
		t.Fatalf("content_identity was not re-sampled after replacement")
	}
	if checked != nil {
		t.Fatalf("expected copy to be unchecked (NULL), got %q", *checked)
	}
	if size != 8192 {
		t.Fatalf("size = %d, want 8192", size)
	}
	var positionMS int64
	if err := pool.QueryRow(context.Background(), `SELECT position_ms FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, itemID).Scan(&positionMS); err != nil {
		t.Fatalf("watch history lost: %v", err)
	}
	if positionMS != 420000 {
		t.Fatalf("watch history position_ms = %d, want 420000", positionMS)
	}
	// Verify Reader wakeup arrived on jellyscale_collection.
	select {
	case <-readCh:
	case <-time.After(3 * time.Second):
		// Polling covers missed notifications, but here the hub was active.
		t.Fatal("expected ReadNotify on jellyscale_collection after replacement")
	}
	cancel()
	<-hubDone
}

func TestTargetedSidecarsAudioAndArtworkAttach(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, counters := openCountingScanner(t, deploy, 0)
	cs := counters["films"]

	deploy.put("films", "Films/Silver Pine (2023)/Silver Pine (2023).mkv", nonBlankBytes(3, 4096))
	deploy.put("films", "Shows/Drift North/Season 01/Drift North S01E01.mkv", nonBlankBytes(4, 4096))
	runFullRequest(t, deploy, scanner)
	cs.reset()

	// Add text subtitle, external audio, local film poster & wide artwork, and show poster.
	deploy.put("films", "Films/Silver Pine (2023)/Silver Pine (2023).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"))
	deploy.put("films", "Films/Silver Pine (2023)/Silver Pine (2023).fra.ac3", nonBlankBytes(9, 2048))
	deploy.put("films", "Films/Silver Pine (2023)/poster.png", widePNG(30, 45))
	deploy.put("films", "Films/Silver Pine (2023)/fanart.png", widePNG(64, 36))
	deploy.put("films", "Shows/Drift North/poster.png", widePNG(30, 45))

	if err := collection.AddHints(context.Background(), pool, []collection.Hint{
		{Location: "films", Folder: "Films/Silver Pine (2023)"},
		{Location: "films", Folder: "Shows/Drift North"},
	}); err != nil {
		t.Fatal(err)
	}
	settleAllNow(t, pool)
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	for _, folder := range cs.listCalls() {
		if folder == "" {
			t.Fatalf("unexpected full-library List(\"\"): %v", cs.listCalls())
		}
	}

	if n := servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM side_files WHERE key = 'Films/Silver Pine (2023)/Silver Pine (2023).en.srt'`); n != 1 {
		t.Fatalf("expected .en.srt attached in side_files, got %d", n)
	}
	if n := servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM side_files WHERE key = 'Films/Silver Pine (2023)/Silver Pine (2023).fra.ac3'`); n != 1 {
		t.Fatalf("expected .fra.ac3 attached in side_files, got %d", n)
	}

	var picKey, wideKey string
	var wideW, wideH int
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(picture_key, ''), COALESCE(wide_key, ''), COALESCE(wide_width, 0), COALESCE(wide_height, 0)
		FROM items WHERE kind = 'film' AND name = 'Silver Pine'`).Scan(&picKey, &wideKey, &wideW, &wideH); err != nil {
		t.Fatal(err)
	}
	if picKey != "Films/Silver Pine (2023)/poster.png" {
		t.Fatalf("film picture_key = %q, want poster.png", picKey)
	}
	if wideKey != "Films/Silver Pine (2023)/fanart.png" || wideW != 64 || wideH != 36 {
		t.Fatalf("film wide = (%q, %dx%d), want (fanart.png, 64x36)", wideKey, wideW, wideH)
	}

	var showPic string
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(picture_key, '') FROM items WHERE kind = 'show' AND name = 'Drift North'`).Scan(&showPic); err != nil {
		t.Fatal(err)
	}
	if showPic != "Shows/Drift North/poster.png" {
		t.Fatalf("show picture_key = %q, want Shows/Drift North/poster.png", showPic)
	}
}

func TestTargetedStabilityDefersChangingFileAndCancelsEarly(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, counters := openCountingScanner(t, deploy, 0)
	scanner.StabilityBackoffs = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 30 * time.Second}
	cs := counters["films"]

	folder := "Films/Glass Harbor (2025)"
	key := folder + "/Glass Harbor (2025).mkv"
	deploy.put("films", key, nonBlankBytes(1, 2048))

	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: folder, NeedsStability: true,
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", folder)

	// First pass must record snapshot and defer (0 media_sources, 0 ReadRange).
	runScannerUntil(t, scanner, func() bool {
		var attempts int
		err := pool.QueryRow(context.Background(), "SELECT attempts FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&attempts)
		return err == nil && attempts == 1
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources"); n != 0 {
		t.Fatalf("unstable file committed on first observation: %d rows", n)
	}
	if len(cs.readRangeCalls()) != 0 {
		t.Fatalf("unstable file should not have been sampled: %v", cs.readRangeCalls())
	}

	// File changes before second check -> must defer again and increment attempts to 2.
	deploy.put("films", key, nonBlankBytes(1, 4096))
	runScannerUntil(t, scanner, func() bool {
		var attempts int
		err := pool.QueryRow(context.Background(), "SELECT attempts FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&attempts)
		return err == nil && attempts == 2
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources"); n != 0 {
		t.Fatalf("still-changing file committed: %d rows", n)
	}

	// Non-stability hint cancels the 30s backoff early and commits immediately.
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: folder, NeedsStability: false,
	}); err != nil {
		t.Fatal(err)
	}
	var attemptsAfter int
	var needsStab bool
	if err := pool.QueryRow(context.Background(), "SELECT attempts, needs_stability FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&attemptsAfter, &needsStab); err != nil {
		t.Fatal(err)
	}
	if attemptsAfter != 0 || needsStab {
		t.Fatalf("non-stability hint did not cancel backoff: attempts=%d needs_stability=%v", attemptsAfter, needsStab)
	}
	settleNow(t, pool, "films", folder)
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE store_key = $1", key); n != 1 {
		t.Fatalf("expected stable file committed, got %d rows", n)
	}
}

func TestTargetedHintsSurviveRestartAndDroppedNotifications(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	_, pool, _ := openCountingScanner(t, deploy, 0)

	deploy.put("films", "Films/Quiet Dune (2024)/Quiet Dune (2024).mkv", nonBlankBytes(5, 4096))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Quiet Dune (2024)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Quiet Dune (2024)")

	// Brand-new Scanner with Hub=nil (no LISTEN/NOTIFY at all) simulates a worker
	// restart where every notification was dropped.
	restarted, _, _ := openCountingScanner(t, deploy, 0)
	restarted.Hub = nil
	runScannerUntil(t, restarted, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Quiet Dune'"); n != 1 {
		t.Fatalf("hint did not survive restart / polling fallback: got %d films", n)
	}
}

func TestTargetedCoalescingAndMidScanHintPreservation(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, counters := openCountingScanner(t, deploy, 0)
	cs := counters["films"]

	folder := "Films/North Echo (2024)"
	deploy.put("films", folder+"/North Echo (2024).mkv", nonBlankBytes(7, 4096))

	// Repeated hints coalesce to one row with bounded settle_after.
	for range 5 {
		if err := collection.AddHint(context.Background(), pool, collection.Hint{
			Location: "films", Folder: folder,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints"); n != 1 {
		t.Fatalf("expected 1 coalesced hint row, got %d", n)
	}
	var firstSeen, settleAfter time.Time
	if err := pool.QueryRow(context.Background(), "SELECT first_seen_at, settle_after FROM scan_hints WHERE location = 'films' AND folder = $1", folder).Scan(&firstSeen, &settleAfter); err != nil {
		t.Fatal(err)
	}
	if settleAfter.After(firstSeen.Add(30*time.Second + time.Millisecond)) {
		t.Fatalf("settle_after (%v) exceeded first_seen_at + 30s (%v)", settleAfter, firstSeen.Add(30*time.Second))
	}

	// Pause a full scan mid-flight and insert a hint during the scan.
	inList := make(chan struct{}, 1)
	blockList := make(chan struct{})
	cs.inListCh = inList
	cs.blockListCh = blockList

	// First put an old hint before full scan starts.
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Old Hint (2020)",
	}); err != nil {
		t.Fatal(err)
	}
	// Backdate old hint slightly so it is unambiguously before full_scan.started_at.
	if _, err := pool.Exec(context.Background(), "UPDATE scan_hints SET last_seen_at = clock_timestamp() - interval '5 seconds' WHERE folder = 'Films/Old Hint (2020)'"); err != nil {
		t.Fatal(err)
	}

	q, err := collection.Request(context.Background(), pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner.Run(ctx)
	}()
	select {
	case <-inList:
	case <-time.After(10 * time.Second):
		t.Fatal("full scan did not reach List")
	}

	// Inject a hint while the full scan is running (last_seen_at >= started_at).
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: folder,
	}); err != nil {
		t.Fatal(err)
	}
	close(blockList)
	servertest.WaitUntil(t, "full scan to finish", func() bool {
		var state string
		_ = pool.QueryRow(context.Background(), "SELECT state FROM scans WHERE id = $1", q.ID).Scan(&state)
		return state == "finished"
	})
	cancel()
	<-done

	// Old hint deleted; mid-scan hint preserved!
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints WHERE folder = 'Films/Old Hint (2020)'"); n != 0 {
		t.Fatalf("old hint should have been cleared by full scan, got %d", n)
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints WHERE folder = $1", folder); n != 1 {
		t.Fatalf("mid-scan hint was lost when full scan finished: got %d", n)
	}
}

func TestTargetedDoesNotInterfereWithReconciliationAndTracksDeletedAdditions(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, _ := openCountingScanner(t, deploy, 0)

	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(1, 4096))
	deploy.put("films", "Films/Copper Bell (2021)/Copper Bell (2021).mkv", nonBlankBytes(2, 4096))
	runFullRequest(t, deploy, scanner)

	// Set up grace timer, loss baseline, and a waiting --gone scan.
	var amberID string
	if err := pool.QueryRow(context.Background(), "SELECT id::text FROM items WHERE name = 'Amber Compass'").Scan(&amberID); err != nil {
		t.Fatal(err)
	}
	graceTime := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	if _, err := pool.Exec(context.Background(), `INSERT INTO scan_pending_changes (item_id, first_seen_at, loss_started_at) VALUES ($1::uuid, $2, $2)`, amberID, graceTime); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE media_sources SET lost_since_request = true, lost_location = 'films' WHERE store_key LIKE '%Copper Bell%'`); err != nil {
		t.Fatal(err)
	}
	var lastScanEnded time.Time
	if err := pool.QueryRow(context.Background(), "SELECT max(ended_at) FROM scans WHERE state = 'finished'").Scan(&lastScanEnded); err != nil {
		t.Fatal(err)
	}
	beforeScans := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans")

	// Add a new film via targeted inspection while Amber Compass is missing from disk.
	deploy.put("films", "Films/New Horizon (2025)/New Horizon (2025).mkv", nonBlankBytes(8, 4096))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/New Horizon (2025)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/New Horizon (2025)")
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	// No new scan row, scheduled timer untouched, grace timer untouched, loss baseline untouched.
	if afterScans := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans"); afterScans != beforeScans {
		t.Fatalf("targeted inspection created scan rows: before=%d after=%d", beforeScans, afterScans)
	}
	var gotEnded time.Time
	if err := pool.QueryRow(context.Background(), "SELECT max(ended_at) FROM scans WHERE state = 'finished'").Scan(&gotEnded); err != nil {
		t.Fatal(err)
	}
	if !gotEnded.Equal(lastScanEnded) {
		t.Fatalf("scheduled timer base changed from %v to %v", lastScanEnded, gotEnded)
	}
	var gotFirst, gotLoss time.Time
	if err := pool.QueryRow(context.Background(), "SELECT first_seen_at, loss_started_at FROM scan_pending_changes WHERE item_id = $1::uuid", amberID).Scan(&gotFirst, &gotLoss); err != nil {
		t.Fatal(err)
	}
	if !gotFirst.Equal(graceTime) || !gotLoss.Equal(graceTime) {
		t.Fatalf("grace timer mutated: got (%v, %v), want (%v, %v)", gotFirst, gotLoss, graceTime, graceTime)
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE lost_since_request AND lost_location = 'films'"); n != 1 {
		t.Fatalf("loss baseline mutated: got %d rows", n)
	}

	// Verify waiting --gone confirmation is untouched by targeted inspection.
	if _, err := collection.Request(context.Background(), pool, []string{"films"}); err != nil {
		t.Fatal(err)
	}
	deploy.put("films", "Films/Velvet Ridge (2025)/Velvet Ridge (2025).mkv", nonBlankBytes(11, 4096))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Velvet Ridge (2025)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Velvet Ridge (2025)")
	// Calling inspect via a waiting scan: Scanner.Run will run the waiting scan,
	// so verify directly by checking gone stays intact on the waiting scan row.
	var gone []string
	if err := pool.QueryRow(context.Background(), "SELECT gone FROM scans WHERE state = 'waiting'").Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if len(gone) != 1 || gone[0] != "films" {
		t.Fatalf("waiting --gone changed: %v", gone)
	}
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'") == 0
	})

	// File added by targeted inspection and later deleted is treated by the next
	// full scan as hidden (not falsely held at missing.go:154).
	deploy.put("films", "Films/Slate Valley (2025)/Slate Valley (2025).mkv", nonBlankBytes(15, 4096))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Slate Valley (2025)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Slate Valley (2025)")
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})
	deploy.remove("films", "Films/Slate Valley (2025)/Slate Valley (2025).mkv")
	runFullRequest(t, deploy, scanner)
	var slateState string
	if err := pool.QueryRow(context.Background(), `SELECT state FROM media_sources WHERE store_key = 'Films/Slate Valley (2025)/Slate Valley (2025).mkv'`).Scan(&slateState); err != nil {
		t.Fatal(err)
	}
	if slateState != "hidden" {
		t.Fatalf("deleted targeted-added file state = %q, want hidden (not falsely held)", slateState)
	}
}

func TestTargetedMoveRenameAndAmbiguousIdentityDeferSafely(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	// Scheduled scans OFF.
	scanner, pool, _ := openCountingScanner(t, deploy, 0)

	origBytes := nonBlankBytes(33, 4096)
	deploy.put("films", "Films/Cedar Drift (2022)/Cedar Drift (2022).mkv", origBytes)
	deploy.put("films", "Films/Iron Crest (2023)/Iron Crest (2023).mkv", nonBlankBytes(44, 4096))
	runFullRequest(t, deploy, scanner)

	var cedarID string
	if err := pool.QueryRow(context.Background(), "SELECT id::text FROM items WHERE name = 'Cedar Drift'").Scan(&cedarID); err != nil {
		t.Fatal(err)
	}

	// Half-done move (copy to new name while old file still exists, scheduled scans off).
	deploy.put("films", "Films/Cedar Drift Renamed (2022)/Cedar Drift Renamed (2022).mkv", origBytes)
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Cedar Drift Renamed (2022)",
	}); err != nil {
		t.Fatal(err)
	}
	// Missing-namesake replacement (different bytes, same name+year, old file missing).
	deploy.remove("films", "Films/Iron Crest (2023)/Iron Crest (2023).mkv")
	deploy.put("films", "New/Iron Crest (2023)/Iron Crest (2023).mkv", nonBlankBytes(55, 5000))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "New/Iron Crest (2023)",
	}); err != nil {
		t.Fatal(err)
	}
	settleAllNow(t, pool)
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	// Neither creates a duplicate title nor hides/holds/renames anything.
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film'"); n != 2 {
		t.Fatalf("targeted move/replacement created duplicate title: got %d films, want 2", n)
	}
	var cedarName string
	if err := pool.QueryRow(context.Background(), "SELECT name FROM items WHERE id = $1::uuid", cedarID).Scan(&cedarName); err != nil {
		t.Fatal(err)
	}
	if cedarName != "Cedar Drift" {
		t.Fatalf("targeted half-done move renamed title to %q", cedarName)
	}

	// Finish the move and run full reconciliation: still 2 films, same ID.
	deploy.remove("films", "Films/Cedar Drift (2022)/Cedar Drift (2022).mkv")
	runFullRequest(t, deploy, scanner)
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND merged_into IS NULL"); n != 2 {
		t.Fatalf("after full reconciliation expected 2 films, got %d", n)
	}
	var gotKey string
	if err := pool.QueryRow(context.Background(), "SELECT store_key FROM media_sources WHERE item_id = $1::uuid AND state = 'present'", cedarID).Scan(&gotKey); err != nil {
		t.Fatalf("Cedar Drift lost its file/identity after move: %v", err)
	}
	if gotKey != "Films/Cedar Drift Renamed (2022)/Cedar Drift Renamed (2022).mkv" {
		t.Fatalf("unexpected moved key: %q", gotKey)
	}

	// Ambiguous content identity matching two distinct titles defers cleanly.
	var ironID string
	if err := pool.QueryRow(context.Background(), "SELECT id::text FROM items WHERE name = 'Iron Crest'").Scan(&ironID); err != nil {
		t.Fatal(err)
	}
	var cedarIdentity string
	if err := pool.QueryRow(context.Background(), "SELECT content_identity FROM media_sources WHERE item_id = $1::uuid AND state = 'present'", cedarID).Scan(&cedarIdentity); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state, finished_state, finished_location, changed_scan)
		VALUES ($1::uuid, $2::uuid, 'films', 'Films/Iron Crest (2023)/dup.mkv', 'e-dup', 'e-dup', 4096, $3, 'film|iron crest|2023|', 'present', 'present', 'films', 0)`,
		uuid.NewString(), ironID, cedarIdentity); err != nil {
		t.Fatal(err)
	}
	deploy.put("films", "Films/Ambiguous Copy (2024)/Ambiguous Copy (2024).mkv", origBytes)
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Ambiguous Copy (2024)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Ambiguous Copy (2024)")
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND merged_into IS NULL"); n != 2 {
		t.Fatalf("ambiguous identity created duplicate title: got %d films, want 2", n)
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE store_key = 'Films/Ambiguous Copy (2024)/Ambiguous Copy (2024).mkv'"); n != 0 {
		t.Fatalf("ambiguous identity should have deferred without inserting row, got %d", n)
	}
}

func TestTargetedPreservesChosenByHandAndIgnoresMissingOrUnreadableFolder(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner, pool, counters := openCountingScanner(t, deploy, 0)
	cs := counters["films"]

	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(1, 4096))
	runFullRequest(t, deploy, scanner)

	var itemID string
	if err := pool.QueryRow(context.Background(), "SELECT id::text FROM items WHERE name = 'Amber Compass'").Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO title_enrichment (item_id, provider, chosen_by_hand, manual_name, manual_year, local_name, local_year)
		VALUES ($1::uuid, 'tmdb', true, 'Handpicked Title', 2021, 'Amber Compass', 2022)`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE items SET name = 'Handpicked Title', year = 2021 WHERE id = $1::uuid`, itemID); err != nil {
		t.Fatal(err)
	}

	// Add local poster and replace video in place.
	deploy.put("films", "Films/Amber Compass (2022)/poster.png", widePNG(30, 45))
	deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(2, 6000))
	if err := collection.AddHint(context.Background(), pool, collection.Hint{
		Location: "films", Folder: "Films/Amber Compass (2022)",
	}); err != nil {
		t.Fatal(err)
	}
	settleNow(t, pool, "films", "Films/Amber Compass (2022)")
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})

	var name, pic string
	var year int
	var chosen bool
	if err := pool.QueryRow(context.Background(), `SELECT i.name, i.year, COALESCE(i.picture_key, ''), e.chosen_by_hand
		FROM items i JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, itemID).Scan(&name, &year, &pic, &chosen); err != nil {
		t.Fatal(err)
	}
	if name != "Handpicked Title" || year != 2021 || !chosen || pic != "Films/Amber Compass (2022)/poster.png" {
		t.Fatalf("chosen_by_hand mismatch: name=%q year=%d chosen=%v pic=%q", name, year, chosen, pic)
	}

	// Missing, unreadable, and unreachable folders change nothing cleanly.
	cs.listHook = func(folder string) ([]store.Object, []store.Skipped, error, bool) {
		switch folder {
		case "Films/Unreadable":
			return nil, []store.Skipped{{Key: folder, Kind: "unreadable"}}, nil, true
		case "Films/Unreachable":
			return nil, nil, errors.New("unreachable"), true
		default:
			return nil, nil, nil, false
		}
	}
	if err := collection.AddHints(context.Background(), pool, []collection.Hint{
		{Location: "films", Folder: "Films/Missing"},
		{Location: "films", Folder: "Films/Unreadable"},
		{Location: "films", Folder: "Films/Unreachable"},
	}); err != nil {
		t.Fatal(err)
	}
	settleAllNow(t, pool)
	runScannerUntil(t, scanner, func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
	})
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film'"); n != 1 {
		t.Fatalf("missing/unreadable/unreachable hints mutated catalogue: got %d films", n)
	}
}

func TestTargetedLargeBatchPromotionAndBoundedDrain(t *testing.T) {
	t.Run("scheduled on promotes to one scheduled catch-up scan", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.migrate()
		scanner, pool, _ := openCountingScanner(t, deploy, 15*time.Minute)

		deploy.put("films", "Films/Amber Compass (2022)/Amber Compass (2022).mkv", nonBlankBytes(1, 4096))
		runFullRequest(t, deploy, scanner)

		var hints []collection.Hint
		for i := range 101 {
			hints = append(hints, collection.Hint{Location: "films", Folder: fmt.Sprintf("Films/Batch_%03d", i)})
		}
		if err := collection.AddHints(context.Background(), pool, hints); err != nil {
			t.Fatal(err)
		}
		settleAllNow(t, pool)
		runScannerUntil(t, scanner, func() bool {
			return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'") == 1
		})
	})

	t.Run("scheduled off drains folder-by-folder with no full scan", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.migrate()
		scanner, pool, _ := openCountingScanner(t, deploy, 0)

		deploy.put("films", "Films/Batch_000/Batch_000 (2024).mkv", nonBlankBytes(3, 4096))
		var hints []collection.Hint
		for i := range 105 {
			hints = append(hints, collection.Hint{Location: "films", Folder: fmt.Sprintf("Films/Batch_%03d", i)})
		}
		if err := collection.AddHints(context.Background(), pool, hints); err != nil {
			t.Fatal(err)
		}
		settleAllNow(t, pool)
		runScannerUntil(t, scanner, func() bool {
			return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_hints") == 0
		})
		if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans"); n != 0 {
			t.Fatalf("expected NO full scan when scheduled scans are off, got %d scan rows", n)
		}
		if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM items WHERE kind = 'film' AND name = 'Batch 000'"); n != 1 {
			t.Fatalf("expected Batch 000 discovered during bounded drain, got %d", n)
		}
	})
}
