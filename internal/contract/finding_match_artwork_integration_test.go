//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/dbtest"
	peoplepkg "jellyscale/internal/people"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

func TestManualMatchArtworkOverridesLocalSidecarsAndResetRestoresThem(t *testing.T) {
	ctx := context.Background()
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

	filmsDir := t.TempDir()
	madeDir := t.TempDir()
	filmsStore := store.NewPosix(filmsDir)
	madeStore := store.NewPosix(madeDir)

	localPosterBytes := testSolidPNG(t, 20, 30, color.RGBA{R: 15, G: 25, B: 35, A: 255})
	localWideBytes := testSolidPNG(t, 40, 20, color.RGBA{R: 45, G: 55, B: 65, A: 255})
	localLogoBytes := testSolidPNG(t, 30, 10, color.RGBA{R: 75, G: 85, B: 95, A: 255})
	chosenPosterBytes := testSolidPNG(t, 20, 30, color.RGBA{R: 220, G: 40, B: 40, A: 255})
	chosenWideBytes := testSolidPNG(t, 40, 20, color.RGBA{R: 40, G: 220, B: 40, A: 255})

	// Put real sidecar files on disk (including clearlogo.png) and verify they are never modified or deleted.
	filmFolder := filepath.Join(filmsDir, "Lantern Point (2004)")
	if err := os.MkdirAll(filmFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	posterDiskPath := filepath.Join(filmFolder, "poster.jpg")
	wideDiskPath := filepath.Join(filmFolder, "fanart.jpg")
	logoDiskPath := filepath.Join(filmFolder, "clearlogo.png")
	for path, data := range map[string][]byte{
		posterDiskPath: localPosterBytes,
		wideDiskPath:   localWideBytes,
		logoDiskPath:   localLogoBytes,
	} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	posterStatBefore, err := os.Stat(posterDiskPath)
	if err != nil {
		t.Fatal(err)
	}
	wideStatBefore, err := os.Stat(wideDiskPath)
	if err != nil {
		t.Fatal(err)
	}
	logoStatBefore, err := os.Stat(logoDiskPath)
	if err != nil {
		t.Fatal(err)
	}

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/101":
			// Both poster and backdrop.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 101, "title": "Crimson Moor", "release_date": "2006-05-01",
				"poster_path": "/p101.png", "backdrop_path": "/w101.png",
			})
		case "/3/movie/102":
			// Poster only (no backdrop).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 102, "title": "Quiet Jetty", "release_date": "2007-06-01",
				"poster_path": "/p102.png",
			})
		case "/3/movie/103":
			// Neither poster nor backdrop.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 103, "title": "Bare Cliff", "release_date": "2008-07-01",
			})
		case "/3/search/movie":
			// Reset returns no automatic match so only local sidecars exist.
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/img/p101.png", "/img/p102.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(chosenPosterBytes)
		case "/img/w101.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(chosenWideBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	sealKey := []byte("01234567890123456789012345678901")
	peopleSvc, err := peoplepkg.New(pool, peoplepkg.Settings{
		Identity: config.Identity{
			Issuer:        "https://id.example.test",
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: matchTestOrigin,
		ClientSecret:  "test-client-secret",
		SealKey:       sealKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	matchSvc := &collection.MatchService{
		Pool:           pool,
		Made:           madeStore,
		MadeLocation:   "made",
		Key:            "test-key",
		SealKey:        sealKey,
		APIBase:        tmdb.URL,
		ImageBase:      tmdb.URL + "/img",
		BackdropBase:   tmdb.URL + "/img",
		MinInterval:    time.Millisecond,
		RequestTimeout: 2 * time.Second,
		OverallTimeout: 5 * time.Second,
		ApplyTimeout:   5 * time.Second,
	}
	apiHandler, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        peopleSvc,
		PublicAddress: matchTestOrigin,
		Match:         matchSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	apiHandler.Ready()
	srv := httptest.NewServer(apiHandler)
	t.Cleanup(srv.Close)

	streamHandler, err := contract.New(&contract.Dependencies{
		DB:            pool,
		PublicAddress: matchTestOrigin,
		Role:          "stream",
		Stores:        map[string]store.Store{"films": filmsStore, "made": madeStore},
		SendProgress:  30 * time.Second,
		Posters:       contract.NewPosterLimits(4, time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	streamHandler.Ready()
	streamSrv := httptest.NewServer(streamHandler)
	t.Cleanup(streamSrv.Close)

	env := &matchTestEnv{t: t, pool: pool, server: srv, client: srv.Client(), match: matchSvc}
	operator := env.newDevice("admin", true, false)

	posterObj, err := filmsStore.Stat(ctx, "Lantern Point (2004)/poster.jpg")
	if err != nil {
		t.Fatal(err)
	}
	wideObj, err := filmsStore.Stat(ctx, "Lantern Point (2004)/fanart.jpg")
	if err != nil {
		t.Fatal(err)
	}

	var filmID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order,
			picture_location, picture_key, picture_version,
			wide_location, wide_key, wide_version, wide_width, wide_height, wide_lettering)
		VALUES (gen_random_uuid(), 'film', 'Lantern Point', 2004, 'film|lantern point|2004|', 'lantern point', 'L', 1, 1,
			'films', 'Lantern Point (2004)/poster.jpg', $1,
			'films', 'Lantern Point (2004)/fanart.jpg', $2, 40, 20, true)
		RETURNING id::text`, posterObj.ETag, wideObj.ETag).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, chosen_by_hand, match_revision)
		VALUES ($1::uuid, 'tmdb', 999, '{"title":"Lantern Point"}'::jsonb, false, 0)`, filmID); err != nil {
		t.Fatal(err)
	}

	localPosterPic := collection.PictureFile{Location: "films", Key: "Lantern Point (2004)/poster.jpg", Version: posterObj.ETag}
	localWidePic := collection.PictureFile{Location: "films", Key: "Lantern Point (2004)/fanart.jpg", Version: wideObj.ETag}
	oldPosterURL := "/api/stream/v1/pictures/" + filmID + "/poster/" + localPosterPic.Digest()
	oldWideURL := "/api/stream/v1/pictures/" + filmID + "/wide/" + localWidePic.Digest()

	readJSON := func(resp *http.Response) map[string]any {
		t.Helper()
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		return out
	}
	fetchPicture := func(path string) (int, []byte) {
		t.Helper()
		resp, err := streamSrv.Client().Get(streamSrv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}

	// Before manual match: automatic match prefers local sidecar files.
	if status, body := fetchPicture(oldPosterURL); status != http.StatusOK || !bytes.Equal(body, localPosterBytes) {
		t.Fatalf("initial local poster = (%d, %d bytes), want (200, %d)", status, len(body), len(localPosterBytes))
	}
	if status, body := fetchPicture(oldWideURL); status != http.StatusOK || !bytes.Equal(body, localWideBytes) {
		t.Fatalf("initial local wide = (%d, %d bytes), want (200, %d)", status, len(body), len(localWideBytes))
	}
	matchState := readJSON(env.get("/api/v1/titles/"+filmID+"/match", &operator, ""))
	if got := matchState["currentMatch"].(map[string]any)["poster"]; got != oldPosterURL {
		t.Fatalf("initial currentMatch.poster = %v, want %q", got, oldPosterURL)
	}

	// Apply 101 (both poster and backdrop).
	applied101 := readJSON(env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match",
		[]byte(`{"providerId":"101","matchVersion":"`+matchState["matchVersion"].(string)+`"}`), &operator, ""))
	poster101, _ := applied101["currentMatch"].(map[string]any)["poster"].(string)
	if poster101 == "" || poster101 == oldPosterURL {
		t.Fatalf("apply 101 currentMatch.poster = %q, want new provider poster link", poster101)
	}
	details101 := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if details101["poster"] != poster101 {
		t.Fatalf("details 101 poster = %v, want %q", details101["poster"], poster101)
	}
	wide101, _ := details101["widePicture"].(map[string]any)
	if wide101 == nil || wide101["link"] == oldWideURL || wide101["lettering"] != false {
		t.Fatalf("details 101 widePicture = %#v, want new non-lettered backdrop", wide101)
	}
	if status, body := fetchPicture(poster101); status != http.StatusOK || !bytes.Equal(body, chosenPosterBytes) {
		t.Fatalf("chosen poster fetch = (%d, %d bytes), want chosen bytes", status, len(body))
	}
	if status, body := fetchPicture(wide101["link"].(string)); status != http.StatusOK || !bytes.Equal(body, chosenWideBytes) {
		t.Fatalf("chosen wide fetch = (%d, %d bytes), want chosen bytes", status, len(body))
	}
	if status, _ := fetchPicture(oldPosterURL); status != http.StatusNotFound {
		t.Fatalf("old local poster after apply 101 = %d, want 404", status)
	}
	if status, _ := fetchPicture(oldWideURL); status != http.StatusNotFound {
		t.Fatalf("old local wide after apply 101 = %d, want 404", status)
	}
	if status, _ := fetchPicture(oldPosterURL + "?w=300"); status != http.StatusNotFound {
		t.Fatalf("old local poster thumbnail after apply 101 = %d, want 404", status)
	}

	// Apply 102 (poster only; no backdrop). Wide picture must be null, never local fanart.jpg.
	applied102 := readJSON(env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match",
		[]byte(`{"providerId":"102","matchVersion":"`+applied101["matchVersion"].(string)+`"}`), &operator, ""))
	details102 := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if details102["widePicture"] != nil {
		t.Fatalf("details 102 widePicture = %#v, want null", details102["widePicture"])
	}
	if status, _ := fetchPicture(oldWideURL); status != http.StatusNotFound {
		t.Fatalf("old local wide after apply 102 = %d, want 404", status)
	}
	if status, _ := fetchPicture(wide101["link"].(string)); status != http.StatusNotFound {
		t.Fatalf("previous chosen wide after apply 102 = %d, want 404", status)
	}

	// Apply 103 (neither poster nor backdrop). Both must be omitted/null.
	applied103 := readJSON(env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match",
		[]byte(`{"providerId":"103","matchVersion":"`+applied102["matchVersion"].(string)+`"}`), &operator, ""))
	if _, present := applied103["currentMatch"].(map[string]any)["poster"]; present {
		t.Fatalf("apply 103 currentMatch.poster present (%v), want omitted", applied103["currentMatch"].(map[string]any)["poster"])
	}
	details103 := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if details103["poster"] != nil || details103["widePicture"] != nil {
		t.Fatalf("details 103 artwork = (poster=%v, wide=%v), want (nil, nil)", details103["poster"], details103["widePicture"])
	}
	list103 := readJSON(env.get("/api/v1/films", &operator, ""))
	filmEntry103 := list103["films"].([]any)[0].(map[string]any)
	if filmEntry103["poster"] != nil || filmEntry103["widePicture"] != nil {
		t.Fatalf("list 103 artwork = %#v, want nil poster and widePicture", filmEntry103)
	}
	if status, _ := fetchPicture(oldPosterURL); status != http.StatusNotFound {
		t.Fatalf("old local poster after apply 103 = %d, want 404", status)
	}

	// Verify local sidecar files on disk were never modified or deleted.
	for _, check := range []struct {
		path   string
		before os.FileInfo
		want   []byte
	}{
		{posterDiskPath, posterStatBefore, localPosterBytes},
		{wideDiskPath, wideStatBefore, localWideBytes},
		{logoDiskPath, logoStatBefore, localLogoBytes},
	} {
		after, err := os.Stat(check.path)
		if err != nil {
			t.Fatalf("sidecar %s disappeared: %v", check.path, err)
		}
		if after.Size() != check.before.Size() || !after.ModTime().Equal(check.before.ModTime()) {
			t.Fatalf("sidecar %s modified: before=(%d, %v) after=(%d, %v)", check.path, check.before.Size(), check.before.ModTime(), after.Size(), after.ModTime())
		}
		got, err := os.ReadFile(check.path)
		if err != nil || !bytes.Equal(got, check.want) {
			t.Fatalf("sidecar %s contents changed", check.path)
		}
	}

	// Reset back to automatic matching: local sidecar picture preference is restored immediately.
	resetResp := env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+applied103["matchVersion"].(string), nil, &operator, "")
	if resetResp.StatusCode != http.StatusOK {
		t.Fatalf("reset status = %d", resetResp.StatusCode)
	}
	resetResp.Body.Close()

	detailsReset := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if detailsReset["poster"] != oldPosterURL {
		t.Fatalf("details after reset poster = %v, want %q", detailsReset["poster"], oldPosterURL)
	}
	wideReset, _ := detailsReset["widePicture"].(map[string]any)
	if wideReset == nil || wideReset["link"] != oldWideURL || wideReset["lettering"] != true {
		t.Fatalf("details after reset widePicture = %#v, want local lettered wide picture", wideReset)
	}
	if status, body := fetchPicture(oldPosterURL); status != http.StatusOK || !bytes.Equal(body, localPosterBytes) {
		t.Fatalf("local poster after reset = (%d, %d bytes), want local bytes", status, len(body))
	}
	if status, body := fetchPicture(oldWideURL); status != http.StatusOK || !bytes.Equal(body, localWideBytes) {
		t.Fatalf("local wide after reset = (%d, %d bytes), want local bytes", status, len(body))
	}
}

func TestApplyMatchRecordSwitchTransientImageDropsStaleArtwork(t *testing.T) {
	ctx := context.Background()
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

	filmsDir := t.TempDir()
	madeDir := t.TempDir()
	filmsStore := store.NewPosix(filmsDir)
	madeStore := store.NewPosix(madeDir)

	localPosterBytes := testSolidPNG(t, 20, 30, color.RGBA{R: 15, G: 25, B: 35, A: 255})
	wrongPosterBytes := testSolidPNG(t, 20, 30, color.RGBA{R: 90, G: 90, B: 90, A: 255})
	chosenPosterBytes := testSolidPNG(t, 20, 30, color.RGBA{R: 220, G: 40, B: 40, A: 255})

	filmFolder := filepath.Join(filmsDir, "Wrong Film (2004)")
	if err := os.MkdirAll(filmFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filmFolder, "poster.jpg"), localPosterBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	posterObj, err := filmsStore.Stat(ctx, "Wrong Film (2004)/poster.jpg")
	if err != nil {
		t.Fatal(err)
	}

	var imageMode atomic.Int32 // 0 = 503 transient, 1 = 404 unavailable, 2 = 200 ok
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 101, "title": "Right Film", "release_date": "2006-05-01",
				"poster_path": "/p101.png",
			})
		case "/img/p101.png":
			switch imageMode.Load() {
			case 0:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 1:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(chosenPosterBytes)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	sealKey := []byte("01234567890123456789012345678901")
	peopleSvc, err := peoplepkg.New(pool, peoplepkg.Settings{
		Identity: config.Identity{
			Issuer:        "https://id.example.test",
			ClientID:      "jellyscale",
			GroupsScope:   "groups",
			GroupsClaim:   "groups",
			OperatorGroup: "operators",
		},
		PublicAddress: matchTestOrigin,
		ClientSecret:  "test-client-secret",
		SealKey:       sealKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	matchSvc := &collection.MatchService{
		Pool:           pool,
		Made:           madeStore,
		MadeLocation:   "made",
		Key:            "test-key",
		SealKey:        sealKey,
		APIBase:        tmdb.URL,
		ImageBase:      tmdb.URL + "/img",
		BackdropBase:   tmdb.URL + "/img",
		MinInterval:    time.Millisecond,
		RequestTimeout: 2 * time.Second,
		OverallTimeout: 5 * time.Second,
		ApplyTimeout:   5 * time.Second,
		Now:            func() time.Time { return now },
	}
	apiHandler, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        peopleSvc,
		PublicAddress: matchTestOrigin,
		Match:         matchSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	apiHandler.Ready()
	srv := httptest.NewServer(apiHandler)
	t.Cleanup(srv.Close)

	streamHandler, err := contract.New(&contract.Dependencies{
		DB:            pool,
		PublicAddress: matchTestOrigin,
		Role:          "stream",
		Stores:        map[string]store.Store{"films": filmsStore, "made": madeStore},
		SendProgress:  30 * time.Second,
		Posters:       contract.NewPosterLimits(4, time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	streamHandler.Ready()
	streamSrv := httptest.NewServer(streamHandler)
	t.Cleanup(streamSrv.Close)

	env := &matchTestEnv{t: t, pool: pool, server: srv, client: srv.Client(), match: matchSvc}
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order,
			picture_location, picture_key, picture_version)
		VALUES (gen_random_uuid(), 'film', 'Wrong Film', 2004, 'film|wrong film|2004|', 'wrong film', 'W', 1, 1,
			'films', 'Wrong Film (2004)/poster.jpg', $1)
		RETURNING id::text`, posterObj.ETag).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, chosen_by_hand, match_revision)
		VALUES ($1::uuid, 'tmdb', 999, '{"title":"Wrong Film"}'::jsonb, false, 0)`, filmID); err != nil {
		t.Fatal(err)
	}
	wrongKey := "metadata/posters/" + filmID + "/wrong999.png"
	if err := madeStore.Put(ctx, wrongKey, bytes.NewReader(wrongPosterBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1::uuid, 'poster', '/wrong999.png', 'made', $2, 'wrong999sha', 20, 30, $3)`, filmID, wrongKey, now); err != nil {
		t.Fatal(err)
	}
	localPosterURL := "/api/stream/v1/pictures/" + filmID + "/poster/" + (collection.PictureFile{Location: "films", Key: "Wrong Film (2004)/poster.jpg", Version: posterObj.ETag}).Digest()
	wrongPosterURL := "/api/stream/v1/pictures/" + filmID + "/poster/" + (collection.PictureFile{Location: "made", Key: wrongKey, Version: "wrong999sha", Immutable: true}).Digest()

	readJSON := func(resp *http.Response) map[string]any {
		t.Helper()
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode json: %v", err)
		}
		return out
	}
	fetchPicture := func(path string) (int, []byte) {
		t.Helper()
		resp, err := streamSrv.Client().Get(streamSrv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}

	cur := readJSON(env.get("/api/v1/titles/"+filmID+"/match", &operator, ""))

	// Switch from record 999 to record 101 while /img/p101.png returns 503.
	applied := readJSON(env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match",
		[]byte(`{"providerId":"101","matchVersion":"`+cur["matchVersion"].(string)+`"}`), &operator, ""))
	if _, present := applied["currentMatch"].(map[string]any)["poster"]; present {
		t.Fatalf("apply with transient 503 on record switch leaked poster: %#v", applied["currentMatch"])
	}
	details := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if details["poster"] != nil {
		t.Fatalf("details poster after transient 503 on record switch = %v, want nil", details["poster"])
	}
	if status, _ := fetchPicture(wrongPosterURL); status != http.StatusNotFound {
		t.Fatalf("old wrong-record poster after switch = %d, want 404", status)
	}
	if status, _ := fetchPicture(localPosterURL); status != http.StatusNotFound {
		t.Fatalf("old local poster after switch = %d, want 404", status)
	}
	var picCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM title_provider_pictures WHERE item_id = $1::uuid`, filmID).Scan(&picCount); err != nil || picCount != 0 {
		t.Fatalf("expected stale provider picture rows deleted on record switch, count=%d err=%v", picCount, err)
	}
	var nextRefresh time.Time
	if err := pool.QueryRow(ctx, `SELECT next_refresh_at FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&nextRefresh); err != nil {
		t.Fatal(err)
	}
	if nextRefresh.After(now) {
		t.Fatalf("expected immediate retry next_refresh_at <= %v, got %v", now, nextRefresh)
	}

	// Worker retry hitting 404 must leave poster omitted rather than keeping wrong record 999's poster.
	runEnricherUntilRefreshed := func(label string, expectedRefreshAfter time.Time) {
		t.Helper()
		workerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		enricher := &collection.Enricher{
			Pool:           pool,
			Made:           madeStore,
			MadeLocation:   "made",
			Key:            "test-key",
			APIBase:        tmdb.URL,
			ImageBase:      tmdb.URL + "/img",
			BackdropBase:   tmdb.URL + "/img",
			MinInterval:    time.Millisecond,
			RequestTimeout: 2 * time.Second,
			Poll:           15 * time.Millisecond,
			Now:            func() time.Time { return now },
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			enricher.Run(workerCtx)
		}()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var refreshedAt *time.Time
			if err := pool.QueryRow(workerCtx, `SELECT next_refresh_at FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&refreshedAt); err != nil {
				cancel()
				<-done
				t.Fatalf("%s: query next_refresh_at: %v", label, err)
			}
			if refreshedAt != nil && refreshedAt.After(expectedRefreshAfter) {
				cancel()
				<-done
				return
			}
			select {
			case <-workerCtx.Done():
				<-done
				t.Fatalf("%s: timed out waiting for worker refresh", label)
			case <-ticker.C:
			}
		}
	}

	imageMode.Store(1)
	runEnricherUntilRefreshed("worker 404 retry", now)
	detailsAfter404 := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	if detailsAfter404["poster"] != nil {
		t.Fatalf("details poster after worker 404 retry = %v, want nil", detailsAfter404["poster"])
	}
	if status, _ := fetchPicture(wrongPosterURL); status != http.StatusNotFound {
		t.Fatalf("wrong-record poster after worker 404 retry = %d, want 404", status)
	}

	// Once the provider image recovers (200), the next refresh fetches and serves record 101's poster.
	imageMode.Store(2)
	if _, err := pool.Exec(ctx, `UPDATE title_enrichment SET next_refresh_at = $2 WHERE item_id = $1::uuid`, filmID, now); err != nil {
		t.Fatal(err)
	}
	runEnricherUntilRefreshed("worker 200 retry", now)
	detailsAfter200 := readJSON(env.get("/api/v1/titles/"+filmID, &operator, ""))
	poster101, _ := detailsAfter200["poster"].(string)
	if poster101 == "" || poster101 == wrongPosterURL || poster101 == localPosterURL {
		t.Fatalf("details poster after worker recovery = %q, want record 101 poster", poster101)
	}
	if status, body := fetchPicture(poster101); status != http.StatusOK || !bytes.Equal(body, chosenPosterBytes) {
		t.Fatalf("recovered record 101 poster = (%d, %d bytes), want chosen bytes", status, len(body))
	}
}
