//go:build integration

package collection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

const (
	testShowID    = "22222222-2222-4222-8222-222222222222"
	testSeasonID  = "33333333-3333-4333-8333-333333333333"
	testEpisodeID = "44444444-4444-4444-8444-444444444444"
	testFilmID    = "55555555-5555-4555-8555-555555555555"
)

func openSecondPool(t *testing.T, database servertest.Database) *pgxpool.Pool {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func insertShowEpisodeItems(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, parent_id, name, year, season, episode, created) VALUES
		($1, 'show', NULL, 'Harbour', 2012, NULL, NULL, 1),
		($2, 'season', $1, 'Season 01', NULL, 1, NULL, 2),
		($3, 'episode', $2, 'Episode 1', NULL, 1, 1, 3)`,
		testShowID, testSeasonID, testEpisodeID)
	if err != nil {
		t.Fatal(err)
	}
}

func hashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func paddedStill(t *testing.T, shade uint8, size int) []byte {
	t.Helper()
	content := stillPNG(t, shade)
	if len(content) > size {
		t.Fatalf("the still is %d bytes, larger than the equal size %d", len(content), size)
	}
	return append(content, make([]byte, size-len(content))...)
}

// A missing or corrupt episode still is still-unavailable: the episode keeps
// its valid text facts, no provider cooldown is recorded, and newer titles are
// enriched without backoff.
func TestStillNotFoundOrCorruptKeepsEpisodeFactsAndDoesNotStarveNewerTitles(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	episodeMissing := "66666666-6666-4666-8666-666666666666"
	episodeCorrupt := "77777777-7777-4777-8777-777777777777"
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, parent_id, name, year, season, episode, created) VALUES
		($1, 'show', NULL, 'Harbour', 2012, NULL, NULL, 1),
		($2, 'season', $1, 'Season 01', NULL, 1, NULL, 2),
		($3, 'episode', $2, 'Missing Still', NULL, 1, 1, 3),
		($4, 'episode', $2, 'Corrupt Still', NULL, 1, 2, 4),
		($5, 'film', NULL, 'Newer Film', 2020, NULL, NULL, 5)`,
		testShowID, testSeasonID, episodeMissing, episodeCorrupt, testFilmID)
	if err != nil {
		t.Fatal(err)
	}
	var searchCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/tv":
			searchCalls.Add(1)
			io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"overview":"A town.","genres":[{"name":"Drama"}],"production_companies":[{"name":"Harbour Works"}],"aggregate_credits":{"cast":[{"name":"Performer A"}]}}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":101,"overview":"Missing still facts.","still_path":"/missing.png","vote_average":8.1,"crew":[{"job":"Director","name":"Director A"}]}`)
		case "/3/tv/22/season/1/episode/2":
			io.WriteString(writer, `{"id":102,"overview":"Corrupt still facts.","still_path":"/corrupt.png","vote_average":7.2,"guest_stars":[{"name":"Performer B"}]}`)
		case "/image/missing.png":
			http.NotFound(writer, request)
		case "/image/corrupt.png":
			io.WriteString(writer, "not an image")
		case "/3/search/movie":
			io.WriteString(writer, `{"results":[{"id":9,"title":"Newer Film","release_date":"2020-01-01"}]}`)
		case "/3/movie/9":
			io.WriteString(writer, `{"id":9,"overview":"A newer film.","production_companies":[{"name":"New Studio"}]}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	step := func() bool {
		worked, err := enricher.runOnce(context.Background())
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		return worked
	}
	for range 3 {
		if !step() {
			t.Fatal("an episode or newer film was not enriched")
		}
	}
	for _, itemID := range []string{episodeMissing, episodeCorrupt} {
		var facts, stillKey, lastFailure *string
		var failureCount int
		var fetchedAt time.Time
		if err := pool.QueryRow(context.Background(), `SELECT facts->>'description', still_key, failure_count, last_failure, fetched_at
			FROM title_enrichment WHERE item_id = $1::uuid`, itemID).Scan(&facts, &stillKey, &failureCount, &lastFailure, &fetchedAt); err != nil {
			t.Fatal(err)
		}
		if facts == nil || !strings.Contains(*facts, "still facts.") || failureCount != 0 || lastFailure != nil || stillKey != nil || fetchedAt.IsZero() {
			t.Errorf("episode %s enrichment = facts %v still %v count %d last_failure %v fetched %v", itemID, facts, stillKey, failureCount, lastFailure, fetchedAt)
		}
	}
	var filmDescription string
	if err := pool.QueryRow(context.Background(), `SELECT facts->>'description' FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&filmDescription); err != nil {
		t.Fatal(err)
	}
	if filmDescription != "A newer film." {
		t.Errorf("newer film description = %q, want enriched despite the earlier episodes", filmDescription)
	}
	if searchCalls.Load() != 1 {
		t.Errorf("the show was searched %d times, want once", searchCalls.Load())
	}
	var cooldown *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT cooldown_until FROM enrichment_provider WHERE provider='tmdb'`).Scan(&cooldown); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	if cooldown != nil {
		t.Errorf("an item's still fault set a provider cooldown until %v", *cooldown)
	}
	if enricher.stateName() != stateEnabled {
		t.Errorf("enricher state = %q, want enabled", enricher.stateName())
	}
}

// Input changes invalidate cached facts promptly. A changed title whose lookup
// is NoMatch clears its facts and still and removes the still object; a failed
// changed lookup preserves stale facts and still.
func TestInputChangesRefreshPromptlyAndNoMatchClearsRetiredFactsAndStill(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	madeFolder := t.TempDir()
	made := store.NewPosix(madeFolder)
	stillOne := paddedStill(t, 30, 1024)
	stillTwo := paddedStill(t, 180, 1024)
	var mu sync.Mutex
	mode := "initial"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		current := mode
		mu.Unlock()
		if strings.HasPrefix(request.URL.Path, "/image/") {
			if request.URL.Path == "/image/two.png" {
				writer.Write(stillTwo)
				return
			}
			writer.Write(stillOne)
			return
		}
		if current == "fail" || current == "nomatch" {
			if current == "fail" {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if request.URL.Path == "/3/search/tv" {
				io.WriteString(writer, `{"results":[]}`)
				return
			}
		}
		switch request.URL.Path {
		case "/3/search/tv":
			if current == "renamed" && request.URL.Query().Get("query") == "Harbour Renamed" {
				io.WriteString(writer, `{"results":[{"id":33,"name":"Harbour Renamed","first_air_date":"2013-01-01"}]}`)
				return
			}
			if request.URL.Query().Get("query") == "Harbour" {
				io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
				return
			}
			io.WriteString(writer, `{"results":[]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"overview":"Old show.","production_companies":[{"name":"Old Studio"}]}`)
		case "/3/tv/33":
			io.WriteString(writer, `{"id":33,"overview":"New show.","production_companies":[{"name":"New Studio"}]}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":101,"overview":"Old episode.","still_path":"/one.png","vote_average":8.1}`)
		case "/3/tv/33/season/1/episode/1":
			io.WriteString(writer, `{"id":202,"overview":"Renamed episode.","still_path":"/two.png","vote_average":9.1}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: made, MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	step := func() bool {
		worked, err := enricher.runOnce(context.Background())
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		return worked
	}
	if !step() {
		t.Fatal("the episode was not enriched")
	}
	var oldKey, oldFacts string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, facts->>'description'
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&oldKey, &oldFacts); err != nil {
		t.Fatal(err)
	}
	if oldKey == "" || oldFacts != "Old episode." {
		t.Fatalf("initial episode = key %q facts %q", oldKey, oldFacts)
	}

	// A changed show name fails at the provider: stale facts and still stay.
	if _, err := pool.Exec(context.Background(), `UPDATE items SET name = 'Harbour Renamed', year = 2013 WHERE id = $1::uuid`, testShowID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	mode = "fail"
	mu.Unlock()
	if step() {
		t.Fatal("a failed changed lookup was reported as work")
	}
	var keptKey, keptFacts string
	var failureCount int
	if err := pool.QueryRow(context.Background(), `SELECT still_key, facts->>'description', failure_count
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&keptKey, &keptFacts, &failureCount); err != nil {
		t.Fatal(err)
	}
	if keptKey != oldKey || keptFacts != "Old episode." || failureCount != 1 {
		t.Errorf("a failed input refresh changed cache: key %q facts %q count %d", keptKey, keptFacts, failureCount)
	}
	if _, err := made.Stat(context.Background(), oldKey); err != nil {
		t.Errorf("a failed input refresh removed the still: %v", err)
	}
	// Past the backoff with the provider working, the changed title refreshes
	// without waiting for the seven-day refresh.
	clock = clock.Add(time.Minute + time.Second)
	mu.Lock()
	mode = "renamed"
	mu.Unlock()
	if !step() {
		t.Fatal("the renamed episode did not refresh")
	}
	var newKey, newFacts string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, facts->>'description'
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&newKey, &newFacts); err != nil {
		t.Fatal(err)
	}
	if newKey == oldKey || newFacts != "Renamed episode." {
		t.Errorf("renamed episode = key %q facts %q", newKey, newFacts)
	}
	if _, err := made.Stat(context.Background(), oldKey); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the old still still exists after the rename refresh: %v", err)
	}
	var showFacts, showQueryFingerprint string
	if err := pool.QueryRow(context.Background(), `SELECT facts->>'studio', query_fingerprint
		FROM title_enrichment WHERE item_id = $1::uuid`, testShowID).Scan(&showFacts, &showQueryFingerprint); err != nil {
		t.Fatal(err)
	}
	if showFacts != "New Studio" || showQueryFingerprint == "" {
		t.Errorf("renamed show = studio %q fingerprint %q", showFacts, showQueryFingerprint)
	}

	// Renamed again to something TMDB does not match: the same clock clears
	// the retired facts and still without waiting for the refresh.
	if _, err := pool.Exec(context.Background(), `UPDATE items SET name = 'Unknown Show' WHERE id = $1::uuid`, testShowID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	mode = "nomatch"
	mu.Unlock()
	if !step() {
		t.Fatal("the no-match input change was not processed")
	}
	var factsText, stillKey, stillLocation *string
	var providerID *int64
	if err := pool.QueryRow(context.Background(), `SELECT facts::text, provider_id, still_key, still_location
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&factsText, &providerID, &stillKey, &stillLocation); err != nil {
		t.Fatal(err)
	}
	if factsText != nil || providerID != nil || stillKey != nil || stillLocation != nil {
		t.Errorf("no-match after rename kept episode facts %v provider %v still %v %v", factsText, providerID, stillKey, stillLocation)
	}
	if _, err := made.Stat(context.Background(), newKey); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the retired still still exists after no-match: %v", err)
	}
}

// A made.location move persists the current location, and the still version
// is its content digest, so equal-size stills with the same mtime still have
// different versions.
func TestMadeLocationMoveAndContentAddressedStillVersions(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	first := paddedStill(t, 10, 1024)
	second := paddedStill(t, 200, 1024)
	if bytes.Equal(first, second) || len(first) != len(second) {
		t.Fatal("the two still fixtures are not two equal-size different stills")
	}
	var mu sync.Mutex
	still := first
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		body := still
		mu.Unlock()
		switch request.URL.Path {
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"production_companies":[{"name":"Studio"}]}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":101,"overview":"Episode.","still_path":"/still.png"}`)
		case "/image/still.png":
			writer.Write(body)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	madeFolder := t.TempDir()
	made := store.NewPosix(madeFolder)
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: made, MadeLocation: "made1", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	if worked, err := enricher.runOnce(context.Background()); err != nil || !worked {
		t.Fatalf("initial episode enrichment = %v, %v", worked, err)
	}
	var firstKey, firstVersion, firstSHA, location string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, still_version, still_sha256, still_location
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&firstKey, &firstVersion, &firstSHA, &location); err != nil {
		t.Fatal(err)
	}
	if firstVersion != hashHex(first) || firstSHA != firstVersion || location != "made1" {
		t.Fatalf("first still = key %q version %q sha %q location %q", firstKey, firstVersion, firstSHA, location)
	}
	// Give the first still a coarse mtime matching when the second is written.
	coarse := time.Unix(1700000000, 0).UTC()
	if err := touchMadeStill(madeFolder, firstKey, coarse); err != nil {
		t.Fatal(err)
	}
	// A made.location rename with the same still object updates the location.
	clock = clock.Add(7*24*time.Hour + time.Hour)
	enricher.MadeLocation = "made2"
	if worked, err := enricher.runOnce(context.Background()); err != nil || !worked {
		t.Fatalf("refresh after made.location move = %v, %v", worked, err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT still_location FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&location); err != nil {
		t.Fatal(err)
	}
	if location != "made2" {
		t.Fatalf("still_location after made.location move = %q, want made2", location)
	}
	// A different still of the same size at the same coarse mtime changes the
	// version because it is derived from content bytes, not the store's mtime.
	mu.Lock()
	still = second
	mu.Unlock()
	clock = clock.Add(7*24*time.Hour + time.Hour)
	if worked, err := enricher.runOnce(context.Background()); err != nil || !worked {
		t.Fatalf("refresh with second still = %v, %v", worked, err)
	}
	var secondKey, secondVersion string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, still_version FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&secondKey, &secondVersion); err != nil {
		t.Fatal(err)
	}
	if secondVersion != hashHex(second) || secondVersion == firstVersion || secondKey == firstKey {
		t.Errorf("second still = key %q version %q, first version %q", secondKey, secondVersion, firstVersion)
	}
	if err := touchMadeStill(madeFolder, secondKey, coarse); err != nil {
		t.Fatal(err)
	}
	object, err := made.Stat(context.Background(), secondKey)
	if err != nil {
		t.Fatal(err)
	}
	if object.Size != int64(len(second)) {
		t.Errorf("second still size = %d, want %d", object.Size, len(second))
	}
}

func touchMadeStill(folder, key string, at time.Time) error {
	return os.Chtimes(folder+"/"+key, at, at)
}

// An episode provider answer with id 0 and no match provenance still persists
// its valid text facts.
func TestEpisodeWithZeroProviderIDStillPersistsFacts(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"production_companies":[{"name":"Studio"}]}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":0,"overview":"Zero id episode.","vote_average":8.2,"guest_stars":[{"name":"Guest"}]}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	if worked, err := enricher.runOnce(context.Background()); err != nil || !worked {
		t.Fatalf("episode enrichment = %v, %v", worked, err)
	}
	var providerID *int64
	var factsText *string
	if err := pool.QueryRow(context.Background(), `SELECT provider_id, facts::text FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&providerID, &factsText); err != nil {
		t.Fatal(err)
	}
	if providerID != nil || factsText == nil || !strings.Contains(*factsText, "Zero id episode.") || !strings.Contains(*factsText, "Guest") {
		t.Errorf("episode with id 0 = provider %v facts %v", providerID, factsText)
	}
}

// Retry and cooldown times are sampled when a failure completes, after a slow
// provider call, not before it starts.
func TestFailureTimeIsSampledAtCompletion(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created)
		VALUES ($1, 'film', 'Slow Failure', 2020, 1)`, testFilmID)
	if err != nil {
		t.Fatal(err)
	}
	var clockNanos atomic.Int64
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clockNanos.Store(start.UnixNano())
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		clockNanos.Add(int64(30 * time.Second))
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	enricher := &Enricher{
		Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now:         func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() },
		MinInterval: time.Nanosecond, Refresh: 7 * 24 * time.Hour,
		FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	if worked, err := enricher.runOnce(context.Background()); err != nil || worked {
		t.Fatalf("slow failed lookup = %v, %v", worked, err)
	}
	var retryAt time.Time
	if err := pool.QueryRow(context.Background(), `SELECT retry_at FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&retryAt); err != nil {
		t.Fatal(err)
	}
	want := start.Add(30*time.Second + time.Minute)
	if !retryAt.Equal(want) {
		t.Errorf("retry_at = %v, want completion time + backoff %v", retryAt, want)
	}
	var cooldown time.Time
	if err := pool.QueryRow(context.Background(), `SELECT cooldown_until FROM enrichment_provider WHERE provider='tmdb'`).Scan(&cooldown); err != nil {
		t.Fatal(err)
	}
	if !cooldown.Equal(want) {
		t.Errorf("cooldown = %v, want completion time + backoff %v", cooldown, want)
	}
}

type sharedFakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (clock *sharedFakeClock) now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.at
}

func (clock *sharedFakeClock) add(delay time.Duration) {
	clock.mu.Lock()
	clock.at = clock.at.Add(delay)
	clock.mu.Unlock()
}

// Two workers share one outbound budget and one active leader: the standby
// takes over when the leader stops, no title is fetched twice, and the
// cluster's next request slot advances by the minimum interval per request.
func TestTwoWorkersCoordinateBudgetAndFailOver(t *testing.T) {
	pool, database := openEnrichmentPool(t)
	secondPool := openSecondPool(t, database)
	for index := range 2 {
		id := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", index+1)
		if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created)
			VALUES ($1::uuid, 'film', $2, 2000, $3)`, id, fmt.Sprintf("Film %d", index+1), index+1); err != nil {
			t.Fatal(err)
		}
	}
	clock := &sharedFakeClock{at: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	interval := time.Second
	var mu sync.Mutex
	queries := map[string]int{}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		requests++
		if request.URL.Path == "/3/search/movie" {
			queries[request.URL.Query().Get("query")]++
		}
		mu.Unlock()
		// Advance the injected clock one interval per provider request so budget
		// accounting is deterministic and no test waits on wall time.
		clock.add(interval)
		switch request.URL.Path {
		case "/3/search/movie":
			name := request.URL.Query().Get("query")
			fmt.Fprintf(writer, `{"results":[{"id":%d,"title":%q,"release_date":"2000-01-01"}]}`, len(name), name)
		default:
			if strings.HasPrefix(request.URL.Path, "/3/movie/") {
				io.WriteString(writer, `{"id":1,"overview":"A film."}`)
				return
			}
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	newEnricher := func(pool *pgxpool.Pool) *Enricher {
		return &Enricher{
			Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
			APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
			Now: clock.now, MinInterval: interval, Poll: time.Millisecond,
			Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		}
	}
	first := newEnricher(pool)
	second := newEnricher(secondPool)
	ctxFirst, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		first.Run(ctxFirst)
	}()
	servertest.WaitUntil(t, "the first worker to enrich two films", func() bool {
		return servertest.CountRows(t, database.Name, `SELECT count(*) FROM title_enrichment WHERE fetched_at IS NOT NULL`) == 2
	})
	ctxSecond, stopSecond := context.WithCancel(context.Background())
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		second.Run(ctxSecond)
	}()
	stopFirst()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the first worker did not stop")
	}
	for index := 2; index < 4; index++ {
		id := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", index+1)
		if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created)
			VALUES ($1::uuid, 'film', $2, 2000, $3)`, id, fmt.Sprintf("Film %d", index+1), index+1); err != nil {
			t.Fatal(err)
		}
	}
	servertest.WaitUntil(t, "the standby to take over and enrich two more films", func() bool {
		return servertest.CountRows(t, database.Name, `SELECT count(*) FROM title_enrichment WHERE fetched_at IS NOT NULL`) == 4
	})
	stopSecond()
	select {
	case <-secondDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the second worker did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 8 {
		t.Errorf("two workers made %d provider requests for four films, want 8", requests)
	}
	for name, count := range queries {
		if count != 1 || !strings.HasPrefix(name, "Film ") {
			t.Errorf("film query %q was searched %d times, want once", name, count)
		}
	}
	if len(queries) != 4 {
		t.Errorf("searched %d distinct films, want 4", len(queries))
	}
	var nextRequestAt time.Time
	if err := pool.QueryRow(context.Background(), `SELECT next_request_at FROM enrichment_provider WHERE provider='tmdb'`).Scan(&nextRequestAt); err != nil {
		t.Fatal(err)
	}
	if got, want := nextRequestAt, clock.now(); !got.Equal(want) {
		t.Errorf("shared next request slot = %v, want %v after one interval per request", got, want)
	}
}

// A second worker cannot process the same provider call while the first holds
// the lock, and a single provider fault increments failure_count once and sets
// shared cooldown that keeps the next attempt inside Postgres from calling out.
func TestTwoWorkersDoNotDuplicateAFailedCallOrIncrementFailureTwice(t *testing.T) {
	pool, database := openEnrichmentPool(t)
	secondPool := openSecondPool(t, database)
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created)
		VALUES ($1, 'film', 'One Film', 2020, 1)`, testFilmID)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	newEnricher := func(pool *pgxpool.Pool) *Enricher {
		return &Enricher{
			Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
			APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
			Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
			Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		}
	}
	first, second := newEnricher(pool), newEnricher(secondPool)
	firstResult := make(chan error, 1)
	go func() {
		worked, err := first.runOnce(context.Background())
		if worked {
			firstResult <- errors.New("a failed call was reported as work")
			return
		}
		firstResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first worker never reached the provider")
	}
	worked, err := second.runOnce(context.Background())
	if err != nil || worked {
		t.Fatalf("the second worker while the first held the lock = %v, %v", worked, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("the second worker made %d provider calls while the first held the lock", calls.Load())
	}
	close(release)
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}
	var failureCount int
	var lastFailure string
	if err := pool.QueryRow(context.Background(), `SELECT failure_count, last_failure FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&failureCount, &lastFailure); err != nil {
		t.Fatal(err)
	}
	if failureCount != 1 || lastFailure != failureProvider {
		t.Errorf("after one failure = count %d last %q, want 1 and %s", failureCount, lastFailure, failureProvider)
	}
	var cooldown time.Time
	var providerReason string
	if err := pool.QueryRow(context.Background(), `SELECT cooldown_until, last_failure FROM enrichment_provider WHERE provider='tmdb'`).Scan(&cooldown, &providerReason); err != nil {
		t.Fatal(err)
	}
	if !cooldown.Equal(clock.Add(time.Minute)) || providerReason != failureProvider {
		t.Errorf("shared cooldown = %v %q, want %v %q", cooldown, providerReason, clock.Add(time.Minute), failureProvider)
	}
	worked, err = second.runOnce(context.Background())
	if err != nil || worked {
		t.Fatalf("a call inside shared cooldown = %v, %v", worked, err)
	}
	if calls.Load() != 1 {
		t.Errorf("a call inside shared cooldown contacted the provider: %d calls", calls.Load())
	}
	if err := pool.QueryRow(context.Background(), `SELECT failure_count FROM title_enrichment WHERE item_id = $1::uuid`, testFilmID).Scan(&failureCount); err != nil {
		t.Fatal(err)
	}
	if failureCount != 1 {
		t.Errorf("failure_count after cooldown observation = %d, want 1", failureCount)
	}
}

type pausingPutStore struct {
	store.Store
	mu          sync.Mutex
	armed       bool
	once        sync.Once
	releaseOnce sync.Once
	reached     chan struct{}
	release     chan struct{}
}

func (p *pausingPutStore) Put(ctx context.Context, key string, body io.Reader) error {
	if err := p.Store.Put(ctx, key, body); err != nil {
		return err
	}
	p.mu.Lock()
	armed := p.armed
	p.mu.Unlock()
	if armed {
		p.once.Do(func() {
			close(p.reached)
			<-p.release
		})
	}
	return nil
}

func (p *pausingPutStore) arm() {
	p.mu.Lock()
	p.armed = true
	p.mu.Unlock()
}

func (p *pausingPutStore) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

// A still refresh writes the object before its Postgres transaction, so the
// title_enrichment row is not locked while the made store is written.
func TestPersistResultDoesNotHoldTitleRowLockAcrossStillStoreWrite(t *testing.T) {
	pool, database := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	stillOne := paddedStill(t, 30, 1024)
	stillTwo := paddedStill(t, 180, 1024)
	paused := &pausingPutStore{
		Store: store.NewPosix(t.TempDir()), reached: make(chan struct{}), release: make(chan struct{}),
	}
	t.Cleanup(paused.unblock)
	var mu sync.Mutex
	body := stillOne
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		current := body
		mu.Unlock()
		switch request.URL.Path {
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"production_companies":[{"name":"Studio"}]}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":101,"overview":"Episode.","still_path":"/still.png"}`)
		case "/image/still.png":
			writer.Write(current)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: paused, MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	if worked, err := enricher.runOnce(context.Background()); err != nil || !worked {
		t.Fatalf("initial episode enrichment = %v, %v", worked, err)
	}
	paused.arm()
	mu.Lock()
	body = stillTwo
	mu.Unlock()
	clock = clock.Add(7*24*time.Hour + time.Hour)
	done := make(chan error, 1)
	go func() {
		worked, err := enricher.runOnce(context.Background())
		if err == nil && !worked {
			err = errors.New("refresh was not processed")
		}
		done <- err
	}()
	select {
	case <-paused.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh never reached the still store")
	}
	secondPool := openSecondPool(t, database)
	tx, err := secondPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var provider string
	err = tx.QueryRow(context.Background(), `SELECT provider FROM title_enrichment WHERE item_id = $1::uuid FOR UPDATE NOWAIT`, testEpisodeID).Scan(&provider)
	if err != nil {
		t.Errorf("title_enrichment row is locked across still store I/O: %v", err)
	} else if provider != "tmdb" {
		t.Errorf("row provider while paused = %q, want tmdb", provider)
	}
	tx.Rollback(context.Background()) //nolint:errcheck
	paused.unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh did not finish after the still store was released")
	}
}

// A matched episode whose local name or number changed refreshes its facts and
// clears the previous still when the new episode has no still, retiring the old
// object.
func TestInputChangesRenumberMatchedEpisodeWithoutStillClearsOldStill(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	insertShowEpisodeItems(t, pool)
	made := store.NewPosix(t.TempDir())
	stillOne := paddedStill(t, 30, 1024)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":22,"name":"Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"production_companies":[{"name":"Studio"}]}`)
		case "/3/tv/22/season/1/episode/1":
			io.WriteString(writer, `{"id":101,"overview":"Episode 1 synopsis.","still_path":"/one.png","vote_average":8.1}`)
		case "/3/tv/22/season/1/episode/2":
			io.WriteString(writer, `{"id":102,"overview":"Ep 2 synopsis.","still_path":"","vote_average":7.2}`)
		case "/image/one.png":
			writer.Write(stillOne)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: made, MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	step := func() bool {
		worked, err := enricher.runOnce(context.Background())
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		return worked
	}
	if !step() {
		t.Fatal("the episode was not enriched")
	}
	var oldKey string
	if err := pool.QueryRow(context.Background(), `SELECT still_key FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(&oldKey); err != nil {
		t.Fatal(err)
	}
	if oldKey == "" {
		t.Fatal("the initial episode has no still")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE items SET name = 'Episode 2', episode = 2 WHERE id = $1::uuid`, testEpisodeID); err != nil {
		t.Fatal(err)
	}
	if !step() {
		t.Fatal("the renumbered episode did not refresh")
	}
	var facts, stillLocation, stillKey, stillVersion, stillSHA *string
	var stillAt *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT facts->>'description', still_location, still_key,
			still_version, still_sha256, still_at
		FROM title_enrichment WHERE item_id = $1::uuid`, testEpisodeID).Scan(
		&facts, &stillLocation, &stillKey, &stillVersion, &stillSHA, &stillAt); err != nil {
		t.Fatal(err)
	}
	if facts == nil || *facts != "Ep 2 synopsis." {
		t.Errorf("renumbered episode facts = %v, want Ep 2 synopsis.", facts)
	}
	if stillLocation != nil || stillKey != nil || stillVersion != nil || stillSHA != nil || stillAt != nil {
		t.Errorf("renumbered episode without still kept still columns: %v %v %v %v %v",
			stillLocation, stillKey, stillVersion, stillSHA, stillAt)
	}
	if _, err := made.Stat(context.Background(), oldKey); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the old still object still exists after renumber: %v", err)
	}
}

// Repeated item-specific failures back off only the failing title and never
// starve newer healthy titles.
func TestRepeatedItemFailuresDoNotStarveNewerHealthyTitles(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	failingID := "88888888-8888-4888-8888-888888888888"
	healthyOne := "99999999-9999-4999-8999-999999999999"
	healthyTwo := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created) VALUES
		($1, 'film', 'Failing Film', 2000, 1),
		($2, 'film', 'Healthy Film One', 2001, 2)`, failingID, healthyOne)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			switch request.URL.Query().Get("query") {
			case "Failing Film":
				io.WriteString(writer, `{"results":[{"id":1,"title":"Failing Film","release_date":"2000-01-01"}]}`)
			case "Healthy Film One":
				io.WriteString(writer, `{"results":[{"id":2,"title":"Healthy Film One","release_date":"2001-01-01"}]}`)
			case "Healthy Film Two":
				io.WriteString(writer, `{"results":[{"id":3,"title":"Healthy Film Two","release_date":"2002-01-01"}]}`)
			default:
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/1":
			io.WriteString(writer, "null")
		case "/3/movie/2":
			io.WriteString(writer, `{"id":2,"overview":"Healthy one."}`)
		case "/3/movie/3":
			io.WriteString(writer, `{"id":3,"overview":"Healthy two."}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	enricher := &Enricher{
		Pool: pool, Made: store.NewPosix(t.TempDir()), MadeLocation: "made", Key: "key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, MinInterval: time.Nanosecond,
		Refresh: 7 * 24 * time.Hour, FailureBase: time.Minute, FailureMax: 24 * time.Hour,
	}
	step := func() bool {
		worked, err := enricher.runOnce(context.Background())
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		return worked
	}
	start := clock
	if step() {
		t.Fatal("the first failing item was reported as work")
	}
	var failureCount int
	var retryAt time.Time
	var lastFailure string
	if err := pool.QueryRow(context.Background(), `SELECT failure_count, retry_at, last_failure
		FROM title_enrichment WHERE item_id = $1::uuid`, failingID).Scan(&failureCount, &retryAt, &lastFailure); err != nil {
		t.Fatal(err)
	}
	if failureCount != 1 || !retryAt.Equal(start.Add(time.Minute)) || lastFailure != failureBadResponse {
		t.Errorf("first failure = count %d retry %v last %q, want 1, %v, %s",
			failureCount, retryAt, lastFailure, start.Add(time.Minute), failureBadResponse)
	}
	if !step() {
		t.Fatal("the newer healthy title was not enriched after the earlier failure")
	}
	var healthyFacts string
	if err := pool.QueryRow(context.Background(), `SELECT facts->>'description' FROM title_enrichment WHERE item_id = $1::uuid`, healthyOne).Scan(&healthyFacts); err != nil {
		t.Fatal(err)
	}
	if healthyFacts != "Healthy one." {
		t.Errorf("healthy one facts = %q", healthyFacts)
	}
	clock = retryAt.Add(time.Second)
	if step() {
		t.Fatal("the repeated failing retry was reported as work")
	}
	if err := pool.QueryRow(context.Background(), `SELECT failure_count, retry_at, last_failure
		FROM title_enrichment WHERE item_id = $1::uuid`, failingID).Scan(&failureCount, &retryAt, &lastFailure); err != nil {
		t.Fatal(err)
	}
	if failureCount != 2 || !retryAt.Equal(clock.Add(2*time.Minute)) || lastFailure != failureBadResponse {
		t.Errorf("second failure = count %d retry %v last %q, want 2, %v, %s",
			failureCount, retryAt, lastFailure, clock.Add(2*time.Minute), failureBadResponse)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, created)
		VALUES ($1, 'film', 'Healthy Film Two', 2002, 3)`, healthyTwo); err != nil {
		t.Fatal(err)
	}
	if !step() {
		t.Fatal("a newer healthy title was starved by the older failing title")
	}
	var healthyTwoFacts string
	if err := pool.QueryRow(context.Background(), `SELECT facts->>'description' FROM title_enrichment WHERE item_id = $1::uuid`, healthyTwo).Scan(&healthyTwoFacts); err != nil {
		t.Fatal(err)
	}
	if healthyTwoFacts != "Healthy two." {
		t.Errorf("healthy two facts = %q", healthyTwoFacts)
	}
	var cooldown *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT cooldown_until FROM enrichment_provider WHERE provider='tmdb'`).Scan(&cooldown); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	if cooldown != nil {
		t.Errorf("an item-specific failure set a provider cooldown until %v", *cooldown)
	}
	if enricher.stateName() != stateEnabled {
		t.Errorf("enricher state = %q, want enabled", enricher.stateName())
	}
}
