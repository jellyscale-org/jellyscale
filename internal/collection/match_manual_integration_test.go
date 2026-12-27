//go:build integration

package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
)

func TestManualMatchSurvivesScansRefreshesRestartsAndRenames(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	madeDir := t.TempDir()
	made := store.NewPosix(madeDir)

	var mu sync.Mutex
	var calls []string
	var return404 atomic.Bool
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/3/movie/222":
			if return404.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           222,
				"title":        "Manual Film",
				"release_date": "2012-03-04",
				"overview":     "Refreshed manual overview.",
			})
		case "/3/movie/111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           111,
				"title":        "File ID Film",
				"release_date": "1999-01-01",
			})
		case "/3/movie/333":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           333,
				"title":        "New File ID Film",
				"release_date": "2003-06-07",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	// Seed a film file carrying {tmdb-111} and scan it.
	oldPath := filepath.Join(filmsDir, "Local Alpha (2000) {tmdb-111}.mkv")
	if err := os.WriteFile(oldPath, makeSyntheticContent("alpha-bytes-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var filmID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'film' LIMIT 1`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	matchSvc := &MatchService{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		Now:          func() time.Time { return now },
		MinInterval:  time.Millisecond,
	}
	initial, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", initial.MatchVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !applied.ChosenByHand || applied.Name != "Manual Film" || applied.FileIDClash == nil || applied.FileIDClash.Title != "File ID Film" {
		t.Fatalf("applied = %+v", applied)
	}

	// Rename the file first (same ID 111) and rescan: local name/year update while manual match stays locked.
	renamedPath := filepath.Join(filmsDir, "Renamed Beta (2001) {tmdb-111}.mkv")
	if err := os.Rename(oldPath, renamedPath); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)

	// Then change the file's ID in place (same name/year) to {tmdb-333} and rescan.
	newPath := filepath.Join(filmsDir, "Renamed Beta (2001) {tmdb-333}.mkv")
	if err := os.Rename(renamedPath, newPath); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)

	// Display name/year remain locked to the manual match while clash reports 333 immediately.
	afterScan, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterScan.ChosenByHand || afterScan.Name != "Manual Film" || afterScan.Year == nil || *afterScan.Year != 2012 {
		t.Fatalf("scan overwrote manual match: %+v", afterScan)
	}
	if afterScan.FileIDClash == nil || afterScan.FileIDClash.TMDBID != "333" {
		t.Fatalf("expected immediate clash for new file id 333, got %+v", afterScan.FileIDClash)
	}

	// Scheduled refresh (new Enricher instance simulating restart) uses manual ID 222,
	// refreshes clash_info for 333, and never searches or switches to 333.
	mu.Lock()
	calls = nil
	mu.Unlock()
	now = now.Add(8 * 24 * time.Hour)
	restartedEnricher := &Enricher{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		Now:          func() time.Time { return now },
		MinInterval:  time.Millisecond,
		Log:          slog.Default(),
	}
	worked, err := restartedEnricher.runOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("restarted enricher runOnce = (%v, %v), want (true, nil)", worked, err)
	}
	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	if slices.Contains(gotCalls, "/3/search/movie") {
		t.Fatalf("enricher searched automatically for manual film: %v", gotCalls)
	}
	if !slices.Contains(gotCalls, "/3/movie/222") {
		t.Fatalf("enricher did not refresh manual id 222: %v", gotCalls)
	}
	afterRefresh, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterRefresh.ChosenByHand || afterRefresh.Current == nil || afterRefresh.Current.ProviderID != "222" {
		t.Fatalf("refresh replaced manual match: %+v", afterRefresh)
	}
	if afterRefresh.FileIDClash == nil || afterRefresh.FileIDClash.Title != "New File ID Film" {
		t.Fatalf("refresh did not populate new clash title: %+v", afterRefresh.FileIDClash)
	}

	// Upstream 404 during refresh still keeps the manual match locked.
	return404.Store(true)
	now = now.Add(8 * 24 * time.Hour)
	if _, err := restartedEnricher.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	after404, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil || !after404.ChosenByHand || after404.Current == nil || after404.Current.ProviderID != "222" {
		t.Fatalf("404 refresh dropped manual match: %+v err=%v", after404, err)
	}

	// Resetting returns to the renamed file's local name/year and adopts file id 333.
	reset, err := matchSvc.ResetMatch(ctx, filmID, after404.MatchVersion)
	if err != nil {
		t.Fatal(err)
	}
	if reset.ChosenByHand || reset.Name != "Renamed Beta" || reset.Year == nil || *reset.Year != 2001 {
		t.Fatalf("reset did not restore renamed local name/year: %+v", reset)
	}
	if reset.Current == nil || reset.Current.ProviderID != "333" || reset.FileIDClash != nil {
		t.Fatalf("reset did not apply file id 333: %+v", reset)
	}
}

func TestManualShowNewEpisodeUsesManualProviderID(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	made := store.NewPosix(t.TempDir())

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/777":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 777, "name": "Chosen Show", "first_air_date": "2020-01-01"})
		case "/3/tv/777/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77701, "overview": "Chosen ep 1."})
		case "/3/tv/777/season/1/episode/2":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77702, "overview": "Chosen ep 2."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	seasonDir := filepath.Join(filmsDir, "Local Show (2015) {tmdb-111}", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seasonDir, "Local Show - S01E01.mkv"), makeSyntheticContent("ep1-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var showID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'show' LIMIT 1`).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	matchSvc := &MatchService{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		Now:          func() time.Time { return now },
		MinInterval:  time.Millisecond,
	}
	cur, err := matchSvc.CurrentMatch(ctx, showID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchSvc.ApplyMatch(ctx, showID, "tmdb", "777", cur.MatchVersion); err != nil {
		t.Fatal(err)
	}

	// Add episode 2 and scan; worker must enrich it from manual show 777, not folder id 111.
	if err := os.WriteFile(filepath.Join(seasonDir, "Local Show - S01E02.mkv"), makeSyntheticContent("ep2-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)

	enricher := &Enricher{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		Now:          func() time.Time { return now },
		MinInterval:  time.Millisecond,
	}
	if worked, err := enricher.runOnce(ctx); err != nil || !worked {
		t.Fatalf("enricher runOnce = (%v, %v), want (true, nil)", worked, err)
	}
	var ep2Desc string
	if err := pool.QueryRow(ctx, `SELECT e.facts->>'description'
		FROM items i JOIN title_enrichment e ON e.item_id = i.id
		WHERE i.kind = 'episode' AND i.episode = 2`).Scan(&ep2Desc); err != nil {
		t.Fatal(err)
	}
	if ep2Desc != "Chosen ep 2." {
		t.Fatalf("new episode got %q, want 'Chosen ep 2.'", ep2Desc)
	}
}

func runScan(t *testing.T, scanner *Scanner) {
	t.Helper()
	ctx := context.Background()
	if _, err := Request(ctx, scanner.Pool, nil); err != nil {
		t.Fatal(err)
	}
	next, err := scanner.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next == nil {
		t.Fatal("scan was not claimed")
	}
	scanner.run(ctx, *next)
}

func makeSyntheticContent(seed string) []byte {
	return bytes.Repeat([]byte(seed), 1024)
}

func TestWriteTitleMidScanPreservesManualMatch(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	made := store.NewPosix(t.TempDir())

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Chosen Midscan", "release_date": "2019-05-05"})
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	oldPath := filepath.Join(filmsDir, "Before Scan (2000).mkv")
	if err := os.WriteFile(oldPath, makeSyntheticContent("midscan-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var filmID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'film' LIMIT 1`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}

	// Load catalogue BEFORE manual match is applied, simulating an in-flight scan.
	known, err := loadCatalogue(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	loaded := known.titles[filmID]
	if loaded == nil || loaded.chosenByHand {
		t.Fatalf("expected non-manual loaded title, got %+v", loaded)
	}

	// Operator applies manual match mid-scan.
	matchSvc := &MatchService{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		MinInterval:  time.Millisecond,
	}
	cur, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", cur.MatchVersion); err != nil {
		t.Fatal(err)
	}

	// Now the in-flight scan writes a file rename using its pre-match snapshot.
	loaded.Name = "After Scan Rename"
	loaded.Year = 2001
	loaded.NameKey = nameKey(kindFilm, "After Scan Rename", 2001, "")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTitle(ctx, tx, loaded); err != nil {
		tx.Rollback(ctx) //nolint:errcheck
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	after, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ChosenByHand || after.Name != "Chosen Midscan" || after.Year == nil || *after.Year != 2019 {
		t.Fatalf("mid-scan write clobbered manual match: %+v", after)
	}
	// Resetting must restore the scan's latest renamed file name and year.
	reset, err := matchSvc.ResetMatch(ctx, filmID, after.MatchVersion)
	if err != nil {
		t.Fatal(err)
	}
	if reset.Name != "After Scan Rename" || reset.Year == nil || *reset.Year != 2001 {
		t.Fatalf("reset did not restore mid-scan renamed local name/year: %+v", reset)
	}
}
