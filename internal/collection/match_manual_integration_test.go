//go:build integration

package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
	if !applied.ChosenByHand || applied.Name != "Manual Film" || applied.FileID == nil || !applied.FileID.Clashes || applied.FileID.Title != "File ID Film" {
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
	if afterScan.FileID == nil || afterScan.FileID.TMDBID != "333" || !afterScan.FileID.Clashes {
		t.Fatalf("expected immediate clash for new file id 333, got %+v", afterScan.FileID)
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
	if afterRefresh.FileID == nil || afterRefresh.FileID.Title != "New File ID Film" || !afterRefresh.FileID.Clashes {
		t.Fatalf("refresh did not populate new fileId title: %+v", afterRefresh.FileID)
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
	if reset.Current == nil || reset.Current.ProviderID != "333" || reset.FileID == nil || reset.FileID.Clashes {
		t.Fatalf("reset did not apply file id 333 cleanly: %+v", reset)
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

func TestWorkerGoesIdleAfterRenamingFilmAndShowToChosenID(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	made := store.NewPosix(t.TempDir())

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Chosen Film", "release_date": "2010-01-01"})
		case "/3/tv/777":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 777, "name": "Chosen Show", "first_air_date": "2020-01-01"})
		case "/3/tv/777/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77701, "overview": "Ep 1."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	filmPath := filepath.Join(filmsDir, "My Film (2010) {tmdb-111}.mkv")
	if err := os.WriteFile(filmPath, makeSyntheticContent("idle-film"), 0o600); err != nil {
		t.Fatal(err)
	}
	showDir := filepath.Join(filmsDir, "My Show (2020) {tmdb-111}", "Season 01")
	if err := os.MkdirAll(showDir, 0o700); err != nil {
		t.Fatal(err)
	}
	epPath := filepath.Join(showDir, "My Show - S01E01.mkv")
	if err := os.WriteFile(epPath, makeSyntheticContent("idle-ep"), 0o600); err != nil {
		t.Fatal(err)
	}
	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var filmID, showID string
	_ = pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'film' LIMIT 1`).Scan(&filmID)
	_ = pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'show' LIMIT 1`).Scan(&showID)

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	matchSvc := &MatchService{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	fc, _ := matchSvc.CurrentMatch(ctx, filmID)
	sc, _ := matchSvc.CurrentMatch(ctx, showID)
	if _, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", fc.MatchVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := matchSvc.ApplyMatch(ctx, showID, "tmdb", "777", sc.MatchVersion); err != nil {
		t.Fatal(err)
	}

	// Rename both film file and show folder to carry the chosen IDs.
	if err := os.Rename(filmPath, filepath.Join(filmsDir, "My Film (2010) {tmdb-222}.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(filmsDir, "My Show (2020) {tmdb-111}"), filepath.Join(filmsDir, "My Show (2020) {tmdb-777}")); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)

	enricher := &Enricher{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	for i := range 5 {
		worked, err := enricher.runOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			goto idle
		}
		if i == 4 {
			t.Fatalf("worker did not go idle after renaming film and show to match chosen IDs")
		}
	}
idle:
	afterFilm, _ := matchSvc.CurrentMatch(ctx, filmID)
	afterShow, _ := matchSvc.CurrentMatch(ctx, showID)
	if afterFilm.FileID == nil || afterFilm.FileID.Clashes || afterFilm.FileID.ProviderID != "222" {
		t.Fatalf("film fileId after agreeing rename = %+v", afterFilm.FileID)
	}
	if afterShow.FileID == nil || afterShow.FileID.Clashes || afterShow.FileID.ProviderID != "777" {
		t.Fatalf("show fileId after agreeing rename = %+v", afterShow.FileID)
	}
}

func TestSelfHealAfterOldBinaryOverwriteAndLoadSubstitution(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	made := store.NewPosix(t.TempDir())

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/movie/222" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Healed Film", "release_date": "2018-04-05", "overview": "Healed overview."})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer tmdb.Close()

	if err := os.WriteFile(filepath.Join(filmsDir, "Local File (2001).mkv"), makeSyntheticContent("heal-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var filmID string
	_ = pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'film' LIMIT 1`).Scan(&filmID)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	matchSvc := &MatchService{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	cur, _ := matchSvc.CurrentMatch(ctx, filmID)
	if _, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", cur.MatchVersion); err != nil {
		t.Fatal(err)
	}

	// Verify loadCatalogue substitutes local_name/local_year into title.Name/Year.
	known, err := loadCatalogue(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	loaded := known.titles[filmID]
	if loaded.Name != "Local File" || loaded.Year != 2001 || loaded.manualName != "Healed Film" || loaded.manualYear != 2018 {
		t.Fatalf("loadCatalogue substitution = (name=%q year=%d manual=%q/%d)", loaded.Name, loaded.Year, loaded.manualName, loaded.manualYear)
	}

	// Simulate an old scanner + old worker overwriting items and title_enrichment.
	if _, err := pool.Exec(ctx, `UPDATE items SET name = 'Local File', year = 2001, sort_name = 'local file', sort_group = 'L' WHERE id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE title_enrichment SET provider_id = NULL, facts = NULL WHERE item_id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}

	// New scanner repairs the items name, year, sort_name, and sort_group immediately.
	runScan(t, scanner)
	var name, sortName string
	var year int
	_ = pool.QueryRow(ctx, `SELECT name, year, sort_name FROM items WHERE id = $1::uuid`, filmID).Scan(&name, &year, &sortName)
	if name != "Healed Film" || year != 2018 || sortName != "healed film" {
		t.Fatalf("scanner did not self-heal items: (%q, %d, %q)", name, year, sortName)
	}

	// New worker repairs provider_id and facts, then goes idle.
	enricher := &Enricher{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	if worked, err := enricher.runOnce(ctx); err != nil || !worked {
		t.Fatalf("worker heal runOnce = (%v, %v), want (true, nil)", worked, err)
	}
	if worked, err := enricher.runOnce(ctx); err != nil || worked {
		t.Fatalf("worker did not go idle after healing: (%v, %v)", worked, err)
	}
	healed, _ := matchSvc.CurrentMatch(ctx, filmID)
	if !healed.ChosenByHand || healed.Current == nil || healed.Current.ProviderID != "222" {
		t.Fatalf("healed match = %+v", healed)
	}
}

func TestWorkerRaceGuardsAndWriteTitleLocking(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	made := store.NewPosix(t.TempDir())

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Chosen Race", "release_date": "2015-05-05"})
		case "/3/tv/777":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 777, "name": "Chosen Show", "first_air_date": "2015-05-05"})
		case "/3/tv/777/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 77701, "overview": "Chosen ep 1."})
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	var filmID, showID, seasonID, epID string
	_ = pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Local Race', 2000, 'film|local race|2000|', 'local race', 'L', 1, 1) RETURNING id::text`).Scan(&filmID)
	_ = pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'show', 'Local Show', 2000, 'show|local show|2000|', 'local show', 'L', 2, 2) RETURNING id::text`).Scan(&showID)
	_ = pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, created)
		VALUES (gen_random_uuid(), 'season', $1::uuid, 1, 3) RETURNING id::text`, showID).Scan(&seasonID)
	_ = pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, episode, name, created)
		VALUES (gen_random_uuid(), 'episode', $1::uuid, 1, 1, 'Pilot', 4) RETURNING id::text`, seasonID).Scan(&epID)

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	matchSvc := &MatchService{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	enricher := &Enricher{Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", APIBase: tmdb.URL, ImageBase: tmdb.URL, BackdropBase: tmdb.URL, Now: func() time.Time { return now }, MinInterval: time.Millisecond}
	enricher.prepare()

	// Stale automatic guard (rev=0) must NOT overwrite committed manual match (rev=1) for film, no-match, picture, or episode!
	fc, _ := matchSvc.CurrentMatch(ctx, filmID)
	if _, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", fc.MatchVersion); err != nil {
		t.Fatal(err)
	}
	staleFilmGuard := matchGuard{lockItemID: filmID, expectedRevision: 0, expectChosen: false}
	oldID := int64(111)
	if err := enricher.persistResultWithNotice(ctx, filmID, &oldID, Facts{}, nil, "old-fp", "", nil, staleFilmGuard, true); err != nil {
		t.Fatal(err)
	}
	if err := enricher.saveNoMatchWithReason(ctx, filmID, "old-fp", "old-fp", now, "", nil, staleFilmGuard, true); err != nil {
		t.Fatal(err)
	}
	oldPic := makeStill(makeSyntheticContent("x"), ".png", 10, 10).under("posters", filmID)
	if err := saveProviderPicture(ctx, pool, made, "made", now, nil, filmID, "poster", "/old.png", oldPic, "", staleFilmGuard); !errors.Is(err, errMatchRevisionChanged) {
		t.Fatalf("stale saveProviderPicture err = %v, want errMatchRevisionChanged", err)
	}
	afterFilm, _ := matchSvc.CurrentMatch(ctx, filmID)
	if afterFilm.Current == nil || afterFilm.Current.ProviderID != "222" {
		t.Fatalf("stale worker write overwrote manual film: %+v", afterFilm)
	}

	sc, _ := matchSvc.CurrentMatch(ctx, showID)
	if _, err := matchSvc.ApplyMatch(ctx, showID, "tmdb", "777", sc.MatchVersion); err != nil {
		t.Fatal(err)
	}
	staleShowGuard := matchGuard{lockItemID: showID, expectedRevision: 0, expectChosen: false}
	oldEpDesc := "OLD show episode 1"
	if err := enricher.persistResultWithNotice(ctx, epID, &oldID, Facts{Description: &oldEpDesc}, nil, "old-ep-fp", "", nil, staleShowGuard, false); err != nil {
		t.Fatal(err)
	}
	var epDesc string
	_ = pool.QueryRow(ctx, `SELECT facts->>'description' FROM title_enrichment WHERE item_id = $1::uuid`, epID).Scan(&epDesc)
	if epDesc != "Chosen ep 1." {
		t.Fatalf("stale worker write overwrote episode after show match commit: %q", epDesc)
	}

	// writeTitle blocking on items FOR UPDATE while ResetMatch commits must write consistent local name and sort_name/sort_group.
	known, err := loadCatalogue(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	loadedFilm := known.titles[filmID]
	if !loadedFilm.chosenByHand {
		t.Fatalf("expected loadedFilm.chosenByHand=true")
	}

	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(ctx) //nolint:errcheck
	if _, err := lockTx.Exec(ctx, `SELECT 1 FROM items WHERE id = $1::uuid FOR UPDATE`, filmID); err != nil {
		t.Fatal(err)
	}
	// Reset commits once lockTx finishes; simulate concurrent DELETE winning before writeTitle's SELECT.
	if _, err := lockTx.Exec(ctx, `UPDATE items SET name = 'Local Race', year = 2000, sort_name = 'local race', sort_group = 'L' WHERE id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(ctx, `UPDATE title_enrichment SET chosen_by_hand = false, manual_name = NULL, manual_year = NULL WHERE item_id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}

	scanDone := make(chan error, 1)
	go func() {
		tx, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			scanDone <- beginErr
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if wErr := writeTitle(ctx, tx, loadedFilm); wErr != nil {
			scanDone <- wErr
			return
		}
		scanDone <- tx.Commit(ctx)
	}()

	// Wait explicitly until writeTitle is blocked on the row lock held by lockTx.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		if waiting > 0 || time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
	if err := lockTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-scanDone; err != nil {
		t.Fatal(err)
	}
	var gotName, gotSort, gotGroup string
	_ = pool.QueryRow(ctx, `SELECT name, sort_name, sort_group FROM items WHERE id = $1::uuid`, filmID).Scan(&gotName, &gotSort, &gotGroup)
	if gotName != "Local Race" || gotSort != "local race" || gotGroup != "L" {
		t.Fatalf("writeTitle left inconsistent sort facts after concurrent reset: name=%q sort=%q group=%q", gotName, gotSort, gotGroup)
	}

	// Now verify the reverse direction: writeTitle blocking on items FOR UPDATE while ApplyMatch commits.
	known2, err := loadCatalogue(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	autoFilm := known2.titles[filmID]
	if autoFilm.chosenByHand {
		t.Fatalf("expected autoFilm.chosenByHand=false after reset")
	}
	putTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer putTx.Rollback(ctx) //nolint:errcheck
	if _, err := putTx.Exec(ctx, `SELECT 1 FROM items WHERE id = $1::uuid FOR UPDATE`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := putTx.Exec(ctx, `UPDATE items SET name = 'Chosen Under Lock', year = 2023, sort_name = 'chosen under lock', sort_group = 'C' WHERE id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := putTx.Exec(ctx, `UPDATE title_enrichment SET chosen_by_hand = true, chosen_provider_id = 222, manual_name = 'Chosen Under Lock', manual_year = 2023 WHERE item_id = $1::uuid`, filmID); err != nil {
		t.Fatal(err)
	}
	scanDone2 := make(chan error, 1)
	go func() {
		tx, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			scanDone2 <- beginErr
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if wErr := writeTitle(ctx, tx, autoFilm); wErr != nil {
			scanDone2 <- wErr
			return
		}
		scanDone2 <- tx.Commit(ctx)
	}()
	deadline = time.Now().Add(5 * time.Second)
	for {
		var waiting int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		if waiting > 0 || time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
	if err := putTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-scanDone2; err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT name, sort_name, sort_group FROM items WHERE id = $1::uuid`, filmID).Scan(&gotName, &gotSort, &gotGroup)
	if gotName != "Chosen Under Lock" || gotSort != "chosen under lock" || gotGroup != "C" {
		t.Fatalf("writeTitle overwrote chosen match committed while blocked: name=%q sort=%q group=%q", gotName, gotSort, gotGroup)
	}
}

func TestManualMatchFileIDLookupFailureBackoffAndShowEpisodes(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	madeDir := t.TempDir()
	made := store.NewPosix(madeDir)

	var findStatus atomic.Int32
	findStatus.Store(http.StatusInternalServerError)
	var findCalls atomic.Int32
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/find/tt0000111":
			findCalls.Add(1)
			status := int(findStatus.Load())
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []map[string]any{{"id": 111}},
			})
		case "/3/movie/111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           111,
				"title":        "File ID Movie",
				"release_date": "1999-01-01",
			})
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           222,
				"title":        "Chosen Movie",
				"release_date": "2010-05-06",
				"overview":     "Chosen overview.",
			})
		case "/3/tv/222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             222,
				"name":           "Chosen Series",
				"first_air_date": "2015-02-03",
				"overview":       "Series overview.",
			})
		case "/3/tv/222/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":     "Pilot",
				"overview": "First episode.",
			})
		case "/3/tv/222/season/1/episode/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":     "Second Tide",
				"overview": "Second episode overview.",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	// Seed a film and a show both carrying {imdb-tt0000111}.
	if err := os.WriteFile(filepath.Join(filmsDir, "Backoff Film (2000) {imdb-tt0000111}.mkv"), makeSyntheticContent("backoff-film"), 0o600); err != nil {
		t.Fatal(err)
	}
	showDir := filepath.Join(filmsDir, "Backoff Show (2015) {imdb-tt0000111}", "Season 1")
	if err := os.MkdirAll(showDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "Backoff Show S01E01.mkv"), makeSyntheticContent("backoff-ep1"), 0o600); err != nil {
		t.Fatal(err)
	}

	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{}, Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	runScan(t, scanner)

	var filmID, showID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM items WHERE kind = 'film' LIMIT 1`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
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

	filmSnap, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "222", filmSnap.MatchVersion); err != nil {
		t.Fatalf("apply film: %v", err)
	}
	showSnap, err := matchSvc.CurrentMatch(ctx, showID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchSvc.ApplyMatch(ctx, showID, "tmdb", "222", showSnap.MatchVersion); err != nil {
		t.Fatalf("apply show: %v", err)
	}

	// Add a new episode S01E02 after manual pick and scan it.
	if err := os.WriteFile(filepath.Join(showDir, "Backoff Show S01E02.mkv"), makeSyntheticContent("backoff-ep2"), 0o600); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)
	var ep2ID string
	if err := pool.QueryRow(ctx, `SELECT i.id::text FROM items i JOIN items s ON s.id = i.parent_id WHERE s.parent_id = $1::uuid AND i.episode = 2`, showID).Scan(&ep2ID); err != nil {
		t.Fatal(err)
	}

	// Ensure both show and film start with unresolved NULL clash_info while /find returns 500.
	if _, err := pool.Exec(ctx, `UPDATE title_enrichment SET clash_info = NULL WHERE item_id IN ($1::uuid, $2::uuid)`, filmID, showID); err != nil {
		t.Fatal(err)
	}

	currentTime := now
	enricher := &Enricher{
		Pool:         pool,
		Made:         made,
		MadeLocation: "made",
		Key:          "test-key",
		APIBase:      tmdb.URL,
		ImageBase:    tmdb.URL,
		BackdropBase: tmdb.URL,
		Refresh:      7 * 24 * time.Hour,
		FailureBase:  time.Minute,
		FailureMax:   24 * time.Hour,
		MinInterval:  time.Millisecond,
		Now:          func() time.Time { return currentTime },
		Log:          slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		client:       &tmdbClient{key: "test-key", apiBase: tmdb.URL, imageBase: tmdb.URL, backdropBase: tmdb.URL, http: tmdb.Client(), timeout: 2 * time.Second, now: func() time.Time { return currentTime }},
	}

	// (a) Hand-picked show with failing /find still fetches new episode S01E02 and backs off clash_info without global cooldown.
	findCalls.Store(0)
	for range 10 {
		item, ok, err := enricher.nextDue(ctx, currentTime)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		worked, err := enricher.enrichItem(ctx, item)
		if err != nil {
			t.Fatalf("enrichItem(%s) failed: %v", item.kind, err)
		}
		if !worked {
			t.Fatalf("enrichItem(%s) returned worked=false on informational /find 500", item.kind)
		}
	}
	if got := findCalls.Load(); got != 2 {
		t.Fatalf("initial /find calls = %d, want 2 (once for film, once for show)", got)
	}

	var ep2Desc string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(facts->>'description', '') FROM title_enrichment WHERE item_id = $1::uuid`, ep2ID).Scan(&ep2Desc); err != nil {
		t.Fatal(err)
	}
	if ep2Desc != "Second episode overview." {
		t.Fatalf("new episode S01E02 description = %q, want %q despite /find 500", ep2Desc, "Second episode overview.")
	}

	var cooldownCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM enrichment_provider WHERE cooldown_until IS NOT NULL AND cooldown_until > $1`, currentTime).Scan(&cooldownCount); err != nil {
		t.Fatal(err)
	}
	if cooldownCount != 0 {
		t.Fatalf("global provider cooldown was armed (%d rows) on informational /find 500", cooldownCount)
	}

	// Both film and show should have retryCount=1 and be skipped at now+1m.
	for _, id := range []string{filmID, showID} {
		var clashText *string
		if err := pool.QueryRow(ctx, `SELECT clash_info::text FROM title_enrichment WHERE item_id = $1::uuid`, id).Scan(&clashText); err != nil {
			t.Fatal(err)
		}
		info := unmarshalFileID(clashText)
		if info == nil || info.Resolved || info.RetryCount != 1 || info.RetryAfter == nil || !info.RetryAfter.Equal(currentTime.Add(5*time.Minute)) {
			t.Fatalf("item %s clash_info = %+v, want unresolved retryCount=1 retryAfter=+5m", id, info)
		}
	}
	if item, ok, err := enricher.nextDue(ctx, currentTime.Add(time.Minute)); err != nil || ok {
		t.Fatalf("expected worker idle during 5m backoff, got (%+v, %v, %v)", item, ok, err)
	}

	// (b) After 5m, film retries /find (still 500) and backs off to +15m without global cooldown.
	currentTime = now.Add(5 * time.Minute)
	for range 10 {
		item, ok, err := enricher.nextDue(ctx, currentTime)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if worked, err := enricher.enrichItem(ctx, item); err != nil || !worked {
			t.Fatalf("retry enrichItem(%s) = (%v, %v), want (true, nil)", item.kind, worked, err)
		}
	}
	var filmClash *string
	if err := pool.QueryRow(ctx, `SELECT clash_info::text FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&filmClash); err != nil {
		t.Fatal(err)
	}
	filmInfo := unmarshalFileID(filmClash)
	if filmInfo == nil || filmInfo.Resolved || filmInfo.RetryCount != 2 || filmInfo.RetryAfter == nil || !filmInfo.RetryAfter.Equal(currentTime.Add(15*time.Minute)) {
		t.Fatalf("film clash_info after 2nd 500 = %+v, want retryCount=2 retryAfter=+15m", filmInfo)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM enrichment_provider WHERE cooldown_until IS NOT NULL AND cooldown_until > $1`, currentTime).Scan(&cooldownCount); err != nil {
		t.Fatal(err)
	}
	if cooldownCount != 0 {
		t.Fatalf("global provider cooldown was armed after 2nd /find 500")
	}
	if item, ok, err := enricher.nextDue(ctx, currentTime.Add(10*time.Minute)); err != nil || ok {
		t.Fatalf("expected worker idle during 15m backoff, got (%+v, %v, %v)", item, ok, err)
	}

	// Once /find recovers and backoff elapses, film resolves cleanly.
	findStatus.Store(http.StatusOK)
	currentTime = currentTime.Add(15 * time.Minute)
	for range 10 {
		item, ok, err := enricher.nextDue(ctx, currentTime)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if worked, err := enricher.enrichItem(ctx, item); err != nil || !worked {
			t.Fatalf("recovery enrichItem(%s) = (%v, %v), want (true, nil)", item.kind, worked, err)
		}
	}
	filmClash = nil
	if err := pool.QueryRow(ctx, `SELECT clash_info::text FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&filmClash); err != nil {
		t.Fatal(err)
	}
	filmInfo = unmarshalFileID(filmClash)
	if filmInfo == nil || !filmInfo.Resolved || filmInfo.ProviderID != "111" || filmInfo.Title != "File ID Movie" || filmInfo.RetryCount != 0 {
		t.Fatalf("film clash_info after recovery = %+v, want resolved File ID Movie", filmInfo)
	}
}
