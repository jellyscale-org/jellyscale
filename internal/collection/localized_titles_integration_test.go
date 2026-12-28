//go:build integration

package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
)

func TestLocalizedTitleEnrichmentAndRematchOnUpgrade(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	made := store.NewPosix(t.TempDir())

	const (
		filmID      = "11111111-1111-4111-8111-111111111101"
		unmatchedID = "22222222-2222-4222-8222-222222222202"
		showID      = "33333333-3333-4333-8333-333333333303"
		seasonID    = "44444444-4444-4444-8444-444444444404"
		episodeID   = "55555555-5555-4555-8555-555555555505"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, year, name_key, sort_name, sort_group, season, episode, created) VALUES
		($1, 'film', NULL, 'Cais da Lanterna', 2024, 'film|cais da lanterna|2024|', 'cais da lanterna', 'C', NULL, NULL, 1),
		($2, 'film', NULL, 'Home Clip', 2024, 'film|home clip|2024|', 'home clip', 'H', NULL, NULL, 2),
		($3, 'show', NULL, 'Ponte de Cobre', 2022, 'show|ponte de cobre|2022|', 'ponte de cobre', 'P', NULL, NULL, 3),
		($4, 'season', $3, 'Season 01', NULL, 'season|season 01|0|', NULL, NULL, 1, NULL, 4),
		($5, 'episode', $4, 'Episode 1', NULL, 'episode|show|ponte de cobre|2022||1|1|1', NULL, NULL, 1, 1, 5)`,
		filmID, unmatchedID, showID, seasonID, episodeID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	year2024 := 2024
	legacyFilmFP := queryFingerprint(kindFilm, "Cais da Lanterna", &year2024, "", nil, nil, nil, "", "")
	legacyUnmatchedFP := queryFingerprint(kindFilm, "Home Clip", &year2024, "", nil, nil, nil, "", "")
	// Simulate pre-upgrade rows that failed to match with empty provider_id and
	// still have a full 7-day refresh window left.
	if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, query_fingerprint, provider_id, fetched_at, next_refresh_at, updated_at) VALUES
		($1::uuid, 'tmdb', $3, NULL, $5, $6, $5),
		($2::uuid, 'tmdb', $4, NULL, $5, $6, $5)`,
		filmID, unmatchedID, legacyFilmFP, legacyUnmatchedFP, now, now.Add(7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var showNoMatch bool
	var gotSearchLangs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lang := r.URL.Query().Get("language")
		mu.Lock()
		gotSearchLangs = append(gotSearchLangs, r.URL.Path+"?lang="+lang)
		noMatch := showNoMatch
		mu.Unlock()
		switch r.URL.Path {
		case "/3/search/movie":
			if r.URL.Query().Get("query") == "Cais da Lanterna" {
				title := "Lantern Quay"
				if lang == "pt-BR" {
					title = "Cáis da Lanterna"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{{
						"id":             901,
						"title":          title,
						"original_title": "Cais da Lanterna",
						"release_date":   "2024-11-01",
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/3/movie/901":
			title := "Lantern Quay"
			if lang == "pt-BR" {
				title = "Cáis da Lanterna"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             901,
				"title":          title,
				"original_title": "Cais da Lanterna",
				"release_date":   "2024-11-01",
				"overview":       "A coastal drama.",
			})
		case "/3/movie/902":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             902,
				"title":          "Hand Picked Title",
				"original_title": "Other Original",
				"release_date":   "2020-01-01",
				"overview":       "Chosen by administrator.",
			})
		case "/3/search/tv":
			if noMatch || r.URL.Query().Get("query") != "Ponte de Cobre" {
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
				return
			}
			name := "Copper Trestle"
			if lang == "pt-BR" {
				name = "Travessia de Cobre"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{
					"id":             801,
					"name":           name,
					"original_name":  "Ponte de Cobre",
					"first_air_date": "2022-03-10",
				}},
			})
		case "/3/tv/801":
			name := "Copper Trestle"
			if lang == "pt-BR" {
				name = "Travessia de Cobre"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             801,
				"name":           name,
				"original_name":  "Ponte de Cobre",
				"first_air_date": "2022-03-10",
				"overview":       "A crossing at night.",
			})
		case "/3/tv/801/season/1/episode/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       80101,
				"overview": "First crossing.",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	newEnricher := func(lang string) *Enricher {
		return &Enricher{
			Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", Language: lang,
			APIBase: server.URL, ImageBase: server.URL, BackdropBase: server.URL,
			Now: func() time.Time { return now }, MinInterval: time.Nanosecond,
			Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: time.Hour,
		}
	}
	drain := func(e *Enricher) int {
		t.Helper()
		count := 0
		for {
			worked, err := e.runOnce(ctx)
			if err != nil {
				t.Fatalf("runOnce: %v", err)
			}
			if !worked {
				return count
			}
			count++
		}
	}

	enricher := newEnricher("en-US")
	if got := drain(enricher); got != 3 {
		t.Fatalf("initial drain processed %d items, want 3 (rematched film, unmatched film, episode+show)", got)
	}
	if got := drain(enricher); got != 0 {
		t.Fatalf("second drain re-processed %d items; expected idle (no loop)", got)
	}

	// Verify film matched via original_title applied preferred-language title and preserved local_name/local_year.
	var name, sortName, sortGroup, localName, searchName string
	var localYear int
	var providerID *int64
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.provider_id, e.local_name, e.local_year, e.search_name
		FROM items i JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, filmID).
		Scan(&name, &sortName, &sortGroup, &providerID, &localName, &localYear, &searchName); err != nil {
		t.Fatal(err)
	}
	if name != "Lantern Quay" || sortName != "lantern quay" || sortGroup != "L" || providerID == nil || *providerID != 901 ||
		localName != "Cais da Lanterna" || localYear != 2024 || searchName != "lantern quay" {
		t.Fatalf("localized film = name=%q sort=%q group=%q pid=%v local=(%q,%d) search=%q",
			name, sortName, sortGroup, providerID, localName, localYear, searchName)
	}

	// Verify show matched via original_name applied preferred-language title and preserved local_name/local_year.
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.provider_id, e.local_name, e.local_year, e.search_name
		FROM items i JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, showID).
		Scan(&name, &sortName, &sortGroup, &providerID, &localName, &localYear, &searchName); err != nil {
		t.Fatal(err)
	}
	if name != "Copper Trestle" || sortName != "copper trestle" || sortGroup != "C" || providerID == nil || *providerID != 801 ||
		localName != "Ponte de Cobre" || localYear != 2022 || searchName != "copper trestle" {
		t.Fatalf("localized show = name=%q sort=%q group=%q pid=%v local=(%q,%d) search=%q",
			name, sortName, sortGroup, providerID, localName, localYear, searchName)
	}

	// Verify genuinely unmatched film updated its fingerprint so it does not loop.
	var unmatchedPID *int64
	var unmatchedFP string
	if err := pool.QueryRow(ctx, `SELECT provider_id, query_fingerprint FROM title_enrichment WHERE item_id = $1::uuid`, unmatchedID).
		Scan(&unmatchedPID, &unmatchedFP); err != nil {
		t.Fatal(err)
	}
	if unmatchedPID != nil || unmatchedFP == legacyUnmatchedFP {
		t.Fatalf("unmatched film = pid=%v fp=%s, want nil pid and updated v2 fingerprint", unmatchedPID, unmatchedFP)
	}

	// Apply a manual match to the auto-localized film: local_name must remain "Cais da Lanterna" (not "Lantern Quay").
	matchSvc := &MatchService{
		Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", Language: "en-US",
		APIBase: server.URL, ImageBase: server.URL, BackdropBase: server.URL,
		Now: func() time.Time { return now }, MinInterval: time.Nanosecond,
	}
	current, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := matchSvc.ApplyMatch(ctx, filmID, "tmdb", "902", current.MatchVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !applied.ChosenByHand || applied.Name != "Hand Picked Title" {
		t.Fatalf("applied manual match = %+v", applied)
	}

	// Switching metadata language to pt-BR refreshes the automatic show and
	// never overwrites the manually chosen film.
	ptEnricher := newEnricher("pt-BR")
	if got := drain(ptEnricher); got < 1 {
		t.Fatalf("language change drain processed %d items, want >= 1", got)
	}
	var filmNameAfter, showNameAfter string
	if err := pool.QueryRow(ctx, `SELECT name FROM items WHERE id = $1::uuid`, filmID).Scan(&filmNameAfter); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM items WHERE id = $1::uuid`, showID).Scan(&showNameAfter); err != nil {
		t.Fatal(err)
	}
	if filmNameAfter != "Hand Picked Title" {
		t.Fatalf("manual film was overwritten after language change: %q", filmNameAfter)
	}
	if showNameAfter != "Travessia de Cobre" {
		t.Fatalf("show did not update to pt-BR title: got %q, want Travessia de Cobre", showNameAfter)
	}

	// Resetting the manual film restores the original file-derived name ("Cais da Lanterna", 2024).
	afterLang, err := matchSvc.CurrentMatch(ctx, filmID)
	if err != nil {
		t.Fatal(err)
	}
	reset, err := matchSvc.ResetMatch(ctx, filmID, afterLang.MatchVersion)
	if err != nil {
		t.Fatal(err)
	}
	if reset.ChosenByHand || reset.Name != "Cais da Lanterna" || reset.Year == nil || *reset.Year != 2024 {
		t.Fatalf("reset did not restore original local name/year: %+v", reset)
	}

	// Switching back to en-US with no match for the show restores its local name and clears localization columns.
	mu.Lock()
	showNoMatch = true
	mu.Unlock()
	now = now.Add(8 * 24 * time.Hour)
	drain(newEnricher("en-US"))
	var restoredName, restoredSort, restoredGroup string
	var restoredLocal, restoredSearch *string
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.local_name, e.search_name
		FROM items i JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, showID).
		Scan(&restoredName, &restoredSort, &restoredGroup, &restoredLocal, &restoredSearch); err != nil {
		t.Fatal(err)
	}
	if restoredName != "Ponte de Cobre" || restoredSort != "ponte de cobre" || restoredGroup != "P" ||
		restoredLocal != nil || restoredSearch != nil {
		t.Fatalf("no-match restore failed: name=%q sort=%q group=%q local=%v search=%v",
			restoredName, restoredSort, restoredGroup, restoredLocal, restoredSearch)
	}
	mu.Lock()
	defer mu.Unlock()
	sawEn, sawPt := false, false
	for _, call := range gotSearchLangs {
		if call == "/3/search/movie?lang=en-US" {
			sawEn = true
		}
		if call == "/3/search/tv?lang=pt-BR" {
			sawPt = true
		}
	}
	if !sawEn || !sawPt {
		t.Fatalf("expected en-US movie search and pt-BR tv search, got %v", gotSearchLangs)
	}
}

func TestDedicatedFilmFolderWithoutTMDBAndRescanSelfHeal(t *testing.T) {
	ctx := context.Background()
	pool, _ := openEnrichmentPool(t)
	filmsDir := t.TempDir()
	made := store.NewPosix(t.TempDir())

	dedicatedRel := filepath.Join("movies", "Lantern Quay (2024)", "Cais.da.Lanterna.2024.REPACK.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP.mkv")
	dedicatedV2Rel := filepath.Join("movies", "Lantern Quay (2024)", "Cais.da.Lanterna.2024.2160p.WEB-DL.mkv")
	initialMultiDir := filepath.Join("movies", "Bramble Crossing (2025)")
	initialMultiV1 := filepath.Join(initialMultiDir, "Travessia.da.Amora.2025.1080p.mkv")
	initialMultiV2 := filepath.Join(initialMultiDir, "Travessia.da.Amora.2025.2160p.mkv")
	flatRel := filepath.Join("movies", "Tear.de.Sal.2023.1080p.mkv")

	for _, rel := range []string{dedicatedRel, initialMultiV1, initialMultiV2, flatRel} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(filmsDir, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(filmsDir, dedicatedRel), makeSyntheticContent("dedicated-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filmsDir, initialMultiV1), makeSyntheticContent("multi-init-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filmsDir, initialMultiV2), makeSyntheticContent("multi-init-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filmsDir, flatRel), makeSyntheticContent("flat-foreign-film"), 0o600); err != nil {
		t.Fatal(err)
	}

	locations := []Location{{Name: "films", Files: store.NewPosix(filmsDir)}}
	scanner := &Scanner{
		Pool: pool, Locations: locations, Worker: "w1", Out: &bytes.Buffer{},
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	runScan(t, scanner)

	// Without TMDB enabled, the single-file dedicated folder uses the folder title.
	var dedicatedID, dedicatedName string
	var dedicatedYear int
	if err := pool.QueryRow(ctx, `SELECT i.id::text, i.name, i.year FROM items i
		JOIN media_sources m ON m.item_id = i.id
		WHERE m.store_key = $1`, filepath.ToSlash(dedicatedRel)).Scan(&dedicatedID, &dedicatedName, &dedicatedYear); err != nil {
		t.Fatal(err)
	}
	if dedicatedName != "Lantern Quay" || dedicatedYear != 2024 {
		t.Fatalf("dedicated folder without TMDB = (%q, %d), want (Lantern Quay, 2024)", dedicatedName, dedicatedYear)
	}

	// An initial scan of two versions in a dedicated film folder produces one film with 2 versions.
	var multiID, multiName string
	var multiYear, multiCopies int
	if err := pool.QueryRow(ctx, `SELECT i.id::text, i.name, i.year, count(m.id) FROM items i
		JOIN media_sources m ON m.item_id = i.id AND m.state = 'present'
		WHERE m.store_key = ANY($1::text[])
		GROUP BY i.id, i.name, i.year`, []string{filepath.ToSlash(initialMultiV1), filepath.ToSlash(initialMultiV2)}).
		Scan(&multiID, &multiName, &multiYear, &multiCopies); err != nil {
		t.Fatal(err)
	}
	if multiName != "Bramble Crossing" || multiYear != 2025 || multiCopies != 2 {
		t.Fatalf("initial multi-version dedicated folder = name=%q year=%d copies=%d, want (Bramble Crossing, 2025, 2)", multiName, multiYear, multiCopies)
	}

	// Adding a second version later joins the existing dedicated-folder film instead of splitting.
	if err := os.WriteFile(filepath.Join(filmsDir, dedicatedV2Rel), makeSyntheticContent("dedicated-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)
	var dedicatedCopies int
	var dedicatedV2ID string
	if err := pool.QueryRow(ctx, `SELECT item_id::text FROM media_sources WHERE store_key = $1`, filepath.ToSlash(dedicatedV2Rel)).Scan(&dedicatedV2ID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_sources WHERE item_id = $1::uuid AND state = 'present'`, dedicatedID).Scan(&dedicatedCopies); err != nil {
		t.Fatal(err)
	}
	if dedicatedV2ID != dedicatedID || dedicatedCopies != 2 {
		t.Fatalf("second version added later split dedicated folder: v2Item=%s want=%s copies=%d", dedicatedV2ID, dedicatedID, dedicatedCopies)
	}

	// Now enable TMDB for the flat original-language film.
	var flatID string
	if err := pool.QueryRow(ctx, `SELECT i.id::text FROM items i
		JOIN media_sources m ON m.item_id = i.id
		WHERE m.store_key = $1`, filepath.ToSlash(flatRel)).Scan(&flatID); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/search/movie":
			if r.URL.Query().Get("query") == "Tear de Sal" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{{
						"id":             777,
						"title":          "Saltwater Loom",
						"original_title": "Tear de Sal",
						"release_date":   "2023-06-01",
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/3/movie/777":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             777,
				"title":          "Saltwater Loom",
				"original_title": "Tear de Sal",
				"release_date":   "2023-06-01",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: made, MadeLocation: "made", Key: "test-key", Language: "en-US",
		APIBase: server.URL, ImageBase: server.URL, BackdropBase: server.URL,
		Now: func() time.Time { return now }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: time.Hour,
	}
	for {
		worked, err := enricher.runOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}

	// Rescanning unchanged files preserves the localized title.
	runScan(t, scanner)
	var flatName, flatSort, flatGroup string
	var localName *string
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.local_name FROM items i
		JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, flatID).Scan(&flatName, &flatSort, &flatGroup, &localName); err != nil {
		t.Fatal(err)
	}
	if flatName != "Saltwater Loom" || localName == nil || *localName != "Tear de Sal" {
		t.Fatalf("after rescan: flatName=%q localName=%v, want (Saltwater Loom, Tear de Sal)", flatName, localName)
	}

	// Simulate an older scanner overwriting items.name, sort_name, and sort_group back to
	// local_name during a rolling upgrade while chosen_by_hand is false.
	if _, err := pool.Exec(ctx, `UPDATE items SET name = 'Tear de Sal', sort_name = 'tear de sal', sort_group = 'T' WHERE id = $1::uuid`, flatID); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.local_name FROM items i
		JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, flatID).Scan(&flatName, &flatSort, &flatGroup, &localName); err != nil {
		t.Fatal(err)
	}
	if flatName != "Saltwater Loom" || flatSort != "saltwater loom" || flatGroup != "S" || localName == nil || *localName != "Tear de Sal" {
		t.Fatalf("rolling-upgrade self-heal failed: name=%q sort=%q group=%q local=%v", flatName, flatSort, flatGroup, localName)
	}

	// Targeted folder inspection also self-heals an old-scanner overwrite on a
	// provider-localized title (chosen_by_hand = false).
	if _, err := pool.Exec(ctx, `UPDATE items SET name = 'Tear de Sal', sort_name = 'tear de sal', sort_group = 'T' WHERE id = $1::uuid`, flatID); err != nil {
		t.Fatal(err)
	}
	if err := AddHint(ctx, pool, Hint{Location: "films", Folder: "movies", Kind: HintFolder}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE scan_hints SET settle_after = clock_timestamp() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if didWork, _, err := scanner.runHints(ctx); err != nil || !didWork {
		t.Fatalf("targeted runHints = (didWork=%v, err=%v), want (true, nil)", didWork, err)
	}
	if err := pool.QueryRow(ctx, `SELECT i.name, i.sort_name, i.sort_group, e.local_name FROM items i
		JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, flatID).Scan(&flatName, &flatSort, &flatGroup, &localName); err != nil {
		t.Fatal(err)
	}
	if flatName != "Saltwater Loom" || flatSort != "saltwater loom" || flatGroup != "S" || localName == nil || *localName != "Tear de Sal" {
		t.Fatalf("targeted self-heal failed: name=%q sort=%q group=%q local=%v", flatName, flatSort, flatGroup, localName)
	}

	// Renaming the file on disk clears the stale localized title and displays the new local name.
	renamedRel := filepath.Join("movies", "Tear.Novo.2023.1080p.mkv")
	if err := os.Rename(filepath.Join(filmsDir, flatRel), filepath.Join(filmsDir, renamedRel)); err != nil {
		t.Fatal(err)
	}
	runScan(t, scanner)
	var renamedSearch *string
	if err := pool.QueryRow(ctx, `SELECT i.name, e.local_name, e.search_name FROM items i
		JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, flatID).Scan(&flatName, &localName, &renamedSearch); err != nil {
		t.Fatal(err)
	}
	if flatName != "Tear Novo" || localName != nil || renamedSearch != nil {
		t.Fatalf("after rename: name=%q local=%v search=%v, want (Tear Novo, nil, nil)", flatName, localName, renamedSearch)
	}
}
