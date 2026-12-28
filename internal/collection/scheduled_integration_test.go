//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

func (deploy *rig) setConfig(line string) {
	key, _, _ := strings.Cut(line, "=")
	key = strings.TrimSpace(key)
	var kept []string
	for _, existing := range deploy.lines {
		ek, _, _ := strings.Cut(existing, "=")
		if strings.TrimSpace(ek) == key {
			continue
		}
		kept = append(kept, existing)
	}
	deploy.lines = append(kept, line)
}

func (deploy *rig) openConn(t *testing.T) *pgx.Conn {
	t.Helper()
	return servertest.Connect(t, deploy.db.Name)
}

func openTestPool(t *testing.T, deploy *rig) *collection.Scanner {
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
	var films []collection.Location
	for name, p := range deploy.places {
		if name == "made" {
			continue
		}
		films = append(films, collection.Location{Name: name, Files: reachableStore{Store: p.remote}})
	}
	return &collection.Scanner{
		Pool: pool, Locations: films, Worker: "test-worker", Out: io.Discard,
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
}

func runOneScheduled(t *testing.T, deploy *rig, scanner *collection.Scanner) int64 {
	t.Helper()
	conn := deploy.openConn(t)
	defer conn.Close(context.Background())
	var id int64
	if err := conn.QueryRow(context.Background(), "INSERT INTO scans (trigger) VALUES ('scheduled') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner.Run(ctx)
	}()
	servertest.WaitUntil(t, fmt.Sprintf("scheduled scan %d to finish", id), func() bool {
		c := deploy.openConn(t)
		defer c.Close(context.Background())
		var state string
		if err := c.QueryRow(context.Background(), "SELECT state FROM scans WHERE id = $1", id).Scan(&state); err != nil {
			return false
		}
		if state == "stopped" {
			t.Fatalf("scheduled scan %d stopped unexpectedly", id)
		}
		return state == "finished"
	})
	cancel()
	<-done
	return id
}

func TestScheduledScanDefaultIntervalAndOffConfig(t *testing.T) {
	t.Run("default enabled", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		out := worker.Out().String()
		if !strings.Contains(out, "scheduled scans enabled") || !strings.Contains(out, `"interval":"15m0s"`) || !strings.Contains(out, `"grace":"1h0m0s"`) {
			t.Fatalf("expected default scheduled scans enabled log with interval=15m0s and grace=1h0m0s, got:\n%s", out)
		}
	})

	t.Run("off disables scheduled scans", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.setConfig("scan.interval = off")
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		out := worker.Out().String()
		if !strings.Contains(out, "scheduled scans disabled") {
			t.Fatalf("expected scheduled scans disabled log, got:\n%s", out)
		}
		if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled'"); n != 0 {
			t.Fatalf("got %d scheduled scans with scan.interval = off; want 0", n)
		}
	})
}

func TestScheduledScanPicksUpNewYearlessFilmAndIsPlayableOnDisk(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.setConfig("scan.interval = 1s")
	deploy.migrate()
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)

	deploy.put("films", "Yearless Signal.mkv", smallFilm(t, ".mkv", "red"))

	servertest.WaitUntil(t, "scheduled scan lists and reads yearless film", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'") >= 1 &&
			servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM checked_sources WHERE reading_state = 'read' AND store_key = 'Yearless Signal.mkv'") == 1
	})
	listedFilms := listed(deploy.titles())
	count := 0
	for _, item := range listedFilms {
		if item.Kind == "film" && item.Name == "Yearless Signal" && item.Year == -1 {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("want 1 listed yearless film, got %d (%v)", count, listedFilms)
	}
}

func TestScheduledScanPicksUpNewFilmOnS3(t *testing.T) {
	deploy := newRig(t)
	deploy.objects("films", "seaweedfs")
	deploy.setConfig("scan.interval = 1s")
	deploy.migrate()
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)

	deploy.put("films", "Harbor Dawn.mkv", smallFilm(t, ".mkv", "blue"))

	servertest.WaitUntil(t, "scheduled scan lists and reads yearless S3 film", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'") >= 1 &&
			servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM checked_sources WHERE reading_state = 'read' AND store_key = 'Harbor Dawn.mkv'") == 1
	})
}

func TestMultipleWorkersProduceOneScheduledScanPerInterval(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.setConfig("scan.interval = 30s")
	deploy.migrate()

	first := deploy.worker()
	second := deploy.worker()
	// Wait until the first scheduled scan completes, then confirm a second
	// scheduled scan was not queued simultaneously for the same interval.
	servertest.WaitUntil(t, "first scheduled scan to finish", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'") >= 1
	})
	if running := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'running'"); running != 0 {
		t.Errorf("got %d concurrent running scheduled scans", running)
	}
	if finished := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled' AND state = 'finished'"); finished != 1 {
		t.Errorf("got %d finished scheduled scans for one interval, want 1", finished)
	}
	// Check across scanners racing directly on the advisory lock.
	conn := deploy.openConn(t)
	defer conn.Close(context.Background())
	var lastEnd time.Time
	if err := conn.QueryRow(context.Background(), "SELECT max(ended_at) FROM scans").Scan(&lastEnd); err != nil {
		t.Fatal(err)
	}
	// Stop both workers before backdating so neither races to queue the scan,
	// and clear any scan left waiting or running by the stopped workers.
	first.Kill()
	second.Kill()
	servertest.RunSQL(t, deploy.db.Name, "DELETE FROM scans WHERE state IN ('waiting', 'running')")
	// Backdate last end beyond the interval and race 3 scanners concurrently.
	servertest.RunSQL(t, deploy.db.Name, "UPDATE scans SET ended_at = now() - interval '10 seconds'")
	before := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled'")
	// Use a dedicated pool with 3 goroutines calling QueueScheduled directly.
	scanner := openTestPool(t, deploy)
	scanner.Interval = 5 * time.Second
	var wg sync.WaitGroup
	var queuedCount int
	var mu sync.Mutex
	start := make(chan struct{})
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			queued, _, err := collection.QueueScheduled(context.Background(), scanner.Pool, 5*time.Second)
			if err != nil {
				t.Errorf("queueScheduled: %v", err)
				return
			}
			if queued {
				mu.Lock()
				queuedCount++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	if queuedCount != 1 {
		t.Fatalf("expected exactly 1 scheduled scan queued across 3 racing workers, got %d", queuedCount)
	}
	after := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled'")
	if after != before+1 {
		t.Fatalf("expected scheduled scan count %d, got %d", before+1, after)
	}
}

func TestGradualLossAcrossScheduledScansHoldsRest(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	for i := 1; i <= 10; i++ {
		key := fmt.Sprintf("Grad %02d (2001).mkv", i)
		deploy.put("films", key, content(key, 2048))
	}
	deploy.migrate()
	scanner := openTestPool(t, deploy)
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	// Remove 4 films (40% <= 50%): scheduled scan #1 hides them.
	for i := 1; i <= 4; i++ {
		deploy.remove("films", fmt.Sprintf("Grad %02d (2001).mkv", i))
	}
	runOneScheduled(t, deploy, scanner)
	if hidden := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'hidden' AND lost_since_request"); hidden != 4 {
		t.Fatalf("after 4 removed: hidden lost_since_request=%d, want 4", hidden)
	}

	// Remove 2 more films (cumulative 6/10 = 60% > 50%): scheduled scan #2 holds them!
	for i := 5; i <= 6; i++ {
		deploy.remove("films", fmt.Sprintf("Grad %02d (2001).mkv", i))
	}
	scan2 := runOneScheduled(t, deploy, scanner)
	if held := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'held'"); held != 2 {
		t.Fatalf("after 6 removed across 2 scheduled scans: held=%d, want 2", held)
	}
	if hidden := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'hidden'"); hidden != 4 {
		t.Fatalf("after 6 removed across 2 scheduled scans: hidden=%d, want 4", hidden)
	}
	notes := strings.Join(deploy.reportNotes(scan2), "\n")
	if !strings.Contains(notes, "2 of 10 files of location films are not found in any location (4 more were already hidden since the last requested scan, 6 of 10 lost in all).") {
		t.Fatalf("report missing gradual loss explanation:\n%s", notes)
	}

	// Remove 1 more (7/10): still held!
	deploy.remove("films", "Grad 07 (2001).mkv")
	runOneScheduled(t, deploy, scanner)
	if held := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'held'"); held != 3 {
		t.Fatalf("after 7 removed: held=%d, want 3", held)
	}

	// Operator confirms gone with scan request --gone films.
	reqID := deploy.requestScan("films")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scanner.Run(ctx) }()
	servertest.WaitUntil(t, "request --gone scan to finish", func() bool {
		return servertest.CountRows(t, deploy.db.Name, fmt.Sprintf("SELECT count(*) FROM scans WHERE id = %d AND state = 'finished'", reqID)) == 1
	})
	cancel()
	<-done
	if held := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'held'"); held != 0 {
		t.Fatalf("after --gone films: held=%d, want 0", held)
	}
	if tracked := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE lost_since_request"); tracked != 0 {
		t.Fatalf("after request scan: lost_since_request=%d, want 0", tracked)
	}
}

func TestScheduledScanHalfDoneMoveRenameAndSwapRespectGrace(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Show One (2001)/Season 01/Show One - S01E01.mkv", content("show-a-e1", 2048))
	deploy.put("films", "Show Two (2002)/Season 01/Show Two - S01E01.mkv", content("show-b-e1", 2048))
	deploy.put("films", "Twin Film (2005) {tmdb-555}.mkv", content("twin-v1", 2048))
	deploy.put("films", "Twin Film (2005) 4K {tmdb-555}.mkv", content("twin-v2", 3072))
	deploy.migrate()

	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	var showOneID, showTwoID, twinID string
	for _, r := range deploy.titles() {
		switch {
		case r.Kind == "show" && r.Name == "Show One":
			showOneID = r.ID
		case r.Kind == "show" && r.Name == "Show Two":
			showTwoID = r.ID
		case r.Kind == "film" && r.Name == "Twin Film":
			twinID = r.ID
		}
	}
	if showOneID == "" || showTwoID == "" || twinID == "" {
		t.Fatalf("missing initial titles: showOne=%q showTwo=%q twin=%q", showOneID, showTwoID, twinID)
	}
	initialTwinRows := 0
	for _, f := range deploy.files() {
		if f.ItemID == twinID && f.State == "present" {
			initialTwinRows++
		}
	}
	if initialTwinRows != 2 {
		t.Fatalf("expected Twin Film to start with 2 versions, got %d", initialTwinRows)
	}
	// Seed watch history (places) for Twin Film and verify it stays intact.
	const profileID = "11111111-1111-1111-1111-111111111111"
	servertest.RunSQL(t, deploy.db.Name, "INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 123456)", profileID, twinID)

	// Half-done rename of Twin Film (only version 1 renamed), mid-swap of Show One and Show Two,
	// and a brand new film elsewhere.
	deploy.rename("films", "Twin Film (2005) {tmdb-555}.mkv", "Twin Renamed (2005) {tmdb-555}.mkv")
	deploy.rename("films", "Show One (2001)/Season 01/Show One - S01E01.mkv", "tmp/Show One - S01E01.mkv")
	deploy.rename("films", "Show Two (2002)/Season 01/Show Two - S01E01.mkv", "Show One (2001)/Season 01/Show One - S01E01.mkv")
	deploy.put("films", "Fresh Arrival (2024).mkv", content("fresh", 2048))

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	scanner := openTestPool(t, deploy)
	scanner.Grace = 60 * time.Minute
	scanner.Now = func() time.Time { return now }
	runOneScheduled(t, deploy, scanner)

	// Within grace: no joins, no splits, no renames; Fresh Arrival appears immediately.
	byID := map[string]titleRow{}
	foundFresh := false
	for _, r := range deploy.titles() {
		byID[r.ID] = r
		if r.Kind == "film" && r.Name == "Fresh Arrival" && !r.Hidden && r.MergedInto == "" {
			foundFresh = true
		}
	}
	if !foundFresh {
		t.Fatal("Fresh Arrival did not appear immediately during mid-swap scheduled scan")
	}
	if byID[twinID].Name != "Twin Film" {
		t.Fatalf("Twin Film renamed within grace: got %q", byID[twinID].Name)
	}
	twinRows := 0
	for _, f := range deploy.files() {
		if f.ItemID == twinID && f.State == "present" {
			twinRows++
		}
	}
	if twinRows != 2 {
		t.Fatalf("Twin Film versions split within grace: got %d present rows, want 2", twinRows)
	}
	if byID[showOneID].MergedInto != "" || byID[showTwoID].MergedInto != "" {
		t.Fatalf("shows joined during mid-swap: one=%q two=%q", byID[showOneID].MergedInto, byID[showTwoID].MergedInto)
	}
	if byID[showOneID].Name != "Show One" || byID[showTwoID].Name != "Show Two" {
		t.Fatalf("shows renamed during mid-swap: one=%q two=%q", byID[showOneID].Name, byID[showTwoID].Name)
	}

	// Finish the rename of Twin Film's 4K version and advance past grace.
	deploy.rename("films", "Twin Film (2005) 4K {tmdb-555}.mkv", "Twin Renamed (2005) 4K {tmdb-555}.mkv")
	now = now.Add(61 * time.Minute)
	runOneScheduled(t, deploy, scanner)

	for _, r := range deploy.titles() {
		if r.ID == twinID && r.Name != "Twin Renamed" {
			t.Fatalf("Twin Film did not rename after grace expired: got %q", r.Name)
		}
	}
	twinRows = 0
	for _, f := range deploy.files() {
		if f.ItemID == twinID && f.State == "present" {
			twinRows++
		}
	}
	if twinRows != 2 {
		t.Fatalf("Twin Film versions did not stay together after grace: got %d rows, want 2", twinRows)
	}
	if pos := servertest.CountRows(t, deploy.db.Name, fmt.Sprintf("SELECT count(*) FROM places WHERE profile_id = '%s'::uuid AND title_id = '%s'::uuid AND position_ms = 123456", profileID, twinID)); pos != 1 {
		t.Fatalf("Twin Film watch history did not stay intact (count=%d)", pos)
	}
}

func TestScheduledScanPreservesWaitingGoneConfirmationAndReportAcrossQuietScans(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	for i := 1; i <= 10; i++ {
		key := fmt.Sprintf("Keep %02d (2001).mkv", i)
		deploy.put("films", key, content(key, 2048))
	}
	deploy.migrate()
	scanner := openTestPool(t, deploy)
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	// Remove 6 films and hold them with a scheduled scan.
	for i := 1; i <= 6; i++ {
		deploy.remove("films", fmt.Sprintf("Keep %02d (2001).mkv", i))
	}
	heldScan := runOneScheduled(t, deploy, scanner)
	if held := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'held'"); held != 6 {
		t.Fatalf("expected 6 held files, got %d", held)
	}

	// Run 12 quiet scheduled scans (exceeding reportsKept = 10).
	for range 12 {
		runOneScheduled(t, deploy, scanner)
	}
	report := strings.Join(deploy.report(), "\n")
	if !strings.Contains(report, fmt.Sprintf("Scan %d finished:", heldScan)) || !strings.Contains(report, "Held Keep 01 (2001).mkv") {
		t.Fatalf("quiet scheduled scans buried held scan %d:\n%s", heldScan, report)
	}
	if !regexp.MustCompile(`Latest scheduled scan [0-9]+ finished at .+ with no changes \(6 held\)\.`).MatchString(report) {
		t.Fatalf("missing quiet scheduled scan notice in report:\n%s", report)
	}

	// Queue an operator --gone confirmation and verify scheduled queueing does not drop it.
	if code, out := deploy.request("films"); code != 0 {
		t.Fatalf("scan request --gone films exited %d:\n%s", code, out)
	}
	servertest.RunSQL(t, deploy.db.Name, "UPDATE scans SET ended_at = now() - interval '1 hour' WHERE state = 'finished'")
	queued, _, err := collection.QueueScheduled(context.Background(), scanner.Pool, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if queued {
		t.Fatal("scheduled scan queued on top of waiting operator confirmation")
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'request' AND gone = '{films}'"); n != 1 {
		t.Fatalf("operator waiting confirmation was modified or dropped (count=%d)", n)
	}
}

func TestUnresponsiveLocationChangesNothingOnScheduledScan(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("Safe %02d (2001).mkv", i)
		deploy.put("films", key, content(key, 2048))
	}
	deploy.migrate()
	scanner := openTestPool(t, deploy)
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	// Replace store with an unreachable store to simulate an unanswered location.
	scanner.Locations = []collection.Location{{Name: "films", Files: unreachableStore{}}}
	scanID := runOneScheduled(t, deploy, scanner)
	if present := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'present'"); present != 3 {
		t.Fatalf("expected all 3 files still present, got %d", present)
	}
	if !strings.Contains(strings.Join(deploy.reportNotes(scanID), "\n"), "Location films did not answer, so nothing in it changed") {
		t.Fatalf("expected unanswered line in scan %d notes: %v", scanID, deploy.reportNotes(scanID))
	}
}

type reachableStore struct {
	store.Store
}

func (reachableStore) Check(context.Context) string { return "" }

type unreachableStore struct {
	store.Store
}

func (unreachableStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, store.ErrUnreachable
}

func (unreachableStore) Check(context.Context) string { return "storage unreachable" }

func runOneWithTrigger(t *testing.T, deploy *rig, scanner *collection.Scanner, trigger string) int64 {
	t.Helper()
	conn := deploy.openConn(t)
	defer conn.Close(context.Background())
	var id int64
	if err := conn.QueryRow(context.Background(), "INSERT INTO scans (trigger) VALUES ($1) RETURNING id", trigger).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner.Run(ctx)
	}()
	servertest.WaitUntil(t, fmt.Sprintf("%s scan %d to finish", trigger, id), func() bool {
		c := deploy.openConn(t)
		defer c.Close(context.Background())
		var state string
		if err := c.QueryRow(context.Background(), "SELECT state FROM scans WHERE id = $1", id).Scan(&state); err != nil {
			return false
		}
		if state == "stopped" {
			t.Fatalf("%s scan %d stopped unexpectedly", trigger, id)
		}
		return state == "finished"
	})
	cancel()
	<-done
	return id
}

func TestScheduledScanSkippedConflictingIDFilesStayListedAndSettleAfterGrace(t *testing.T) {
	t.Run("rename to new name and ID", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.put("films", "Copper Kettle (2001) {tmdb-111}.mkv", content("copper", 2048))
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		worker.Kill()

		deploy.rename("films", "Copper Kettle (2001) {tmdb-111}.mkv", "Iron Meadow (2002) {tmdb-222}.mkv")
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		scanner := openTestPool(t, deploy)
		scanner.Grace = 60 * time.Minute
		scanner.Now = func() time.Time { return now }

		// Within grace: Copper Kettle stays listed and present (not hidden).
		runOneScheduled(t, deploy, scanner)
		if hidden := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'hidden'"); hidden != 0 {
			t.Fatalf("old film was hidden within grace: hidden=%d", hidden)
		}
		if listedCount := len(listed(deploy.titles())); listedCount != 1 {
			t.Fatalf("expected 1 listed film within grace, got %d (%v)", listedCount, listed(deploy.titles()))
		}

		// After grace expires: Iron Meadow appears and Copper Kettle is hidden as covered.
		now = now.Add(61 * time.Minute)
		runOneScheduled(t, deploy, scanner)
		foundIron := false
		for _, item := range listed(deploy.titles()) {
			if item.Kind == "film" && item.Name == "Iron Meadow" && item.Year == 2002 && item.TMDB == "222" {
				foundIron = true
			}
		}
		if !foundIron {
			t.Fatalf("Iron Meadow did not appear after grace expired: %v", listed(deploy.titles()))
		}
	})

	t.Run("midway ID-tagged name swap hides neither film", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.put("films", "Alpha Harbor (2001) {tmdb-111}.mkv", content("alpha-swap", 2048))
		deploy.put("films", "Beta Harbor (2002) {tmdb-222}.mkv", content("beta-swap", 3072))
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		worker.Kill()

		deploy.rename("films", "Alpha Harbor (2001) {tmdb-111}.mkv", "swap-tmp.mkv")
		deploy.rename("films", "Beta Harbor (2002) {tmdb-222}.mkv", "Alpha Harbor (2001) {tmdb-111}.mkv")
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		scanner := openTestPool(t, deploy)
		scanner.Grace = 60 * time.Minute
		scanner.Now = func() time.Time { return now }

		runOneScheduled(t, deploy, scanner)
		if hidden := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'hidden'"); hidden != 0 {
			t.Fatalf("mid-swap ID-tagged scan hid a film: hidden=%d", hidden)
		}
		if listedCount := len(listed(deploy.titles())); listedCount != 2 {
			t.Fatalf("expected both films still listed mid-swap, got %d (%v)", listedCount, listed(deploy.titles()))
		}
		if report := strings.Join(deploy.report(), "\n"); strings.Contains(report, "--gone") {
			t.Fatalf("mid-swap scan report suggested --gone for deferred row:\n%s", report)
		}
	})

	t.Run("bulk rename of all films does not hide them on scan 1", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		for i := 1; i <= 5; i++ {
			deploy.put("films", fmt.Sprintf("Old Film %d (%d) {tmdb-%d}.mkv", i, 2000+i, 100+i), content(fmt.Sprintf("bulk-%d", i), 2048))
		}
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		worker.Kill()

		for i := 1; i <= 5; i++ {
			deploy.rename("films", fmt.Sprintf("Old Film %d (%d) {tmdb-%d}.mkv", i, 2000+i, 100+i), fmt.Sprintf("New Film %d (%d) {tmdb-%d}.mkv", i, 2010+i, 200+i))
		}
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		scanner := openTestPool(t, deploy)
		scanner.Grace = 60 * time.Minute
		scanner.Now = func() time.Time { return now }

		runOneScheduled(t, deploy, scanner)
		if hidden := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'hidden'"); hidden != 0 {
			t.Fatalf("bulk rename hid %d films on scan 1; want 0", hidden)
		}
		if listedCount := len(listed(deploy.titles())); listedCount != 5 {
			t.Fatalf("expected all 5 films listed on scan 1, got %d", listedCount)
		}
	})

	t.Run("new copy under another ID appears after grace window", func(t *testing.T) {
		deploy := newRig(t)
		deploy.disk("films")
		deploy.put("films", "Original Copy (2001) {tmdb-111}.mkv", content("dup-copy", 2048))
		deploy.migrate()
		worker := deploy.worker()
		deploy.awaitFinished(worker, 1)
		worker.Kill()

		deploy.copyKey("films", "Original Copy (2001) {tmdb-111}.mkv", "films", "Other Copy (2002) {tmdb-222}.mkv")
		now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		scanner := openTestPool(t, deploy)
		scanner.Grace = 60 * time.Minute
		scanner.Now = func() time.Time { return now }

		runOneScheduled(t, deploy, scanner)
		if listedCount := len(listed(deploy.titles())); listedCount != 1 {
			t.Fatalf("expected copy deferred within grace, got %d listed", listedCount)
		}
		now = now.Add(61 * time.Minute)
		runOneScheduled(t, deploy, scanner)
		if listedCount := len(listed(deploy.titles())); listedCount != 2 {
			t.Fatalf("expected new copy listed after grace expired, got %d listed (%v)", listedCount, listed(deploy.titles()))
		}
	})
}

func TestStandingUnansweredLocationDoesNotBuryEarlierReport(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("other")
	for i := 1; i <= 3; i++ {
		deploy.put("films", fmt.Sprintf("Keep %02d (2001).mkv", i), content(fmt.Sprintf("keep-st-%d", i), 2048))
	}
	deploy.put("other", "Other Film (2001).mkv", content("other-st", 2048))
	deploy.migrate()
	scanner := openTestPool(t, deploy)
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	// Make "other" unreachable before hiding one film in "films".
	scanner.Locations = []collection.Location{
		{Name: "films", Files: reachableStore{Store: deploy.places["films"].remote}},
		{Name: "other", Files: unreachableStore{}},
	}
	deploy.remove("films", "Keep 01 (2001).mkv")
	runOneScheduled(t, deploy, scanner)

	// Run 12 more scheduled scans with "other" still unanswered and no new changes.
	for range 12 {
		runOneScheduled(t, deploy, scanner)
	}
	report := strings.Join(deploy.report(), "\n")
	if !strings.Contains(report, "Hidden Keep 01 (2001).mkv in location films") {
		t.Fatalf("standing unanswered location buried earlier Hidden line:\n%s", report)
	}
}

func TestScanRequestMergedIntoWaitingScanPromotesTrigger(t *testing.T) {
	for _, initial := range []string{"check", "scheduled"} {
		t.Run(initial, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			for i := 1; i <= 10; i++ {
				key := fmt.Sprintf("Promo %02d (2001).mkv", i)
				deploy.put("films", key, content(key, 2048))
			}
			deploy.migrate()
			scanner := openTestPool(t, deploy)
			worker := deploy.worker()
			deploy.awaitFinished(worker, 1)
			worker.Kill()

			// Hide 4 films on a scheduled scan, then delete 2 more so they are held (6/10).
			for i := 1; i <= 4; i++ {
				deploy.remove("films", fmt.Sprintf("Promo %02d (2001).mkv", i))
			}
			runOneScheduled(t, deploy, scanner)
			for i := 5; i <= 6; i++ {
				deploy.remove("films", fmt.Sprintf("Promo %02d (2001).mkv", i))
			}
			runOneScheduled(t, deploy, scanner)

			// Queue a waiting check/scheduled scan, then merge scan request --gone films into it.
			servertest.RunSQL(t, deploy.db.Name, "INSERT INTO scans (trigger) VALUES ($1)", initial)
			if code, out := deploy.request("films"); code != 0 {
				t.Fatalf("scan request --gone films exited %d:\n%s", code, out)
			}
			if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE state = 'waiting' AND trigger = 'request' AND gone = '{films}'"); n != 1 {
				t.Fatalf("merged waiting scan was not promoted to request (count=%d)", n)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); scanner.Run(ctx) }()
			servertest.WaitUntil(t, "promoted request scan to finish", func() bool {
				return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE state IN ('waiting', 'running')") == 0
			})
			cancel()
			<-done

			// Next single loss must be hidden (1 of 4), NOT held (7 of 10).
			deploy.remove("films", "Promo 07 (2001).mkv")
			runOneScheduled(t, deploy, scanner)
			if held := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM media_sources WHERE state = 'held'"); held != 0 {
				t.Fatalf("next single loss after promoted request --gone was held (%d); want 0", held)
			}
		})
	}
}

func TestNonScheduledScanClearsStaleGraceTimers(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Timer Base (2001).mkv", content("timer-base", 2048))
	deploy.migrate()
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	var itemID string
	for _, r := range deploy.titles() {
		if r.Kind == "film" && r.Name == "Timer Base" {
			itemID = r.ID
		}
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	scanner := openTestPool(t, deploy)
	scanner.Grace = 60 * time.Minute
	scanner.Now = func() time.Time { return now }

	// First rename is held by scheduled scan at t=0.
	deploy.rename("films", "Timer Base (2001).mkv", "Timer Mid (2001).mkv")
	runOneScheduled(t, deploy, scanner)
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_pending_changes"); n != 1 {
		t.Fatalf("expected 1 pending timer, got %d", n)
	}

	// A check scan at t=46m applies the change and must clear the timer.
	now = now.Add(46 * time.Minute)
	runOneWithTrigger(t, deploy, scanner, "check")
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_pending_changes"); n != 0 {
		t.Fatalf("check scan left %d stale grace timers behind; want 0", n)
	}

	// A second rename seen at t=61m must wait a full 60m grace window (not settle at once).
	deploy.rename("films", "Timer Mid (2001).mkv", "Timer Final (2001).mkv")
	now = now.Add(15 * time.Minute)
	runOneScheduled(t, deploy, scanner)
	for _, r := range deploy.titles() {
		if r.ID == itemID && r.Name != "Timer Mid" {
			t.Fatalf("second rename did not wait full grace window after check scan: got %q", r.Name)
		}
	}
}

func TestStoppedScanIsRetiredAfterQuietFinishedScanAndNotCountedChanged(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Stable (2001).mkv", content("stable-stop", 2048))
	deploy.migrate()
	scanner := openTestPool(t, deploy)
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	// Insert a stopped scan row (as scanner.stop does) with changed = false.
	servertest.RunSQL(t, deploy.db.Name, `INSERT INTO scans (trigger, state, started_at, ended_at, cause, changed)
		VALUES ('scheduled', 'stopped', now() - interval '2 minutes', now() - interval '1 minute', 'the database refused a statement', false)`)
	reportBefore := strings.Join(deploy.report(), "\n")
	if !strings.Contains(reportBefore, "stopped: the database refused a statement") {
		t.Fatalf("expected stopped scan visible before recovery:\n%s", reportBefore)
	}

	// One quiet finished scheduled scan retires the stopped scan from the report.
	runOneScheduled(t, deploy, scanner)
	reportAfter := strings.Join(deploy.report(), "\n")
	if strings.Contains(reportAfter, "stopped: the database refused a statement") {
		t.Fatalf("stopped scan was not retired by subsequent quiet finished scan:\n%s", reportAfter)
	}
}

func TestTwoWorkersForcedAtQueueScheduledAdvisoryLock(t *testing.T) {
	const triggerLock = 730309
	const scheduledLock = 730301
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	scanner := openTestPool(t, deploy)

	servertest.RunSQL(t, deploy.db.Name, fmt.Sprintf(`
CREATE FUNCTION hold_scheduled_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_advisory_lock(%d);
  PERFORM pg_advisory_unlock(%d);
  RETURN NEW;
END $$;
CREATE TRIGGER hold_scheduled_insert BEFORE INSERT ON scans FOR EACH ROW WHEN (NEW.trigger = 'scheduled') EXECUTE FUNCTION hold_scheduled_insert();`, triggerLock, triggerLock))
	t.Cleanup(func() {
		servertest.RunSQL(t, deploy.db.Name, "DROP TRIGGER IF EXISTS hold_scheduled_insert ON scans; DROP FUNCTION IF EXISTS hold_scheduled_insert();")
	})

	holder := deploy.openConn(t)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_lock($1)", triggerLock); err != nil {
		t.Fatal(err)
	}

	results := make(chan bool, 2)
	errs := make(chan error, 2)
	// Start worker 1 first so it enters the BEFORE INSERT trigger holding scheduledLock.
	go func() {
		q, _, err := collection.QueueScheduled(context.Background(), scanner.Pool, time.Second)
		errs <- err
		results <- q
	}()
	servertest.WaitUntil(t, "first worker paused inside insert trigger", func() bool {
		return servertest.CountRows(t, deploy.db.Name, fmt.Sprintf("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = %d AND NOT granted", triggerLock)) == 1
	})

	// Start worker 2: it must block specifically on scheduledScanLock (730301).
	go func() {
		q, _, err := collection.QueueScheduled(context.Background(), scanner.Pool, time.Second)
		errs <- err
		results <- q
	}()
	servertest.WaitUntil(t, "second worker blocked on queueScheduled advisory lock", func() bool {
		return servertest.CountRows(t, deploy.db.Name, fmt.Sprintf("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = %d AND NOT granted", scheduledLock)) == 1
	})

	if _, err := holder.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", triggerLock); err != nil {
		t.Fatal(err)
	}
	queued := 0
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if <-results {
			queued++
		}
	}
	if queued != 1 {
		t.Fatalf("expected exactly 1 scheduled scan queued, got %d", queued)
	}
	if n := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE trigger = 'scheduled'"); n != 1 {
		t.Fatalf("expected 1 scheduled scan row, got %d", n)
	}
}

func TestDeferredFilmWithNewFileInOwnFolderStaysOneTitle(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	const oldKey = "Alpha Harbor (2001)/Alpha Harbor (2001) {tmdb-111}.mkv"
	const movedKey = "Beta Harbor (2002) {tmdb-222}.mkv"
	const newKey = "Alpha Harbor (2001)/Alpha Harbor (2001).mkv"
	deploy.put("films", oldKey, content("own-old", 2048))
	deploy.migrate()
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	var origID string
	for _, r := range deploy.titles() {
		if r.Kind == "film" && r.Name == "Alpha Harbor" {
			origID = r.ID
		}
	}
	if origID == "" {
		t.Fatal("initial Alpha Harbor title not found")
	}
	const profileID = "22222222-2222-2222-2222-222222222222"
	servertest.RunSQL(t, deploy.db.Name, "INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 654321)", profileID, origID)

	// Move mislabeled file out under its real name/ID and put the right file in Alpha Harbor's own folder.
	deploy.rename("films", oldKey, movedKey)
	deploy.put("films", newKey, content("own-new", 3072))

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	scanner := openTestPool(t, deploy)
	scanner.Grace = 60 * time.Minute
	scanner.Now = func() time.Time { return now }

	// Within grace: still one Alpha Harbor title (holding both rows until grace expires).
	runOneScheduled(t, deploy, scanner)
	alphaCount := 0
	for _, r := range listed(deploy.titles()) {
		if r.Kind == "film" && r.Name == "Alpha Harbor" {
			alphaCount++
		}
	}
	if alphaCount != 1 {
		t.Fatalf("expected 1 Alpha Harbor title within grace, got %d (%v)", alphaCount, listed(deploy.titles()))
	}

	// After grace expires: original Alpha Harbor stays listed with its saved position and new file.
	now = now.Add(61 * time.Minute)
	runOneScheduled(t, deploy, scanner)
	foundOrig := false
	alphaCount = 0
	for _, r := range listed(deploy.titles()) {
		if r.Kind == "film" && r.Name == "Alpha Harbor" {
			alphaCount++
			if r.ID == origID {
				foundOrig = true
			}
		}
	}
	if alphaCount != 1 || !foundOrig {
		t.Fatalf("expected original Alpha Harbor (%s) as sole listed copy after grace, got count=%d foundOrig=%v (%v)",
			origID, alphaCount, foundOrig, listed(deploy.titles()))
	}
}

func TestDeferredFilmWithReplacementOutsideOwnFolderJoinsAfterGraceOrRequest(t *testing.T) {
	for _, settleBy := range []string{"scheduled", "request"} {
		t.Run(settleBy, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			const oldKey = "Alpha Harbor (2001)/Alpha Harbor (2001) {tmdb-111}.mkv"
			const movedKey = "Beta Harbor (2002) {tmdb-222}.mkv"
			const newKey = "Alpha Harbor (2001).mkv"
			deploy.put("films", oldKey, content("rep-old", 2048))
			deploy.migrate()
			worker := deploy.worker()
			deploy.awaitFinished(worker, 1)
			worker.Kill()

			var origID string
			for _, r := range deploy.titles() {
				if r.Kind == "film" && r.Name == "Alpha Harbor" {
					origID = r.ID
				}
			}
			if origID == "" {
				t.Fatal("initial Alpha Harbor title not found")
			}
			const profileID = "33333333-3333-3333-3333-333333333333"
			servertest.RunSQL(t, deploy.db.Name, "INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, $2::uuid, 777777)", profileID, origID)

			deploy.rename("films", oldKey, movedKey)
			deploy.put("films", newKey, content("rep-new", 3072))

			now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			scanner := openTestPool(t, deploy)
			scanner.Grace = 60 * time.Minute
			scanner.Now = func() time.Time { return now }

			// First scheduled scan sees both: Beta Harbor deferred, Alpha Harbor (root) listed as a second title while old file waits.
			runOneScheduled(t, deploy, scanner)
			var origHidden bool
			for _, r := range deploy.titles() {
				if r.ID == origID {
					origHidden = r.Hidden
				}
			}
			if origHidden {
				t.Fatal("original Alpha Harbor was hidden during grace wait")
			}

			if settleBy == "scheduled" {
				now = now.Add(61 * time.Minute)
				runOneScheduled(t, deploy, scanner)
			} else {
				now = now.Add(15 * time.Minute)
				runOneWithTrigger(t, deploy, scanner, "request")
			}

			// After grace expires (or requested scan runs): replacement joins into original Alpha Harbor (keeping saved position).
			var listedAlphas []titleRow
			for _, r := range listed(deploy.titles()) {
				if r.Kind == "film" && r.Name == "Alpha Harbor" {
					listedAlphas = append(listedAlphas, r)
				}
			}
			if len(listedAlphas) != 1 || listedAlphas[0].ID != origID {
				t.Fatalf("after %s settle: expected sole Alpha Harbor %s, got %v", settleBy, origID, listedAlphas)
			}
			if got := servertest.CountRows(t, deploy.db.Name, fmt.Sprintf("SELECT count(*) FROM media_sources WHERE item_id = '%s'::uuid AND store_key = '%s' AND state = 'present'", origID, newKey)); got != 1 {
				t.Fatalf("after %s settle: replacement file not attached to original Alpha Harbor %s", settleBy, origID)
			}
		})
	}
}

func TestCoexistingNamesakeNotJoinedAfterUnrelatedPendingChange(t *testing.T) {
	for _, settleBy := range []string{"scheduled", "request"} {
		t.Run(settleBy, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			deploy.put("films", "Alpha Harbor (2001).mkv", content("coex-1", 2048))
			deploy.migrate()
			worker := deploy.worker()
			deploy.awaitFinished(worker, 1)
			worker.Kill()

			var firstID string
			for _, r := range deploy.titles() {
				if r.Kind == "film" && r.Name == "Alpha Harbor" {
					firstID = r.ID
				}
			}
			now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			scanner := openTestPool(t, deploy)
			scanner.Grace = 60 * time.Minute
			scanner.Now = func() time.Time { return now }

			// Add {tmdb-111} to the first film so it has an unrelated pending change (identifier adoption, not a loss).
			deploy.rename("films", "Alpha Harbor (2001).mkv", "Alpha Harbor (2001) {tmdb-111}.mkv")
			runOneScheduled(t, deploy, scanner)

			// Add a coexisting namesake while the first film is still present, then delete the first file.
			now = now.Add(20 * time.Minute)
			deploy.put("films", "Alpha Harbor (2001) - 720p.mkv", content("coex-2", 3072))
			runOneScheduled(t, deploy, scanner)
			deploy.remove("films", "Alpha Harbor (2001) {tmdb-111}.mkv")

			if settleBy == "scheduled" {
				now = now.Add(41 * time.Minute)
				runOneScheduled(t, deploy, scanner)
			} else {
				runOneWithTrigger(t, deploy, scanner, "request")
			}

			// The coexisting namesake existed before the loss began, so it must NOT merge into firstID.
			for _, r := range deploy.titles() {
				if r.Kind == "film" && r.ID != firstID && r.MergedInto == firstID {
					t.Fatalf("coexisting namesake %s was wrongly merged into %s (%s settle)", r.ID, firstID, settleBy)
				}
			}
		})
	}
}

func TestMidRenameReplacementNotJoinedIntoDeferredTitle(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	const oldKey = "Alpha Harbor (2001)/Alpha Harbor (2001) {tmdb-111}.mkv"
	const movedKey = "Beta Harbor (2002) {tmdb-222}.mkv"
	const newKey = "Alpha Harbor (2001).mkv"
	const renamedKey = "Delta Shore (1999).mkv"
	deploy.put("films", oldKey, content("mr-old", 2048))
	deploy.migrate()
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	worker.Kill()

	var origID string
	for _, r := range deploy.titles() {
		if r.Kind == "film" && r.Name == "Alpha Harbor" {
			origID = r.ID
		}
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	scanner := openTestPool(t, deploy)
	scanner.Grace = 60 * time.Minute
	scanner.Now = func() time.Time { return now }

	deploy.rename("films", oldKey, movedKey)
	deploy.put("films", newKey, content("mr-new", 3072))
	runOneScheduled(t, deploy, scanner)

	// Rename the replacement before the first title's grace expires; observe it at +50m.
	deploy.rename("films", newKey, renamedKey)
	now = now.Add(50 * time.Minute)
	runOneScheduled(t, deploy, scanner)

	// At +61m, origID's grace expired, but the replacement is only 11m into its own rename wait.
	now = now.Add(11 * time.Minute)
	runOneScheduled(t, deploy, scanner)

	for _, r := range deploy.titles() {
		if r.Kind == "film" && r.ID != origID && r.MergedInto == origID {
			t.Fatalf("mid-rename replacement %s was wrongly merged into %s", r.ID, origID)
		}
	}
}

func TestLossStartDateNotStampedWithPresentFileAndClearedOnReturn(t *testing.T) {
	t.Run("copy under another ID with side-by-side namesake", func(t *testing.T) {
		for _, settleBy := range []string{"scheduled", "request"} {
			t.Run(settleBy, func(t *testing.T) {
				deploy := newRig(t)
				deploy.disk("films")
				const origKey = "Alpha Harbor (2001) {tmdb-111}.mkv"
				const copyKey = "Beta Harbor (2002) {tmdb-222}.mkv"
				const siblingKey = "Alpha Harbor (2001) - 720p.mkv"
				deploy.put("films", origKey, content("copy-loss-1", 2048))
				deploy.migrate()
				worker := deploy.worker()
				deploy.awaitFinished(worker, 1)
				worker.Kill()

				var origID string
				for _, r := range deploy.titles() {
					if r.Kind == "film" && r.Name == "Alpha Harbor" {
						origID = r.ID
					}
				}
				now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
				scanner := openTestPool(t, deploy)
				scanner.Grace = 60 * time.Minute
				scanner.Now = func() time.Time { return now }

				// Copy same bytes under another ID while original stays present: must NOT stamp loss_started_at.
				deploy.copyKey("films", origKey, "films", copyKey)
				runOneScheduled(t, deploy, scanner)
				if stamped := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_pending_changes WHERE loss_started_at IS NOT NULL"); stamped != 0 {
					t.Fatalf("loss_started_at was stamped while original file was still present (count=%d)", stamped)
				}

				// Add side-by-side namesake while original is present, then remove original and copy.
				now = now.Add(20 * time.Minute)
				deploy.put("films", siblingKey, content("copy-loss-2", 3072))
				runOneScheduled(t, deploy, scanner)
				deploy.remove("films", origKey)
				deploy.remove("films", copyKey)

				if settleBy == "scheduled" {
					now = now.Add(41 * time.Minute)
					runOneScheduled(t, deploy, scanner)
				} else {
					runOneWithTrigger(t, deploy, scanner, "request")
				}

				for _, r := range deploy.titles() {
					if r.Kind == "film" && r.ID != origID && r.MergedInto == origID {
						t.Fatalf("side-by-side namesake %s was wrongly merged into %s (%s settle)", r.ID, origID, settleBy)
					}
				}
			})
		}
	})

	t.Run("move away and back then remove within grace", func(t *testing.T) {
		for _, settleBy := range []string{"scheduled", "request"} {
			t.Run(settleBy, func(t *testing.T) {
				deploy := newRig(t)
				deploy.disk("films")
				const origKey = "Alpha Harbor (2001) {tmdb-111}.mkv"
				const awayKey = "Beta Harbor (2002) {tmdb-222}.mkv"
				const backKey = "Delta Shore (1999) {tmdb-111}.mkv"
				const siblingKey = "Alpha Harbor (2001) - 720p.mkv"
				deploy.put("films", origKey, content("back-loss-1", 2048))
				deploy.migrate()
				worker := deploy.worker()
				deploy.awaitFinished(worker, 1)
				worker.Kill()

				var origID string
				for _, r := range deploy.titles() {
					if r.Kind == "film" && r.Name == "Alpha Harbor" {
						origID = r.ID
					}
				}
				now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
				scanner := openTestPool(t, deploy)
				scanner.Grace = 60 * time.Minute
				scanner.Now = func() time.Time { return now }

				// Move away under another ID (stamps loss_started_at).
				deploy.rename("films", origKey, awayKey)
				runOneScheduled(t, deploy, scanner)

				// Move back 5 minutes later under a new name: must clear loss_started_at.
				now = now.Add(5 * time.Minute)
				deploy.rename("films", awayKey, backKey)
				runOneScheduled(t, deploy, scanner)
				if stamped := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_pending_changes WHERE loss_started_at IS NOT NULL"); stamped != 0 {
					t.Fatalf("loss_started_at was not cleared when file returned (count=%d)", stamped)
				}

				// Add side-by-side namesake, then remove the restored file.
				now = now.Add(15 * time.Minute)
				deploy.put("films", siblingKey, content("back-loss-2", 3072))
				runOneScheduled(t, deploy, scanner)
				deploy.remove("films", backKey)

				if settleBy == "scheduled" {
					now = now.Add(41 * time.Minute)
					runOneScheduled(t, deploy, scanner)
				} else {
					runOneWithTrigger(t, deploy, scanner, "request")
				}

				for _, r := range deploy.titles() {
					if r.Kind == "film" && r.ID != origID && r.MergedInto == origID {
						t.Fatalf("side-by-side namesake %s was wrongly merged into %s after file returned (%s settle)", r.ID, origID, settleBy)
					}
				}
			})
		}
	})
}

func TestDeferredReplacementJoinsWhenSetAsideFileDeletedWithinGrace(t *testing.T) {
	for _, settleBy := range []string{"scheduled", "request"} {
		t.Run(settleBy, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			const oldKey = "Alpha Harbor (2001)/Alpha Harbor (2001) {tmdb-111}.mkv"
			const movedKey = "Beta Harbor (2002) {tmdb-222}.mkv"
			const newKey = "Alpha Harbor (2001).mkv"
			deploy.put("films", oldKey, content("del-old", 2048))
			deploy.migrate()
			worker := deploy.worker()
			deploy.awaitFinished(worker, 1)
			worker.Kill()

			var origID string
			for _, r := range deploy.titles() {
				if r.Kind == "film" && r.Name == "Alpha Harbor" {
					origID = r.ID
				}
			}
			now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			scanner := openTestPool(t, deploy)
			scanner.Grace = 60 * time.Minute
			scanner.Now = func() time.Time { return now }

			deploy.rename("films", oldKey, movedKey)
			deploy.put("films", newKey, content("del-new", 3072))
			runOneScheduled(t, deploy, scanner)

			// Delete the set-aside file 10m into the grace window; loss_started_at must carry over.
			deploy.remove("films", movedKey)
			now = now.Add(10 * time.Minute)
			runOneScheduled(t, deploy, scanner)
			if stamped := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scan_pending_changes WHERE loss_started_at IS NOT NULL"); stamped != 1 {
				t.Fatalf("loss_started_at was cleared when set-aside file was deleted (count=%d)", stamped)
			}

			if settleBy == "scheduled" {
				now = now.Add(51 * time.Minute)
				runOneScheduled(t, deploy, scanner)
			} else {
				runOneWithTrigger(t, deploy, scanner, "request")
			}

			var listedAlphas []titleRow
			for _, r := range listed(deploy.titles()) {
				if r.Kind == "film" && r.Name == "Alpha Harbor" {
					listedAlphas = append(listedAlphas, r)
				}
			}
			if len(listedAlphas) != 1 || listedAlphas[0].ID != origID {
				t.Fatalf("after %s settle: expected sole Alpha Harbor %s, got %v", settleBy, origID, listedAlphas)
			}
		})
	}
}
