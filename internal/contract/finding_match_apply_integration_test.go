//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

func testSolidPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (env *matchTestEnv) send(method, path string, body []byte, device *matchTestDevice, originOverride string) *http.Response {
	env.t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, env.server.URL+path, reader)
	if err != nil {
		env.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if device != nil {
		if device.web {
			req.AddCookie(&http.Cookie{Name: "__Host-jellyscale", Value: device.credential})
			req.Header.Set("Jellyscale-Page-Key", device.pageKey)
			if originOverride == "" {
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				req.Header.Set("Origin", matchTestOrigin)
			} else {
				req.Header.Set("Sec-Fetch-Site", originOverride)
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+device.credential)
		}
	}
	resp, err := env.client.Do(req)
	if err != nil {
		env.t.Fatal(err)
	}
	return resp
}

func TestApplyAndResetFilmMatchUpdatesEverythingAndPreservesIdentity(t *testing.T) {
	ctx := context.Background()
	madeDir := t.TempDir()
	made := store.NewPosix(madeDir)

	posterOld := testSolidPNG(t, 20, 30, color.RGBA{R: 10, G: 10, B: 10, A: 255})
	posterNew := testSolidPNG(t, 20, 30, color.RGBA{R: 200, G: 20, B: 20, A: 255})
	wideOld := testSolidPNG(t, 40, 20, color.RGBA{R: 20, G: 20, B: 20, A: 255})
	wideNew := testSolidPNG(t, 40, 20, color.RGBA{R: 20, G: 200, B: 20, A: 255})

	var failNew atomic.Bool
	var clashFail atomic.Bool
	var providerDown atomic.Bool

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if providerDown.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/3/movie/222":
			if failNew.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             222,
				"title":          "Amber Beacon",
				"original_title": "Amber Beacon",
				"release_date":   "2008-04-02",
				"runtime":        112,
				"overview":       "Chosen overview.",
				"genres":         []map[string]any{{"name": "Drama"}},
				"poster_path":    "/poster-new.png",
				"backdrop_path":  "/wide-new.png",
				"credits": map[string]any{
					"crew": []map[string]any{{"job": "Director", "name": "Director Chosen"}},
					"cast": []map[string]any{{"name": "Performer Zest"}},
				},
			})
		case "/3/movie/111":
			if clashFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            111,
				"title":         "Wrong Wharf",
				"release_date":  "1995-07-01",
				"overview":      "File ID record overview.",
				"poster_path":   "/poster-old.png",
				"backdrop_path": "/wide-old.png",
			})
		case "/3/movie/999":
			w.WriteHeader(http.StatusNotFound)
		case "/img/poster-old.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(posterOld)
		case "/img/poster-new.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(posterNew)
		case "/img/wide-old.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(wideOld)
		case "/img/wide-new.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(wideNew)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
		svc.ImageBase = tmdb.URL + "/img"
		svc.BackdropBase = tmdb.URL + "/img"
		svc.Made = made
		svc.MadeLocation = "made"
	})
	operator := env.newDevice("admin", true, false)
	viewer := env.newDevice("viewer", false, false)
	webOp := env.newDevice("web-admin", true, true)

	// Seed a film carrying an explicit TMDB ID 111 plus a second film for sort verification.
	var filmID, otherFilmID, sourceID, readingID, profileID, collectionID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, tmdb_id, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Middle Pier', 2000, 'film|middle pier|2000|', 'middle pier', 'M', '111', 1, 1)
		RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Harbour Dawn', 2004, 'film|harbour dawn|2004|', 'harbour dawn', 'H', 2, 2)
		RETURNING id::text`).Scan(&otherFilmID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, size, state)
		VALUES (gen_random_uuid(), $1::uuid, 'films', 'Middle Pier (2000) {tmdb-111}/Middle.Pier.2000.{tmdb-111}.mkv', 'etag1', 'etag1', 1234, 'present')
		RETURNING id::text`, filmID).Scan(&sourceID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, container, length_ms, reader)
		VALUES (gen_random_uuid(), 'video', $1::uuid, 'etag1', 'read', 'mkv', 6000000, 1)
		RETURNING id::text`, sourceID).Scan(&readingID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, sourceID, readingID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, fetched_at, next_refresh_at)
		VALUES ($1::uuid, 'tmdb', 111, '{"title":"Wrong Wharf","year":1995,"description":"Old overview."}'::jsonb, now(), now() + interval '7 days')`, filmID); err != nil {
		t.Fatal(err)
	}
	if err := made.Put(ctx, "metadata/posters/"+filmID+"/oldposter.png", bytes.NewReader(posterOld)); err != nil {
		t.Fatal(err)
	}
	if err := made.Put(ctx, "metadata/backdrops/"+filmID+"/oldwide.png", bytes.NewReader(wideOld)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES
		($1::uuid, 'poster', '/poster-old.png', 'made', $2, 'oldpostersha', 20, 30, now()),
		($1::uuid, 'wide', '/wide-old.png', 'made', $3, 'oldwidesha', 40, 20, now())`,
		filmID, "metadata/posters/"+filmID+"/oldposter.png", "metadata/backdrops/"+filmID+"/oldwide.png"); err != nil {
		t.Fatal(err)
	}

	// Seed viewer state: history, progress, personal collection, and track picks.
	if err := env.pool.QueryRow(ctx, `SELECT id::text FROM profiles WHERE name = 'viewer'`).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms, played_at)
		VALUES ($1::uuid, $2::uuid, 180000, now())`, profileID, filmID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO profile_collections (profile_id, name) VALUES ($1::uuid, 'Keepers') RETURNING id::text`, profileID).Scan(&collectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO profile_collection_items (collection_id, title_id, position) VALUES ($1::uuid, $2::uuid, 0)`, collectionID, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id)
		VALUES ($1::uuid, $2::uuid, 'track-a1')`, profileID, filmID); err != nil {
		t.Fatal(err)
	}

	readMatch := func(id string) map[string]any {
		t.Helper()
		resp := env.get("/api/v1/titles/"+id+"/match", &operator, "")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET match = %d %s", resp.StatusCode, b)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	initial := readMatch(filmID)
	v1 := initial["matchVersion"].(string)
	oldPoster := initial["currentMatch"].(map[string]any)["poster"].(string)
	// Pre-pick fileId reports the file/folder ID target before any hand pick with clashes=false.
	preFileID, ok := initial["fileId"].(map[string]any)
	if !ok || preFileID["tmdbId"].(string) != "111" || preFileID["providerId"].(string) != "111" || preFileID["title"].(string) != "Wrong Wharf" || preFileID["clashes"].(bool) {
		t.Fatalf("pre-pick fileId = %#v, want tmdbId=111 providerId=111 title='Wrong Wharf' clashes=false", initial["fileId"])
	}

	// Authorization & origin checks.
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), nil, "")); code != 401 || reason != "not-signed-in" {
		t.Fatalf("unauth PUT = %d %s", code, reason)
	}
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &viewer, "")); code != 403 || reason != "operator-required" {
		t.Fatalf("viewer PUT = %d %s", code, reason)
	}
	if code, reason, _ := readRefusal(t, env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+v1, nil, &viewer, "")); code != 403 || reason != "operator-required" {
		t.Fatalf("viewer DELETE = %d %s", code, reason)
	}
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &webOp, "cross-site")); code != 403 || reason != "wrong-origin" {
		t.Fatalf("cross-origin PUT = %d %s", code, reason)
	}

	// Input validation checks.
	for _, body := range []string{
		`{}`,
		`{"providerId":"0","matchVersion":"` + v1 + `"}`,
		`{"providerId":"../../x","matchVersion":"` + v1 + `"}`,
		`{"provider":"imdb","providerId":"222","matchVersion":"` + v1 + `"}`,
		`{"providerId":"222","matchVersion":"bad"}`,
	} {
		if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(body), &operator, "")); code != 400 || reason != "invalid-request" {
			t.Errorf("invalid body %s -> %d %s, want 400 invalid-request", body, code, reason)
		}
	}

	// Unknown provider record -> 404 match-not-found, untouched.
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"999","matchVersion":"`+v1+`"}`), &operator, "")); code != 404 || reason != "match-not-found" {
		t.Fatalf("unknown providerId = %d %s, want 404 match-not-found", code, reason)
	}

	// Provider outage -> 503 metadata-provider-unavailable, untouched.
	failNew.Store(true)
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")); code != 503 || reason != "metadata-provider-unavailable" {
		t.Fatalf("provider failure = %d %s, want 503 metadata-provider-unavailable", code, reason)
	}
	failNew.Store(false)
	if after := readMatch(filmID); after["chosenByHand"].(bool) || after["name"].(string) != "Middle Pier" {
		t.Fatalf("provider failure modified state: %+v", after)
	}

	// Apply chosen match 222 over file ID 111.
	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"provider":"tmdb","providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")
	if applyResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(applyResp.Body)
		t.Fatalf("apply PUT = %d %s", applyResp.StatusCode, b)
	}
	if !strings.Contains(applyResp.Header.Get("Cache-Control"), "no-store") {
		t.Errorf("apply response missing no-store")
	}
	var applied map[string]any
	if err := json.NewDecoder(applyResp.Body).Decode(&applied); err != nil {
		t.Fatal(err)
	}
	applyResp.Body.Close()

	if applied["titleId"].(string) != filmID {
		t.Errorf("titleId changed: %v", applied["titleId"])
	}
	if applied["name"].(string) != "Amber Beacon" || int(applied["year"].(float64)) != 2008 {
		t.Errorf("applied name/year = %v / %v, want Amber Beacon / 2008", applied["name"], applied["year"])
	}
	if !applied["chosenByHand"].(bool) {
		t.Errorf("chosenByHand = false, want true")
	}
	v2 := applied["matchVersion"].(string)
	if v2 == v1 {
		t.Errorf("matchVersion did not advance on apply")
	}
	newPoster := applied["currentMatch"].(map[string]any)["poster"].(string)
	if newPoster == oldPoster {
		t.Errorf("poster URL did not change: %s", newPoster)
	}
	fileIDInfo, ok := applied["fileId"].(map[string]any)
	if !ok || fileIDInfo["tmdbId"].(string) != "111" || fileIDInfo["title"].(string) != "Wrong Wharf" || int(fileIDInfo["year"].(float64)) != 1995 || !fileIDInfo["clashes"].(bool) {
		t.Fatalf("fileId = %#v, want tmdbId=111 title='Wrong Wharf' year=1995 clashes=true", applied["fileId"])
	}

	// getTitleMatch must still report the clash with title/year while TMDB is completely down.
	providerDown.Store(true)
	duringOutage := readMatch(filmID)
	outageFileID := duringOutage["fileId"].(map[string]any)
	if outageFileID["title"].(string) != "Wrong Wharf" || int(outageFileID["year"].(float64)) != 1995 || !outageFileID["clashes"].(bool) {
		t.Fatalf("getTitleMatch during outage lost fileId info: %#v", outageFileID)
	}
	providerDown.Store(false)

	// Old poster row is replaced (retired object removal is handled safely by asset_sweep).
	var posterKey string
	if err := env.pool.QueryRow(ctx, `SELECT key FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = 'poster'`, filmID).Scan(&posterKey); err != nil {
		t.Fatal(err)
	}
	if posterKey == "metadata/posters/"+filmID+"/oldposter.png" {
		t.Errorf("old poster row was not replaced after apply")
	}

	// Sort by name and year immediately reflect "Amber Beacon" (2008).
	listResp := env.get("/api/v1/films?sort=name&order=asc", &viewer, "")
	var listBody struct {
		Films []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Year int    `json:"year"`
		} `json:"films"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&listBody); err != nil {
		t.Fatal(err)
	}
	listResp.Body.Close()
	if len(listBody.Films) != 2 || listBody.Films[0].ID != filmID || listBody.Films[0].Name != "Amber Beacon" || listBody.Films[0].Year != 2008 {
		t.Fatalf("sorted films by name = %+v, want Amber Beacon first", listBody.Films)
	}
	yearResp := env.get("/api/v1/films?sort=year&order=desc", &viewer, "")
	var yearBody struct {
		Films []struct {
			ID string `json:"id"`
		} `json:"films"`
	}
	_ = json.NewDecoder(yearResp.Body).Decode(&yearBody)
	yearResp.Body.Close()
	if len(yearBody.Films) != 2 || yearBody.Films[0].ID != filmID {
		t.Fatalf("sorted films by year desc = %+v, want %s first", yearBody.Films, filmID)
	}

	// Search finds by new name and new cast immediately.
	for _, q := range []string{"Amber+Beacon", "Performer+Zest"} {
		sResp := env.get("/api/v1/search?q="+q, &viewer, "")
		var sBody struct {
			Entries []struct {
				Film *struct {
					ID string `json:"id"`
				} `json:"film"`
			} `json:"entries"`
		}
		if err := json.NewDecoder(sResp.Body).Decode(&sBody); err != nil {
			t.Fatal(err)
		}
		sResp.Body.Close()
		if len(sBody.Entries) != 1 || sBody.Entries[0].Film == nil || sBody.Entries[0].Film.ID != filmID {
			t.Fatalf("search %q = %+v, want %s", q, sBody.Entries, filmID)
		}
	}

	// Stale matchVersion v1 refused with 409 match-changed.
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"111","matchVersion":"`+v1+`"}`), &operator, "")); code != 409 || reason != "match-changed" {
		t.Fatalf("stale PUT = %d %s, want 409 match-changed", code, reason)
	}
	if code, reason, _ := readRefusal(t, env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+v1, nil, &operator, "")); code != 409 || reason != "match-changed" {
		t.Fatalf("stale DELETE = %d %s, want 409 match-changed", code, reason)
	}

	// Verify watch history, progress, collections, track picks, readings, and media_sources are unchanged.
	var posMs int64
	var playedAt *time.Time
	if err := env.pool.QueryRow(ctx, `SELECT position_ms, played_at FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`, profileID, filmID).Scan(&posMs, &playedAt); err != nil || posMs != 180000 || playedAt == nil {
		t.Fatalf("watch place changed: (%d, %v, %v)", posMs, playedAt, err)
	}
	var inCol, hasPick, hasSource, hasReading int
	_ = env.pool.QueryRow(ctx, `SELECT count(*) FROM profile_collection_items WHERE collection_id = $1::uuid AND title_id = $2::uuid`, collectionID, filmID).Scan(&inCol)
	_ = env.pool.QueryRow(ctx, `SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid AND audio_track_id = 'track-a1'`, profileID, filmID).Scan(&hasPick)
	_ = env.pool.QueryRow(ctx, `SELECT count(*) FROM media_sources WHERE item_id = $1::uuid AND id = $2::uuid`, filmID, sourceID).Scan(&hasSource)
	_ = env.pool.QueryRow(ctx, `SELECT count(*) FROM readings WHERE id = $1::uuid`, readingID).Scan(&hasReading)
	if inCol != 1 || hasPick != 1 || hasSource != 1 || hasReading != 1 {
		t.Fatalf("preserved state lost: col=%d pick=%d source=%d reading=%d", inCol, hasPick, hasSource, hasReading)
	}

	// Return to automatic: immediately restores file name/year and file ID 111 decides again.
	resetResp := env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+v2, nil, &operator, "")
	if resetResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resetResp.Body)
		t.Fatalf("reset DELETE = %d %s", resetResp.StatusCode, b)
	}
	var reset map[string]any
	if err := json.NewDecoder(resetResp.Body).Decode(&reset); err != nil {
		t.Fatal(err)
	}
	resetResp.Body.Close()
	if reset["chosenByHand"].(bool) {
		t.Fatalf("reset did not clear manual flag: %+v", reset)
	}
	resetFileID, ok := reset["fileId"].(map[string]any)
	if !ok || resetFileID["tmdbId"].(string) != "111" || resetFileID["providerId"].(string) != "111" || resetFileID["clashes"].(bool) {
		t.Fatalf("reset fileId = %#v, want tmdbId=111 providerId=111 clashes=false", reset["fileId"])
	}
	if reset["name"].(string) != "Middle Pier" || int(reset["year"].(float64)) != 2000 {
		t.Fatalf("reset did not restore file name/year: %v / %v", reset["name"], reset["year"])
	}
	if reset["currentMatch"].(map[string]any)["providerId"].(string) != "111" {
		t.Fatalf("reset did not re-apply file ID 111: %+v", reset["currentMatch"])
	}
	v3 := reset["matchVersion"].(string)
	if v3 == v1 || v3 == v2 {
		t.Fatalf("ABA guard failed: v1=%s v2=%s v3=%s", v1, v2, v3)
	}
	// Stale v1 still refused after reset (ABA protection).
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")); code != 409 || reason != "match-changed" {
		t.Fatalf("ABA stale PUT = %d %s, want 409 match-changed", code, reason)
	}
}

func TestApplyShowMatchUpdatesEpisodesAndClearsMissingEpisodeDetails(t *testing.T) {
	ctx := context.Background()
	made := store.NewPosix(t.TempDir())
	stillOld := testSolidPNG(t, 32, 18, color.RGBA{R: 15, G: 15, B: 15, A: 255})
	stillNew := testSolidPNG(t, 32, 18, color.RGBA{R: 220, G: 120, B: 20, A: 255})

	var failEp atomic.Bool
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/tv/555":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             555,
				"name":           "Chosen Harbour",
				"first_air_date": "2021-01-10",
				"overview":       "Chosen show synopsis.",
				"created_by":     []map[string]any{{"name": "Creator B"}},
				"aggregate_credits": map[string]any{
					"cast": []map[string]any{{"name": "Lead B"}},
				},
			})
		case "/3/tv/555/season/1/episode/1":
			if failEp.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         55501,
				"overview":   "Chosen episode one.",
				"still_path": "/still-new.png",
			})
		case "/3/tv/555/season/1/episode/2":
			// Chosen show lacks episode 2.
			w.WriteHeader(http.StatusNotFound)
		case "/img/still-new.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(stillNew)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
		svc.ImageBase = tmdb.URL + "/img"
		svc.BackdropBase = tmdb.URL + "/img"
		svc.Made = made
		svc.MadeLocation = "made"
	})
	operator := env.newDevice("admin", true, false)

	var showID, seasonID, ep1ID, ep2ID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'show', 'Wrong Show', 2010, 'show|wrong show|2010|', 'wrong show', 'W', 1, 1) RETURNING id::text`).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, created)
		VALUES (gen_random_uuid(), 'season', $1::uuid, 1, 2) RETURNING id::text`, showID).Scan(&seasonID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, episode, name, created)
		VALUES (gen_random_uuid(), 'episode', $1::uuid, 1, 1, 'Pilot', 3) RETURNING id::text`, seasonID).Scan(&ep1ID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, episode, name, created)
		VALUES (gen_random_uuid(), 'episode', $1::uuid, 1, 2, 'Extra', 4) RETURNING id::text`, seasonID).Scan(&ep2ID); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []string{ep1ID, ep2ID} {
		var srcID, rdID string
		if err := env.pool.QueryRow(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, size, state)
			VALUES (gen_random_uuid(), $1::uuid, 'films', $2, 'e1', 'e1', 500, 'present') RETURNING id::text`, ep, "Wrong Show/"+ep+".mkv").Scan(&srcID); err != nil {
			t.Fatal(err)
		}
		if err := env.pool.QueryRow(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, container, length_ms, reader)
			VALUES (gen_random_uuid(), 'video', $1::uuid, 'e1', 'read', 'mkv', 1800000, 1) RETURNING id::text`, srcID).Scan(&rdID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.Exec(ctx, `UPDATE media_sources SET reading_id = $2::uuid WHERE id = $1::uuid`, srcID, rdID); err != nil {
			t.Fatal(err)
		}
		oldKey := "metadata/stills/" + ep + "/old.png"
		if err := made.Put(ctx, oldKey, bytes.NewReader(stillOld)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, still_location, still_key, still_version, still_sha256, still_at)
			VALUES ($1::uuid, 'tmdb', 1001, '{"description":"Old show episode."}'::jsonb, 'made', $2, 'oldsha', 'oldsha', now())`, ep, oldKey); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts)
		VALUES ($1::uuid, 'tmdb', 100, '{"title":"Wrong Show","description":"Old show."}'::jsonb)`, showID); err != nil {
		t.Fatal(err)
	}

	resp := env.get("/api/v1/titles/"+showID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()
	v1 := cur["matchVersion"].(string)

	// Episode provider error aborts without changing show or episodes.
	failEp.Store(true)
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+showID+"/match", []byte(`{"providerId":"555","matchVersion":"`+v1+`"}`), &operator, "")); code != 503 || reason != "metadata-provider-unavailable" {
		t.Fatalf("episode provider error = %d %s, want 503 metadata-provider-unavailable", code, reason)
	}
	failEp.Store(false)
	var ep1Desc string
	_ = env.pool.QueryRow(ctx, `SELECT facts->>'description' FROM title_enrichment WHERE item_id = $1::uuid`, ep1ID).Scan(&ep1Desc)
	if ep1Desc != "Old show episode." {
		t.Fatalf("episode provider failure modified ep1 facts: %q", ep1Desc)
	}

	// Successful apply updates ep1 and clears ep2 while keeping ep2 listed and playable.
	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+showID+"/match", []byte(`{"providerId":"555","matchVersion":"`+v1+`"}`), &operator, "")
	if applyResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(applyResp.Body)
		t.Fatalf("apply show = %d %s", applyResp.StatusCode, b)
	}
	applyResp.Body.Close()

	var ep1StillSHA *string
	if err := env.pool.QueryRow(ctx, `SELECT facts->>'description', still_sha256 FROM title_enrichment WHERE item_id = $1::uuid`, ep1ID).Scan(&ep1Desc, &ep1StillSHA); err != nil {
		t.Fatal(err)
	}
	if ep1Desc != "Chosen episode one." || ep1StillSHA == nil || *ep1StillSHA == "oldsha" {
		t.Fatalf("ep1 not updated cleanly: desc=%q still=%v", ep1Desc, ep1StillSHA)
	}
	var ep2Facts, ep2Still *string
	var ep2Hidden *time.Time
	if err := env.pool.QueryRow(ctx, `SELECT e.facts::text, e.still_key, i.hidden_since
		FROM items i LEFT JOIN title_enrichment e ON e.item_id = i.id WHERE i.id = $1::uuid`, ep2ID).Scan(&ep2Facts, &ep2Still, &ep2Hidden); err != nil {
		t.Fatal(err)
	}
	if ep2Facts != nil || ep2Still != nil {
		t.Fatalf("ep2 kept old show details/still: facts=%v still=%v", ep2Facts, ep2Still)
	}
	if ep2Hidden != nil {
		t.Fatalf("ep2 was hidden instead of staying listed and playable")
	}
}

func TestConcurrentApplyOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	var hits atomic.Int32
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 2 {
			close(gate)
		}
		<-gate
		switch r.URL.Path {
		case "/3/movie/10":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 10, "title": "First Choice", "release_date": "2001-01-01"})
		case "/3/movie/20":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 20, "title": "Second Choice", "release_date": "2002-01-01"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Race Film', 2000, 'film|race film|2000|', 'race film', 'R', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	resp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()
	v1 := cur["matchVersion"].(string)

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	reasons := make([]string, 2)
	for i, pid := range []string{"10", "20"} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			r := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"`+id+`","matchVersion":"`+v1+`"}`), &operator, "")
			defer r.Body.Close()
			statuses[idx] = r.StatusCode
			if r.StatusCode != http.StatusOK {
				var parsed struct {
					Reason string `json:"reason"`
				}
				_ = json.NewDecoder(r.Body).Decode(&parsed)
				reasons[idx] = parsed.Reason
			}
		}(i, pid)
	}
	wg.Wait()

	wins := 0
	conflicts := 0
	for i, code := range statuses {
		if code == http.StatusOK {
			wins++
		} else if code == http.StatusConflict && reasons[i] == "match-changed" {
			conflicts++
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent apply statuses=%v reasons=%v, want one 200 and one 409 match-changed", statuses, reasons)
	}
}

func TestApplyMatchWithoutKeyRefusesAndResetWithoutKeyRestoresLocal(t *testing.T) {
	ctx := context.Background()
	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = ""
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Manual Override', 2022, 'film|original local|1999|', 'manual override', 'M', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, chosen_by_hand, match_revision, local_name, local_year, search_name)
		VALUES ($1::uuid, 'tmdb', 555, '{"title":"Manual Override"}'::jsonb, true, 1, 'Original Local', 1999, 'manual override')`, filmID); err != nil {
		t.Fatal(err)
	}

	resp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()
	v1 := cur["matchVersion"].(string)

	// Applying without a provider key refuses 503 metadata-provider-not-configured.
	if code, reason, _ := readRefusal(t, env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")); code != 503 || reason != "metadata-provider-not-configured" {
		t.Fatalf("no-key PUT = %d %s, want 503 metadata-provider-not-configured", code, reason)
	}

	// Resetting without a provider key still restores local name/year and clears the manual match.
	resetResp := env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+v1, nil, &operator, "")
	if resetResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resetResp.Body)
		t.Fatalf("no-key DELETE = %d %s", resetResp.StatusCode, b)
	}
	var reset map[string]any
	_ = json.NewDecoder(resetResp.Body).Decode(&reset)
	resetResp.Body.Close()
	if reset["chosenByHand"].(bool) || reset["name"].(string) != "Original Local" || int(reset["year"].(float64)) != 1999 || reset["currentMatch"] != nil {
		t.Fatalf("no-key reset = %+v", reset)
	}
}

func TestApplyMatchDegradesGracefullyWhenClashLookupFails(t *testing.T) {
	ctx := context.Background()
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Chosen One", "release_date": "2010-02-03"})
		case "/3/movie/111":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
		svc.ImageBase = tmdb.URL
		svc.BackdropBase = tmdb.URL
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, tmdb_id, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Clashing Film', 2000, 'film|clashing film|2000|', 'clashing film', 'C', '111', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	resp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()
	v1 := cur["matchVersion"].(string)

	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")
	if applyResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(applyResp.Body)
		t.Fatalf("apply with failing clash lookup = %d %s", applyResp.StatusCode, b)
	}
	var applied map[string]any
	_ = json.NewDecoder(applyResp.Body).Decode(&applied)
	applyResp.Body.Close()
	fileIDInfo, ok := applied["fileId"].(map[string]any)
	if !ok || fileIDInfo["tmdbId"].(string) != "111" || !fileIDInfo["clashes"].(bool) {
		t.Fatalf("expected degraded fileId with tmdbId=111 clashes=true, got %#v", applied["fileId"])
	}
	if _, hasTitle := fileIDInfo["title"]; hasTitle {
		t.Fatalf("expected omitted title on degraded fileId, got %#v", fileIDInfo)
	}
	// Verify transient lookup failure was NOT cached as resolved in clash_info.
	var clashInfo *string
	if err := env.pool.QueryRow(ctx, `SELECT clash_info::text FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&clashInfo); err != nil {
		t.Fatal(err)
	}
	if clashInfo != nil {
		t.Fatalf("transient lookup failure was cached in clash_info: %s", *clashInfo)
	}
}

func TestApplyAndResetLargeShowOnDefaultPool(t *testing.T) {
	ctx := context.Background()
	made := store.NewPosix(t.TempDir())
	poster := testSolidPNG(t, 20, 30, color.RGBA{R: 50, G: 60, B: 200, A: 255})
	still := testSolidPNG(t, 32, 18, color.RGBA{R: 200, G: 60, B: 50, A: 255})

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/800":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 800, "name": "Long Harbour", "first_air_date": "2019-01-01", "poster_path": "/poster.png"})
		case strings.HasPrefix(r.URL.Path, "/3/tv/800/season/1/episode/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 80001, "overview": "Episode detail.", "still_path": "/still.png"})
		case r.URL.Path == "/img/poster.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(poster)
		case r.URL.Path == "/img/still.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(still)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
		svc.ImageBase = tmdb.URL + "/img"
		svc.BackdropBase = tmdb.URL + "/img"
		svc.Made = made
		svc.MadeLocation = "made"
		svc.MaxSyncEpisodes = 20
		svc.EpisodeBudget = 10 * time.Second
	})
	operator := env.newDevice("admin", true, false)

	var showID, seasonID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, tmdb_id, created, added_order)
		VALUES (gen_random_uuid(), 'show', 'Long Harbour', 2019, 'show|long harbour|2019|', 'long harbour', 'L', '800', 1, 1) RETURNING id::text`).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, season, created)
		VALUES (gen_random_uuid(), 'season', $1::uuid, 1, 2) RETURNING id::text`, showID).Scan(&seasonID); err != nil {
		t.Fatal(err)
	}
	for ep := 1; ep <= 18; ep++ {
		if _, err := env.pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, season, episode, name, created)
			VALUES (gen_random_uuid(), 'episode', $1::uuid, 1, $2, 'Ep', $3)`, seasonID, ep, 2+ep); err != nil {
			t.Fatal(err)
		}
	}

	curResp := env.get("/api/v1/titles/"+showID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(curResp.Body).Decode(&cur)
	curResp.Body.Close()
	v1 := cur["matchVersion"].(string)

	// Apply 18-episode show with poster + 18 stills on the default 16-connection pool.
	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+showID+"/match", []byte(`{"providerId":"800","matchVersion":"`+v1+`"}`), &operator, "")
	if applyResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(applyResp.Body)
		t.Fatalf("large show apply = %d %s", applyResp.StatusCode, b)
	}
	var applied map[string]any
	_ = json.NewDecoder(applyResp.Body).Decode(&applied)
	applyResp.Body.Close()
	v2 := applied["matchVersion"].(string)

	// Concurrent unrelated GET succeeds.
	checkResp := env.get("/api/v1/titles/"+showID+"/match", &operator, "")
	checkResp.Body.Close()
	if checkResp.StatusCode != http.StatusOK {
		t.Fatalf("GET after large show apply = %d", checkResp.StatusCode)
	}

	// Resetting the same 18-episode show also completes without exhausting the 16-connection pool.
	resetResp := env.send(http.MethodDelete, "/api/v1/titles/"+showID+"/match?matchVersion="+v2, nil, &operator, "")
	if resetResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resetResp.Body)
		t.Fatalf("large show reset = %d %s", resetResp.StatusCode, b)
	}
	resetResp.Body.Close()
}

func TestSuggestionsWithoutQueryUsesLocalNameAfterManualPick(t *testing.T) {
	ctx := context.Background()
	var seenQuery string
	var seenYear string
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/222":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 222, "title": "Completely Different", "release_date": "2024-01-01"})
		case "/3/search/movie":
			seenQuery = r.URL.Query().Get("query")
			seenYear = r.URL.Query().Get("primary_release_year")
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Local Harbour', 1998, 'film|local harbour|1998|', 'local harbour', 'L', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	curResp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(curResp.Body).Decode(&cur)
	curResp.Body.Close()
	v1 := cur["matchVersion"].(string)

	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"222","matchVersion":"`+v1+`"}`), &operator, "")
	applyResp.Body.Close()
	if applyResp.StatusCode != http.StatusOK {
		t.Fatalf("apply = %d", applyResp.StatusCode)
	}

	suggResp := env.get("/api/v1/titles/"+filmID+"/match/suggestions", &operator, "")
	var sugg map[string]any
	_ = json.NewDecoder(suggResp.Body).Decode(&sugg)
	suggResp.Body.Close()
	if suggResp.StatusCode != http.StatusOK {
		t.Fatalf("suggestions = %d", suggResp.StatusCode)
	}
	if seenQuery != "Local Harbour" || seenYear != "1998" {
		t.Fatalf("suggestions searched (%q, %q), want ('Local Harbour', '1998')", seenQuery, seenYear)
	}
}

func TestApplyMatchNoYearClearsYearAndTransientImageSchedulesRetry(t *testing.T) {
	ctx := context.Background()
	made := store.NewPosix(t.TempDir())
	oldPoster := testSolidPNG(t, 20, 30, color.RGBA{R: 12, G: 34, B: 56, A: 255})

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/300":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 300, "title": "Undated Film", "poster_path": "/retry.png"})
		case "/img/retry.png":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
		svc.ImageBase = tmdb.URL + "/img"
		svc.BackdropBase = tmdb.URL + "/img"
		svc.Made = made
		svc.MadeLocation = "made"
		svc.Now = func() time.Time { return now }
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Old Dated', 2005, 'film|old dated|2005|', 'old dated', 'O', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	oldKey := "metadata/posters/" + filmID + "/old.png"
	if err := made.Put(ctx, oldKey, bytes.NewReader(oldPoster)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, chosen_provider_id, chosen_by_hand, match_revision)
		VALUES ($1::uuid, 'tmdb', 300, 300, true, 1)`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1::uuid, 'poster', '/old.png', 'made', $2, 'oldsha', 20, 30, now())`, filmID, oldKey); err != nil {
		t.Fatal(err)
	}

	curResp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(curResp.Body).Decode(&cur)
	curResp.Body.Close()

	applyResp := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"300","matchVersion":"`+cur["matchVersion"].(string)+`"}`), &operator, "")
	var applied map[string]any
	_ = json.NewDecoder(applyResp.Body).Decode(&applied)
	applyResp.Body.Close()
	if applyResp.StatusCode != http.StatusOK {
		t.Fatalf("apply = %d", applyResp.StatusCode)
	}
	if applied["year"] != nil {
		t.Fatalf("expected items.year cleared to null, got %#v", applied["year"])
	}
	var keptKey string
	if err := env.pool.QueryRow(ctx, `SELECT key FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = 'poster'`, filmID).Scan(&keptKey); err != nil || keptKey != oldKey {
		t.Fatalf("transient image failure dropped existing poster: key=%q err=%v", keptKey, err)
	}
	var nextRefresh time.Time
	if err := env.pool.QueryRow(ctx, `SELECT next_refresh_at FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&nextRefresh); err != nil {
		t.Fatal(err)
	}
	if nextRefresh.After(now) {
		t.Fatalf("expected immediate retry next_refresh_at <= %v, got %v", now, nextRefresh)
	}
}

func TestResetNonManualWithoutKeyIsNoOp(t *testing.T) {
	ctx := context.Background()
	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = ""
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Auto Film', 2001, 'film|auto film|2001|', 'auto film', 'A', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, chosen_by_hand, match_revision)
		VALUES ($1::uuid, 'tmdb', 444, '{"title":"Auto Film","description":"Keep me."}'::jsonb, false, 0)`, filmID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1::uuid, 'poster', '/keep.png', 'made', $2, 'keepsha', 20, 30, now())`, filmID, "metadata/posters/"+filmID+"/keep.png"); err != nil {
		t.Fatal(err)
	}

	curResp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(curResp.Body).Decode(&cur)
	curResp.Body.Close()

	resetResp := env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+cur["matchVersion"].(string), nil, &operator, "")
	var reset map[string]any
	_ = json.NewDecoder(resetResp.Body).Decode(&reset)
	resetResp.Body.Close()
	if resetResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE on non-manual title = %d", resetResp.StatusCode)
	}
	if reset["currentMatch"] == nil || reset["currentMatch"].(map[string]any)["providerId"].(string) != "444" {
		t.Fatalf("DELETE on non-manual title wiped enrichment: %#v", reset)
	}
	var picCount int
	_ = env.pool.QueryRow(ctx, `SELECT count(*) FROM title_provider_pictures WHERE item_id = $1::uuid`, filmID).Scan(&picCount)
	if picCount != 1 {
		t.Fatalf("DELETE on non-manual title wiped picture row")
	}
}

func TestConcurrentResetAndApplyOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	gate := make(chan struct{})
	var hits atomic.Int32
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/movie/10":
			if hits.Add(1) == 2 {
				close(gate)
			}
			<-gate
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 10, "title": "Choice A", "release_date": "2001-01-01"})
		case "/3/movie/20":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 20, "title": "Choice B", "release_date": "2002-01-01"})
		case "/3/search/movie":
			if hits.Add(1) == 2 {
				close(gate)
			}
			<-gate
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(svc *collection.MatchService) {
		svc.Key = "test-key"
		svc.APIBase = tmdb.URL
	})
	operator := env.newDevice("admin", true, false)

	var filmID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES (gen_random_uuid(), 'film', 'Race Reset Film', 2000, 'film|race reset film|2000|', 'race reset film', 'R', 1, 1) RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}
	curResp := env.get("/api/v1/titles/"+filmID+"/match", &operator, "")
	var cur map[string]any
	_ = json.NewDecoder(curResp.Body).Decode(&cur)
	curResp.Body.Close()

	// Seed a manual match first so DELETE actually fetches TMDB and races PUT in-tx.
	applySeed := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"20","matchVersion":"`+cur["matchVersion"].(string)+`"}`), &operator, "")
	var seeded map[string]any
	_ = json.NewDecoder(applySeed.Body).Decode(&seeded)
	applySeed.Body.Close()
	if applySeed.StatusCode != http.StatusOK {
		t.Fatalf("seed apply = %d", applySeed.StatusCode)
	}
	v := seeded["matchVersion"].(string)

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	reasons := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		r := env.send(http.MethodPut, "/api/v1/titles/"+filmID+"/match", []byte(`{"providerId":"10","matchVersion":"`+v+`"}`), &operator, "")
		defer r.Body.Close()
		statuses[0] = r.StatusCode
		if r.StatusCode != http.StatusOK {
			var parsed struct {
				Reason string `json:"reason"`
			}
			_ = json.NewDecoder(r.Body).Decode(&parsed)
			reasons[0] = parsed.Reason
		}
	}()
	go func() {
		defer wg.Done()
		r := env.send(http.MethodDelete, "/api/v1/titles/"+filmID+"/match?matchVersion="+v, nil, &operator, "")
		defer r.Body.Close()
		statuses[1] = r.StatusCode
		if r.StatusCode != http.StatusOK {
			var parsed struct {
				Reason string `json:"reason"`
			}
			_ = json.NewDecoder(r.Body).Decode(&parsed)
			reasons[1] = parsed.Reason
		}
	}()
	wg.Wait()

	wins := 0
	conflicts := 0
	for i, code := range statuses {
		if code == http.StatusOK {
			wins++
		} else if code == http.StatusConflict && reasons[i] == "match-changed" {
			conflicts++
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent PUT/DELETE statuses=%v reasons=%v, want one 200 and one 409 match-changed", statuses, reasons)
	}
}
