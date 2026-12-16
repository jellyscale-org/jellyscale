//go:build integration

package collection

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

type enrichmentFake struct {
	mu    sync.Mutex
	mode  string
	calls int
	still []byte
	other []byte
}

func (fake *enrichmentFake) set(mode string) {
	fake.mu.Lock()
	fake.mode = mode
	fake.mu.Unlock()
}

func (fake *enrichmentFake) count() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.calls
}

func openEnrichmentPool(t *testing.T) (*pgxpool.Pool, servertest.Database) {
	t.Helper()
	database := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User,
		Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, database
}

// A due title's failure backs off from one minute, doubling to a bound, keeps
// its cached facts and still, and is not called again inside the backoff. A
// repeated run with fresh facts makes no provider call.
func TestEnrichmentCachesFactsAndStillAndBacksOffWithExponentialRetry(t *testing.T) {
	pool, _ := openEnrichmentPool(t)
	const (
		filmID    = "11111111-1111-4111-8111-111111111111"
		showID    = "22222222-2222-4222-8222-222222222222"
		seasonID  = "33333333-3333-4333-8333-333333333333"
		episodeID = "44444444-4444-4444-8444-444444444444"
	)
	_, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, parent_id, name, year, season, episode, created) VALUES
		($1, 'film', NULL, 'Quiet Coast', 1961, NULL, NULL, 1),
		($2, 'show', NULL, 'The Harbour', 2012, NULL, NULL, 2),
		($3, 'season', $2, 'Season 01', NULL, 1, NULL, 3),
		($4, 'episode', $3, 'Episode 1', NULL, 1, 1, 4)`,
		filmID, showID, seasonID, episodeID)
	if err != nil {
		t.Fatal(err)
	}

	one, two := stillPNG(t, 30), stillPNG(t, 200)
	fake := &enrichmentFake{mu: sync.Mutex{}, mode: "ok", still: one, other: two}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fake.mu.Lock()
		fake.calls++
		mode := fake.mode
		fake.mu.Unlock()
		if strings.HasPrefix(request.URL.Path, "/image/") {
			if mode == "fail" {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if request.URL.Path == "/image/one.png" {
				writer.Write(fake.still)
			} else {
				writer.Write(fake.other)
			}
			return
		}
		if mode == "fail" {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		query := request.URL.Query()
		switch request.URL.Path {
		case "/3/search/movie":
			if query.Get("query") == "Quiet Coast" {
				io.WriteString(writer, `{"results":[{"id":11,"title":"Quiet Coast","release_date":"1961-01-01"}]}`)
			} else {
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/11":
			overview := "First overview."
			if mode == "updated" {
				overview = "Second overview."
			}
			fmt.Fprintf(writer, `{"id":11,"overview":%q,"genres":[{"name":"Drama"}],"production_companies":[{"name":"Studio One"}],"vote_average":7.8,"credits":{"cast":[{"name":"Performer A"}],"crew":[{"job":"Director","name":"Director A"}]}}`, overview)
		case "/3/search/tv":
			io.WriteString(writer, `{"results":[{"id":22,"name":"The Harbour","first_air_date":"2012-01-01"}]}`)
		case "/3/tv/22":
			io.WriteString(writer, `{"id":22,"genres":[{"name":"Mystery"}],"production_companies":[{"name":"Harbour Works"}],"aggregate_credits":{"cast":[{"name":"Performer B"}]}}`)
		case "/3/tv/22/season/1/episode/1":
			overview := "Episode overview."
			still := "/one.png"
			if mode == "updated" {
				overview = "Updated episode overview."
				still = "/two.png"
			}
			fmt.Fprintf(writer, `{"id":101,"overview":%q,"still_path":%q,"vote_average":8.1,"crew":[{"job":"Director","name":"Director B"}],"guest_stars":[{"name":"Performer C"}]}`, overview, still)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	madeFolder := t.TempDir()
	made := store.NewPosix(madeFolder)
	clock := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var logged strings.Builder
	enricher := &Enricher{
		Pool: pool, Made: made, MadeLocation: "made", Key: "integration-tmdb-key",
		APIBase: server.URL, ImageBase: server.URL + "/image", HTTPClient: server.Client(),
		Now: func() time.Time { return clock }, Refresh: 7 * 24 * time.Hour,
		FailureBase: time.Minute, FailureMax: 24 * time.Hour,
		MinInterval: time.Nanosecond, RequestTimeout: 5 * time.Second,
		Log: slog.New(slog.NewJSONHandler(&logged, nil)),
	}
	step := func() bool {
		t.Helper()
		worked, err := enricher.runOnce(context.Background())
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		return worked
	}

	if !step() || !step() {
		t.Fatal("the film and episode were not both enriched")
	}
	if got := fake.count(); got != 6 {
		t.Fatalf("initial enrichment made %d provider calls, want 6", got)
	}
	if step() {
		t.Fatal("a repeated run with fresh cache processed a title")
	}
	if got := fake.count(); got != 6 {
		t.Errorf("a repeated run with fresh cache made %d more provider calls", got-6)
	}
	var firstStillKey, firstStillVersion, firstFacts string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, still_version, facts::text
		FROM title_enrichment WHERE item_id = $1::uuid`, episodeID).Scan(&firstStillKey, &firstStillVersion, &firstFacts); err != nil {
		t.Fatal(err)
	}
	if firstStillKey == "" || firstStillVersion == "" || !strings.Contains(firstFacts, "Mystery") {
		t.Fatalf("episode enrichment = key %q version %q facts %s", firstStillKey, firstStillVersion, firstFacts)
	}

	// A failure after the refresh is due leaves facts and still in place. Keep
	// the episode's normal refresh out of the way so the film's backoff is
	// observed on its own.
	if _, err := pool.Exec(context.Background(), `UPDATE title_enrichment
		SET next_refresh_at = next_refresh_at + interval '2 days' WHERE item_id = $1::uuid`, episodeID); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(7*24*time.Hour + time.Hour)
	failureAt := clock
	fake.set("fail")
	if step() {
		t.Fatal("a failed refresh was reported as work done")
	}
	if got := fake.count(); got != 7 {
		t.Fatalf("first failure made %d total calls, want 7", got)
	}
	var failureCount int
	var retryAt time.Time
	if err := pool.QueryRow(context.Background(), `SELECT failure_count, retry_at
		FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&failureCount, &retryAt); err != nil {
		t.Fatal(err)
	}
	if failureCount != 1 || !retryAt.Equal(failureAt.Add(time.Minute)) {
		t.Errorf("first failure = count %d retry %v, want 1 and %v", failureCount, retryAt, failureAt.Add(time.Minute))
	}
	var stillKey, stillVersion, facts string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, still_version, facts::text
		FROM title_enrichment WHERE item_id = $1::uuid`, episodeID).Scan(&stillKey, &stillVersion, &facts); err != nil {
		t.Fatal(err)
	}
	if stillKey != firstStillKey || stillVersion != firstStillVersion || facts != firstFacts {
		t.Errorf("a failed refresh changed the cached episode enrichment")
	}

	// Inside the backoff nothing calls the provider again.
	clock = failureAt.Add(30 * time.Second)
	if step() {
		t.Fatal("a title was processed inside its backoff")
	}
	if got := fake.count(); got != 7 {
		t.Errorf("a call was made inside backoff: %d total", got)
	}

	// The next failure doubles the delay to two minutes.
	clock = failureAt.Add(time.Minute + time.Second)
	if step() {
		t.Fatal("a second failed refresh was reported as work done")
	}
	secondAt := clock
	if got := fake.count(); got != 8 {
		t.Errorf("second failure made %d total calls, want 8", got)
	}
	if err := pool.QueryRow(context.Background(), `SELECT failure_count, retry_at
		FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&failureCount, &retryAt); err != nil {
		t.Fatal(err)
	}
	if failureCount != 2 || !retryAt.Equal(secondAt.Add(2*time.Minute)) {
		t.Errorf("second failure = count %d retry %v, want 2 and %v", failureCount, retryAt, secondAt.Add(2*time.Minute))
	}
	if err := pool.QueryRow(context.Background(), `SELECT still_key, facts::text
		FROM title_enrichment WHERE item_id = $1::uuid`, episodeID).Scan(&stillKey, &facts); err != nil {
		t.Fatal(err)
	}
	if stillKey != firstStillKey || facts != firstFacts {
		t.Errorf("a second failure changed the cached episode enrichment")
	}

	// Recovery updates facts and replaces a changed still, deleting the old.
	clock = secondAt.Add(3 * time.Minute)
	fake.set("updated")
	if !step() {
		t.Fatal("the film did not refresh after its retry was due")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE title_enrichment
		SET next_refresh_at = $2 WHERE item_id = $1::uuid`, episodeID, clock.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if !step() {
		t.Fatal("the episode did not refresh after the film")
	}
	if step() {
		t.Fatal("fresh rows were processed again after recovery")
	}
	var newKey, newFacts string
	if err := pool.QueryRow(context.Background(), `SELECT still_key, facts::text
		FROM title_enrichment WHERE item_id = $1::uuid`, episodeID).Scan(&newKey, &newFacts); err != nil {
		t.Fatal(err)
	}
	if newKey == firstStillKey || newFacts == firstFacts || !strings.Contains(newFacts, "Updated episode overview.") {
		t.Errorf("recovery did not refresh episode facts/still: key %q facts %q", newKey, newFacts)
	}
	if _, err := made.Stat(context.Background(), firstStillKey); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("old still key %q still exists after replacement: %v", firstStillKey, err)
	}
	var filmFacts string
	if err := pool.QueryRow(context.Background(), `SELECT facts::text FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&filmFacts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(filmFacts, "Second overview.") {
		t.Errorf("film facts after recovery = %s", filmFacts)
	}
	if strings.Contains(logged.String(), "integration-tmdb-key") {
		t.Errorf("enricher log carries the key: %s", logged.String())
	}
}
