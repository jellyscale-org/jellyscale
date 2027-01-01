//go:build integration

package contract_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/dbtest"
	peoplepkg "jellyscale/internal/people"
	"jellyscale/internal/testenv/servertest"
)

const matchTestOrigin = "https://films.example.test"

type matchTestEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	server *httptest.Server
	client *http.Client
	match  *collection.MatchService
}

type matchTestDevice struct {
	credential string
	pageKey    string
	web        bool
}

func newMatchTestEnv(t *testing.T, matchCfg func(*collection.MatchService), wire ...func(*contract.Dependencies)) *matchTestEnv {
	t.Helper()
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	pool, err := dbtest.OpenDSN(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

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
		SealKey:        sealKey,
		MinInterval:    time.Millisecond,
		RequestTimeout: 2 * time.Second,
		OverallTimeout: 5 * time.Second,
	}
	if matchCfg != nil {
		matchCfg(matchSvc)
	}

	dependencies := &contract.Dependencies{
		DB:            pool,
		People:        peopleSvc,
		PublicAddress: matchTestOrigin,
		Match:         matchSvc,
	}
	for _, change := range wire {
		change(dependencies)
	}
	handler, err := contract.New(dependencies)
	if err != nil {
		t.Fatal(err)
	}
	handler.Ready()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &matchTestEnv{
		t:      t,
		pool:   pool,
		server: srv,
		client: &http.Client{Timeout: 15 * time.Second},
		match:  matchSvc,
	}
}

func (env *matchTestEnv) newDevice(subject string, operator bool, web bool) matchTestDevice {
	env.t.Helper()
	ctx := context.Background()
	groups := []string{"viewers"}
	if operator {
		groups = append(groups, "operators")
	}
	var accountID string
	err := env.pool.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, groups)
		VALUES ('https://id.example.test', $1, $2) RETURNING id::text`, subject, groups).Scan(&accountID)
	if err != nil {
		env.t.Fatal(err)
	}
	var profileID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`,
		accountID, subject).Scan(&profileID); err != nil {
		env.t.Fatal(err)
	}
	credBytes := make([]byte, 32)
	_, _ = rand.Read(credBytes)
	cred := base64.RawURLEncoding.EncodeToString(credBytes)
	credHash := sha256.Sum256([]byte(cred))

	if web {
		sessionSum := sha256.Sum256([]byte("web sign-in\x00" + cred))
		pageBytes := make([]byte, 32)
		_, _ = rand.Read(pageBytes)
		pageKey := base64.RawURLEncoding.EncodeToString(pageBytes)
		pageHash := sha256.Sum256([]byte(pageKey))
		if _, err := env.pool.Exec(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash)
			VALUES ($1::uuid, $2::uuid, 'web', 'https://id.example.test', 'jellyscale', $3, $4)`,
			accountID, profileID, sessionSum[:], pageHash[:]); err != nil {
			env.t.Fatal(err)
		}
		return matchTestDevice{credential: cred, pageKey: pageKey, web: true}
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, 'android-mobile', 'https://id.example.test', 'jellyscale', $3)`,
		accountID, profileID, credHash[:]); err != nil {
		env.t.Fatal(err)
	}
	return matchTestDevice{credential: cred}
}

func (env *matchTestEnv) get(path string, device *matchTestDevice, originOverride string) *http.Response {
	env.t.Helper()
	req, err := http.NewRequest(http.MethodGet, env.server.URL+path, nil)
	if err != nil {
		env.t.Fatal(err)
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

func readRefusal(t *testing.T, resp *http.Response) (int, string, string) {
	t.Helper()
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var parsed struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("status %d: non-JSON refusal %q: %v", resp.StatusCode, body, err)
	}
	if parsed.Service != "jellyscale" {
		t.Errorf("service = %q, want jellyscale", parsed.Service)
	}
	return resp.StatusCode, parsed.Reason, parsed.Action
}

func seedJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 120, G: 80, B: 40, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func seedFilm(t *testing.T, pool *pgxpool.Pool, name string, year int, storeKey string, runtimeMs int64, providerID *int64, facts any) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key)
		VALUES (gen_random_uuid(), 'film', $1, $2, lower($1), upper(left($1, 1)), lower($1)) RETURNING id::text`,
		name, year).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var readingID string
	if err := pool.QueryRow(ctx, `INSERT INTO readings (id, kind, state, token, length_ms, tracks, chapters)
		VALUES (gen_random_uuid(), 'video', 'read', 'tok-' || gen_random_uuid()::text, $1, '{"video":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[]}'::jsonb, '[]'::jsonb) RETURNING id::text`,
		runtimeMs).Scan(&readingID); err != nil {
		t.Fatal(err)
	}
	var sourceID string
	if err := pool.QueryRow(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, size, content_identity, read_key, state, reading_id)
		VALUES (gen_random_uuid(), $1::uuid, 'films', $2, 'etag-1', 'etag-1', 'etag-1', 1000, '', 'rk', 'present', $3::uuid) RETURNING id::text`,
		id, storeKey, readingID).Scan(&sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE readings SET media_source_id = $1::uuid, token = 'etag-1' WHERE id = $2::uuid`, sourceID, readingID); err != nil {
		t.Fatal(err)
	}
	if providerID != nil {
		encoded, _ := json.Marshal(facts)
		if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, fetched_at)
			VALUES ($1::uuid, 'tmdb', $2, $3::jsonb, now())`, id, *providerID, string(encoded)); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func seedShow(t *testing.T, pool *pgxpool.Pool, name string, year int, episodeKey string, providerID *int64, facts any) string {
	t.Helper()
	ctx := context.Background()
	var showID, seasonID, epID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key)
		VALUES (gen_random_uuid(), 'show', $1, $2, lower($1), upper(left($1, 1)), lower($1)) RETURNING id::text`,
		name, year).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, name, season)
		VALUES (gen_random_uuid(), 'season', $1::uuid, '', 1) RETURNING id::text`, showID).Scan(&seasonID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, parent_id, name, season, episode)
		VALUES (gen_random_uuid(), 'episode', $1::uuid, '', 1, 1) RETURNING id::text`, seasonID).Scan(&epID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
		VALUES (gen_random_uuid(), $1::uuid, 'films', $2, 'etag-ep', 'etag-ep', 1000, '', 'rk', 'present')`,
		epID, episodeKey); err != nil {
		t.Fatal(err)
	}
	if providerID != nil {
		encoded, _ := json.Marshal(facts)
		if _, err := pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, provider_id, facts, fetched_at)
			VALUES ($1::uuid, 'tmdb', $2, $3::jsonb, now())`, showID, *providerID, string(encoded)); err != nil {
			t.Fatal(err)
		}
	}
	return showID
}

func TestMatchAuthorizationAndEndToEnd(t *testing.T) {
	posterBytes := seedJPEG(t)
	var imageSawAuth atomic.Bool
	var imageCalls atomic.Int32
	var apiCalls atomic.Int32
	var providerDown atomic.Bool

	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/t/p/w500/") {
			imageCalls.Add(1)
			if r.Header.Get("Authorization") != "" || r.URL.Query().Get("api_key") != "" {
				imageSawAuth.Store(true)
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(posterBytes)
			return
		}
		apiCalls.Add(1)
		if providerDown.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			q := r.URL.Query().Get("query")
			if strings.Contains(strings.ToLower(q), "quiet coast") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{"id": 101, "title": "The Quiet Coast", "original_title": "La Costa Tranquila", "release_date": "1961-04-01", "poster_path": "/quiet1961.jpg", "popularity": 42.0},
						{"id": 202, "title": "The Quiet Coast", "original_title": "The Quiet Coast", "release_date": "2019-09-10", "poster_path": "/quiet2019.jpg", "popularity": 30.0},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		case "/3/movie/101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             101,
				"title":          "The Quiet Coast",
				"original_title": "La Costa Tranquila",
				"release_date":   "1961-04-01",
				"runtime":        114,
				"overview":       "A lighthouse keeper tracks a storm along the shore.",
				"poster_path":    "/quiet1961.jpg",
				"credits": map[string]any{
					"crew": []map[string]any{{"job": "Director", "name": "Director A"}},
					"cast": []map[string]any{{"name": "Performer A"}, {"name": "Performer B"}},
				},
			})
		case "/3/movie/202":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             202,
				"title":          "The Quiet Coast",
				"original_title": "The Quiet Coast",
				"release_date":   "2019-09-10",
				"runtime":        98,
				"overview":       "A modern retelling on the same shoreline.",
				"poster_path":    "/quiet2019.jpg",
				"credits": map[string]any{
					"crew": []map[string]any{{"job": "Director", "name": "Director B"}},
					"cast": []map[string]any{{"name": "Performer C"}},
				},
			})
		case "/3/search/tv":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 501, "name": "The Harbour", "original_name": "The Harbour", "first_air_date": "2012-03-10", "poster_path": "/harbour.jpg", "popularity": 50.0},
				},
			})
		case "/3/tv/501":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                 501,
				"name":               "The Harbour",
				"original_name":      "The Harbour",
				"first_air_date":     "2012-03-10",
				"episode_run_time":   []int{45},
				"number_of_seasons":  3,
				"number_of_episodes": 24,
				"overview":           "Life along a working northern port.",
				"poster_path":        "/harbour.jpg",
				"created_by":         []map[string]any{{"name": "Creator A"}},
				"aggregate_credits": map[string]any{
					"cast": []map[string]any{{"name": "Performer D"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(s *collection.MatchService) {
		s.Key = "eyJhbGciOiJIUzI1NiJ9.payload.sig"
		s.APIBase = tmdb.URL
		s.ImageBase = tmdb.URL + "/t/p/w500"
	})

	wrongMatchID := int64(202)
	// File is named with wrong year 1962 while real film is 1961.
	filmID := seedFilm(t, env.pool, "The Quiet Coast", 1962, "The Quiet Coast (1962)/The.Quiet.Coast.1962.mkv", 6_840_000, &wrongMatchID, map[string]any{
		"title":         "The Quiet Coast",
		"originalTitle": "The Quiet Coast",
		"year":          2019,
		"runtimeMs":     5_880_000,
		"description":   "Wrong synopsis.",
		"director":      "Director B",
	})
	unmatchedID := seedFilm(t, env.pool, "The Quiet Coast", 1962, "Unmatched.1962.mkv", 5_400_000, nil, nil)
	showMatchID := int64(501)
	showID := seedShow(t, env.pool, "The Harbour", 2012, "The Harbour (2012)/Season 01/Harbour.S01E01.mkv", &showMatchID, map[string]any{
		"description": "Life along a working northern port.",
		"creator":     "Creator A",
	})

	viewerNative := env.newDevice("viewer-native", false, false)
	viewerWeb := env.newDevice("viewer-web", false, true)
	opNative := env.newDevice("operator-native", true, false)
	opWeb := env.newDevice("operator-web", true, true)

	// 1. Unauthenticated -> 401 not-signed-in.
	for _, path := range []string{
		"/api/v1/titles/" + filmID + "/match",
		"/api/v1/titles/" + filmID + "/match/suggestions",
		"/api/v1/titles/match/posters/anything",
	} {
		if status, reason, action := readRefusal(t, env.get(path, nil, "")); status != 401 || reason != "not-signed-in" || action != "sign-in" {
			t.Errorf("unauth GET %s = %d %s/%s, want 401 not-signed-in/sign-in", path, status, reason, action)
		}
		if status, reason, action := readRefusal(t, env.get(path, &viewerNative, "")); status != 403 || reason != "operator-required" || action != "ask-operator" {
			t.Errorf("native non-operator GET %s = %d %s/%s, want 403 operator-required/ask-operator", path, status, reason, action)
		}
		if status, reason, action := readRefusal(t, env.get(path, &viewerWeb, "")); status != 403 || reason != "operator-required" || action != "ask-operator" {
			t.Errorf("web non-operator GET %s = %d %s/%s, want 403 operator-required/ask-operator", path, status, reason, action)
		}
		if status, reason, _ := readRefusal(t, env.get(path, &opWeb, "cross-site")); status != 403 || reason != "wrong-origin" {
			t.Errorf("web cross-site GET %s = %d %s, want 403 wrong-origin", path, status, reason)
		}
	}

	// 2. Current match for wrongly matched film (via web operator too).
	resp := env.get("/api/v1/titles/"+filmID+"/match", &opWeb, "")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("getTitleMatch film status = %d", resp.StatusCode)
	}
	var match struct {
		TitleID      string  `json:"titleId"`
		Kind         string  `json:"kind"`
		FileName     *string `json:"fileName"`
		FolderName   *string `json:"folderName"`
		FileCount    *int    `json:"fileCount"`
		RuntimeMs    *int64  `json:"runtimeMs"`
		ProviderName string  `json:"providerName"`
		ChosenByHand bool    `json:"chosenByHand"`
		CurrentMatch *struct {
			ProviderID    string  `json:"providerId"`
			Title         *string `json:"title"`
			OriginalTitle *string `json:"originalTitle"`
			Year          *int    `json:"year"`
			RuntimeMs     *int64  `json:"runtimeMs"`
			Director      *string `json:"director"`
		} `json:"currentMatch"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&match); err != nil {
		t.Fatal(err)
	}
	if match.FileName == nil || *match.FileName != "The.Quiet.Coast.1962.mkv" ||
		match.FolderName == nil || *match.FolderName != "The Quiet Coast (1962)" ||
		match.FileCount == nil || *match.FileCount != 1 ||
		match.RuntimeMs == nil || *match.RuntimeMs != 6_840_000 ||
		match.ProviderName != "TMDB" || match.ChosenByHand ||
		match.CurrentMatch == nil || match.CurrentMatch.ProviderID != "202" ||
		match.CurrentMatch.Title == nil || *match.CurrentMatch.Title != "The Quiet Coast" ||
		match.CurrentMatch.Year == nil || *match.CurrentMatch.Year != 2019 ||
		match.CurrentMatch.RuntimeMs == nil || *match.CurrentMatch.RuntimeMs != 5_880_000 {
		t.Fatalf("unexpected film currentMatch: %+v", match)
	}

	// 3. Unmatched film current match has null currentMatch and null folderName.
	resp2 := env.get("/api/v1/titles/"+unmatchedID+"/match", &opNative, "")
	defer resp2.Body.Close()
	var unmatched map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&unmatched); err != nil {
		t.Fatal(err)
	}
	if unmatched["currentMatch"] != nil || unmatched["folderName"] != nil || unmatched["fileName"] != "Unmatched.1962.mkv" {
		t.Fatalf("unexpected unmatched film response: %v", unmatched)
	}

	// 4. Matched show strips Season 01 from folderName and returns null fileName/runtimeMs.
	resp3 := env.get("/api/v1/titles/"+showID+"/match", &opNative, "")
	defer resp3.Body.Close()
	var showMatch map[string]any
	if err := json.NewDecoder(resp3.Body).Decode(&showMatch); err != nil {
		t.Fatal(err)
	}
	if showMatch["fileName"] != nil || showMatch["runtimeMs"] != nil || showMatch["folderName"] != "The Harbour (2012)" {
		t.Fatalf("unexpected show match response: %v", showMatch)
	}

	// 5. Wrong-year film suggestions (no typing) finds 1961 film first with all details & Jellyscale poster URL.
	sResp := env.get("/api/v1/titles/"+filmID+"/match/suggestions", &opNative, "")
	defer sResp.Body.Close()
	if sResp.StatusCode != 200 {
		body, _ := io.ReadAll(sResp.Body)
		t.Fatalf("suggestions film status = %d: %s", sResp.StatusCode, body)
	}
	var filmSug struct {
		ProviderName string `json:"providerName"`
		Suggestions  []struct {
			ID            string   `json:"id"`
			Poster        string   `json:"poster"`
			Title         string   `json:"title"`
			OriginalTitle string   `json:"originalTitle"`
			Year          int      `json:"year"`
			Director      string   `json:"director"`
			Cast          []string `json:"cast"`
			RuntimeMs     int64    `json:"runtimeMs"`
			Description   string   `json:"description"`
		} `json:"suggestions"`
	}
	if err := json.NewDecoder(sResp.Body).Decode(&filmSug); err != nil {
		t.Fatal(err)
	}
	if len(filmSug.Suggestions) != 2 || filmSug.Suggestions[0].ID != "101" || filmSug.Suggestions[0].Year != 1961 {
		t.Fatalf("wrong-year suggestions = %+v, want 101 (1961) first", filmSug.Suggestions)
	}
	first := filmSug.Suggestions[0]
	if first.OriginalTitle != "La Costa Tranquila" || first.Director != "Director A" || first.RuntimeMs != 114*60*1000 ||
		len(first.Cast) != 2 || first.Description == "" || !strings.HasPrefix(first.Poster, "/api/v1/titles/match/posters/") {
		t.Fatalf("incomplete film suggestion: %+v", first)
	}

	// 6. Search by explicit words and year.
	qResp := env.get("/api/v1/titles/"+filmID+"/match/suggestions?q=Quiet+Coast&year=2019", &opNative, "")
	defer qResp.Body.Close()
	var searched struct {
		Suggestions []struct {
			ID string `json:"id"`
		} `json:"suggestions"`
	}
	if err := json.NewDecoder(qResp.Body).Decode(&searched); err != nil {
		t.Fatal(err)
	}
	if len(searched.Suggestions) != 2 || searched.Suggestions[0].ID != "202" {
		t.Fatalf("year=2019 search order = %+v, want 202 first", searched.Suggestions)
	}

	// 7. Show suggestions include seasonCount and episodeCount.
	showSResp := env.get("/api/v1/titles/"+showID+"/match/suggestions", &opNative, "")
	defer showSResp.Body.Close()
	var showSug struct {
		Suggestions []struct {
			ID           string `json:"id"`
			Creator      string `json:"creator"`
			SeasonCount  *int   `json:"seasonCount"`
			EpisodeCount *int   `json:"episodeCount"`
			Poster       string `json:"poster"`
		} `json:"suggestions"`
	}
	if err := json.NewDecoder(showSResp.Body).Decode(&showSug); err != nil {
		t.Fatal(err)
	}
	if len(showSug.Suggestions) != 1 || showSug.Suggestions[0].Creator != "Creator A" ||
		showSug.Suggestions[0].SeasonCount == nil || *showSug.Suggestions[0].SeasonCount != 3 ||
		showSug.Suggestions[0].EpisodeCount == nil || *showSug.Suggestions[0].EpisodeCount != 24 {
		t.Fatalf("unexpected show suggestions: %+v", showSug.Suggestions)
	}

	// 8. Suggestion poster loads strictly through Jellyscale without leaking credentials.
	pResp := env.get(first.Poster, &opWeb, "")
	defer pResp.Body.Close()
	gotPoster, _ := io.ReadAll(pResp.Body)
	if pResp.StatusCode != 200 || pResp.Header.Get("Content-Type") != "image/jpeg" ||
		pResp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(pResp.Header.Get("Cache-Control"), "private") ||
		!bytes.Equal(gotPoster, posterBytes) {
		t.Fatalf("poster response = %d ct=%q cc=%q len=%d", pResp.StatusCode, pResp.Header.Get("Content-Type"), pResp.Header.Get("Cache-Control"), len(gotPoster))
	}
	if imageSawAuth.Load() {
		t.Fatal("poster fetch sent credentials to image CDN")
	}

	// 9. Tampered poster token refuses without contacting upstream.
	beforeCalls := imageCalls.Load()
	if status, reason, _ := readRefusal(t, env.get("/api/v1/titles/match/posters/tamperedToken123", &opNative, "")); status != 404 || reason != "picture-not-found" {
		t.Errorf("tampered poster = %d %s, want 404 picture-not-found", status, reason)
	}
	if imageCalls.Load() != beforeCalls {
		t.Error("tampered poster triggered upstream request")
	}

	// 10. Suggestions never modify stored enrichment.
	var storedProviderID int64
	if err := env.pool.QueryRow(context.Background(), `SELECT provider_id FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&storedProviderID); err != nil {
		t.Fatal(err)
	}
	if storedProviderID != 202 {
		t.Errorf("stored provider_id changed to %d, want 202", storedProviderID)
	}

	// 11. Provider 500 returns 503 metadata-provider-unavailable WITHOUT writing
	// the cluster-wide cooldown, leaving getTitle, getTitleMatch, and worker healthy.
	providerDown.Store(true)
	if status, reason, action := readRefusal(t, env.get("/api/v1/titles/"+filmID+"/match/suggestions", &opNative, "")); status != 503 || reason != "metadata-provider-unavailable" || action != "retry" {
		t.Errorf("outage suggestions = %d %s/%s, want 503 metadata-provider-unavailable/retry", status, reason, action)
	}
	var cooldownAfter500 *time.Time
	_ = env.pool.QueryRow(context.Background(), `SELECT cooldown_until FROM enrichment_provider WHERE provider = 'tmdb'`).Scan(&cooldownAfter500)
	if cooldownAfter500 != nil && cooldownAfter500.After(time.Now()) {
		t.Errorf("API 500 wrote cluster-wide cooldown %v", *cooldownAfter500)
	}
	// Existing details and current match stay healthy.
	matchDuringOutage := env.get("/api/v1/titles/"+filmID+"/match", &opNative, "")
	matchDuringOutage.Body.Close()
	if matchDuringOutage.StatusCode != 200 {
		t.Errorf("getTitleMatch during outage = %d, want 200", matchDuringOutage.StatusCode)
	}
	titleDuringOutage := env.get("/api/v1/titles/"+filmID, &viewerNative, "")
	titleDuringOutage.Body.Close()
	if titleDuringOutage.StatusCode != 200 {
		t.Errorf("getTitle during outage = %d, want 200", titleDuringOutage.StatusCode)
	}

	// 12. Shared cooldown already set in enrichment_provider is still respected by API without calling TMDB.
	providerDown.Store(false)
	if _, err := env.pool.Exec(context.Background(), `INSERT INTO enrichment_provider (provider, cooldown_until, last_failure, updated_at)
		VALUES ('tmdb', now() + interval '5 minutes', 'rate-limited', now())
		ON CONFLICT (provider) DO UPDATE SET cooldown_until = EXCLUDED.cooldown_until, last_failure = EXCLUDED.last_failure`); err != nil {
		t.Fatal(err)
	}
	callsBeforeCooldown := apiCalls.Load()
	if status, reason, _ := readRefusal(t, env.get("/api/v1/titles/"+filmID+"/match/suggestions", &opNative, "")); status != 503 || reason != "metadata-provider-unavailable" {
		t.Errorf("cooldown suggestions = %d %s, want 503 metadata-provider-unavailable", status, reason)
	}
	if apiCalls.Load() != callsBeforeCooldown {
		t.Error("cooldown did not prevent outbound provider call")
	}
}

func TestMatchMultiCopyRuntimeAndShowSeasonFolder(t *testing.T) {
	env := newMatchTestEnv(t, func(s *collection.MatchService) {
		s.Key = "test-key"
	})
	ctx := context.Background()
	filmID := seedFilm(t, env.pool, "Two Copies", 2005, "Two Copies (2005)/present-short.mkv", 5_000_000, nil, nil)
	var heldReadingID, heldSourceID string
	if err := env.pool.QueryRow(ctx, `INSERT INTO readings (id, kind, state, token, length_ms, tracks, chapters)
		VALUES (gen_random_uuid(), 'video', 'read', 'held-tok-' || gen_random_uuid()::text, 9000000, '{"video":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr"},"tracks":[]}'::jsonb, '[]'::jsonb) RETURNING id::text`).Scan(&heldReadingID); err != nil {
		t.Fatal(err)
	}
	if err := env.pool.QueryRow(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, seen_token, size, content_identity, read_key, state, reading_id, added_at)
		VALUES (gen_random_uuid(), $1::uuid, 'films', 'Two Copies (2005)/held-long.mkv', 'etag-h', 'etag-h', 'etag-h', 1000, '', 'rk', 'held', $2::uuid, now() - interval '1 day') RETURNING id::text`,
		filmID, heldReadingID).Scan(&heldSourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `UPDATE readings SET media_source_id = $1::uuid, token = 'etag-h' WHERE id = $2::uuid`, heldSourceID, heldReadingID); err != nil {
		t.Fatal(err)
	}
	showID := seedShow(t, env.pool, "Short Layout", 2018, "Short Layout/S01/ep1.mkv", nil, nil)
	op := env.newDevice("operator-clues", true, false)

	resp := env.get("/api/v1/titles/"+filmID+"/match", &op, "")
	defer resp.Body.Close()
	var filmMatch struct {
		FileName  *string `json:"fileName"`
		FileCount *int    `json:"fileCount"`
		RuntimeMs *int64  `json:"runtimeMs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&filmMatch); err != nil {
		t.Fatal(err)
	}
	if filmMatch.FileName == nil || *filmMatch.FileName != "present-short.mkv" ||
		filmMatch.RuntimeMs == nil || *filmMatch.RuntimeMs != 5_000_000 ||
		filmMatch.FileCount == nil || *filmMatch.FileCount != 2 {
		t.Fatalf("multi-copy match = %+v, want present-short.mkv / 5000000ms / fileCount=2", filmMatch)
	}

	sResp := env.get("/api/v1/titles/"+showID+"/match", &op, "")
	defer sResp.Body.Close()
	var showMatch map[string]any
	if err := json.NewDecoder(sResp.Body).Decode(&showMatch); err != nil {
		t.Fatal(err)
	}
	if showMatch["folderName"] != "Short Layout" || showMatch["fileCount"] != nil {
		t.Fatalf("show match = %v, want folderName=Short Layout and fileCount=null", showMatch)
	}
}

func TestMatchDegradationAndRateLimitIsolation(t *testing.T) {
	var detailCalls atomic.Int32
	var yearSearch429 atomic.Bool
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			if yearSearch429.Load() && r.URL.Query().Get("primary_release_year") != "" {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 1, "title": "Alpha", "original_title": "Alpha", "release_date": "1990-01-01", "overview": "First film.", "popularity": 30},
					{"id": 2, "title": "Beta", "original_title": "Beta", "release_date": "1991-01-01", "overview": "Second film.", "popularity": 20},
					{"id": 3, "title": "Gamma", "original_title": "Gamma", "release_date": "1992-01-01", "overview": "Third film.", "popularity": 10},
				},
			})
		case "/3/movie/1":
			detailCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 1, "title": "Alpha", "release_date": "1990-01-01", "runtime": 100, "overview": "First film.",
				"credits": map[string]any{"crew": []map[string]any{{"job": "Director", "name": "Dir One"}}},
			})
		case "/3/movie/2":
			detailCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/3/movie/3":
			detailCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 3, "title": "Gamma"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	env := newMatchTestEnv(t, func(s *collection.MatchService) {
		s.Key = "test-key"
		s.APIBase = tmdb.URL
		s.ImageBase = tmdb.URL + "/t/p/w500"
	})
	filmID := seedFilm(t, env.pool, "Alpha", 1995, "Alpha.1995.mkv", 6_000_000, nil, nil)
	op := env.newDevice("operator-degrade", true, false)

	// Detail #2 returning 500 degrades gracefully: returns all 3 suggestions (with Dir One on #1, search fields on #2 and #3).
	resp := env.get("/api/v1/titles/"+filmID+"/match/suggestions", &op, "")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("degraded suggestions = %d: %s", resp.StatusCode, body)
	}
	var got struct {
		Suggestions []struct {
			ID          string  `json:"id"`
			Director    *string `json:"director"`
			Description string  `json:"description"`
		} `json:"suggestions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Suggestions) != 3 || got.Suggestions[0].Director == nil || *got.Suggestions[0].Director != "Dir One" ||
		got.Suggestions[1].Description != "Second film." || got.Suggestions[2].Description != "Third film." {
		t.Fatalf("unexpected degraded suggestions: %+v", got.Suggestions)
	}
	if detailCalls.Load() != 2 {
		t.Errorf("detail calls = %d, want 2 (stopped after error)", detailCalls.Load())
	}

	// Year-scoped search returning 429 without Retry-After keeps the rows already
	// in hand, makes zero detail calls, and applies defaultMatchCooldown (30s).
	detailCalls.Store(0)
	yearSearch429.Store(true)
	before429 := time.Now()
	resp429 := env.get("/api/v1/titles/"+filmID+"/match/suggestions", &op, "")
	defer resp429.Body.Close()
	if resp429.StatusCode != 200 {
		body, _ := io.ReadAll(resp429.Body)
		t.Fatalf("429 on year search = %d: %s, want 200 with search rows", resp429.StatusCode, body)
	}
	var got429 struct {
		Suggestions []struct {
			ID          string `json:"id"`
			Description string `json:"description"`
		} `json:"suggestions"`
	}
	if err := json.NewDecoder(resp429.Body).Decode(&got429); err != nil {
		t.Fatal(err)
	}
	if len(got429.Suggestions) != 3 || got429.Suggestions[0].Description != "First film." {
		t.Fatalf("suggestions on follow-up 429 = %+v, want 3 search rows", got429.Suggestions)
	}
	if detailCalls.Load() != 0 {
		t.Errorf("detail calls after 429 on year search = %d, want 0", detailCalls.Load())
	}
	var cooldown *time.Time
	if err := env.pool.QueryRow(context.Background(), `SELECT cooldown_until FROM enrichment_provider WHERE provider = 'tmdb'`).Scan(&cooldown); err != nil || cooldown == nil || cooldown.Before(before429.Add(25*time.Second)) {
		t.Errorf("expected header-less 429 to set ~30s cooldown, got %v (before=%v, err=%v)", cooldown, before429, err)
	}
}

func TestMatchUnconfiguredProviderRefusesCleanly(t *testing.T) {
	env := newMatchTestEnv(t, func(s *collection.MatchService) {
		s.Key = ""
	})
	filmID := seedFilm(t, env.pool, "Quiet Film", 2001, "Quiet.Film.2001.mkv", 3_600_000, nil, nil)
	op := env.newDevice("operator", true, false)

	if status, reason, action := readRefusal(t, env.get("/api/v1/titles/"+filmID+"/match/suggestions", &op, "")); status != 503 || reason != "metadata-provider-not-configured" || action != "ask-operator" {
		t.Errorf("unconfigured suggestions = %d %s/%s, want 503 metadata-provider-not-configured/ask-operator", status, reason, action)
	}
	if status, reason, action := readRefusal(t, env.get("/api/v1/titles/match/posters/any", &op, "")); status != 503 || reason != "metadata-provider-not-configured" || action != "ask-operator" {
		t.Errorf("unconfigured poster = %d %s/%s, want 503 metadata-provider-not-configured/ask-operator", status, reason, action)
	}
	matchResp := env.get("/api/v1/titles/"+filmID+"/match", &op, "")
	matchResp.Body.Close()
	if matchResp.StatusCode != 200 {
		t.Errorf("getTitleMatch without key = %d, want 200", matchResp.StatusCode)
	}
	titleResp := env.get("/api/v1/titles/"+filmID, &op, "")
	titleResp.Body.Close()
	if titleResp.StatusCode != 200 {
		t.Errorf("getTitle without key = %d, want 200", titleResp.StatusCode)
	}
}
