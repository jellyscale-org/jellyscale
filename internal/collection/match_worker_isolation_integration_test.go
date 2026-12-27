//go:build integration

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

func TestAPIFaultTimeoutAndBacklogDoNotStopWorker(t *testing.T) {
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	ctx := context.Background()
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

	var filmID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key)
		VALUES (gen_random_uuid(), 'film', 'Healthy Film', 2001, 'healthy film', 'H', 'healthy film') RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}

	// API faces 401 rejection, 500 error, and unreachable upstream in turn.
	failingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failingAPI.Close()

	// Bad key (401)
	badKeySvc := &MatchService{Pool: pool, Key: "bad-key", APIBase: failingAPI.URL, MinInterval: time.Millisecond, RequestTimeout: time.Second, OverallTimeout: time.Second}
	if _, err := badKeySvc.Suggestions(ctx, filmID, "", false, 0, false); !errors.Is(err, ErrMetadataProviderUnavailable) {
		t.Fatalf("bad key err = %v, want ErrMetadataProviderUnavailable", err)
	}
	// Provider 500
	errSvc := &MatchService{Pool: pool, Key: "api-key", APIBase: failingAPI.URL, MinInterval: time.Millisecond, RequestTimeout: time.Second, OverallTimeout: time.Second}
	if _, err := errSvc.Suggestions(ctx, filmID, "", false, 0, false); !errors.Is(err, ErrMetadataProviderUnavailable) {
		t.Fatalf("500 err = %v, want ErrMetadataProviderUnavailable", err)
	}
	// Local slot backlog (next_request_at far ahead of maxWait)
	if _, err := pool.Exec(ctx, `INSERT INTO enrichment_provider (provider, next_request_at, updated_at)
		VALUES ('tmdb', now() + interval '30 seconds', now())
		ON CONFLICT (provider) DO UPDATE SET next_request_at = EXCLUDED.next_request_at`); err != nil {
		t.Fatal(err)
	}
	backlogSvc := &MatchService{Pool: pool, Key: "api-key", APIBase: failingAPI.URL, MinInterval: time.Millisecond, RequestTimeout: 200 * time.Millisecond, OverallTimeout: time.Second}
	if _, err := backlogSvc.Suggestions(ctx, filmID, "", false, 0, false); !errors.Is(err, ErrMetadataProviderUnavailable) {
		t.Fatalf("backlog err = %v, want ErrMetadataProviderUnavailable", err)
	}

	var cooldown *time.Time
	_ = pool.QueryRow(ctx, `SELECT cooldown_until FROM enrichment_provider WHERE provider = 'tmdb'`).Scan(&cooldown)
	if cooldown != nil && cooldown.After(time.Now()) {
		t.Fatalf("API faults/backlog wrote shared cooldown %v", *cooldown)
	}

	// Reset pacing slot so the healthy worker pass runs right away.
	if _, err := pool.Exec(ctx, `UPDATE enrichment_provider SET next_request_at = NULL WHERE provider = 'tmdb'`); err != nil {
		t.Fatal(err)
	}
	var workerCalls int
	healthyTMDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workerCalls++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 77, "title": "Healthy Film", "release_date": "2001-05-01"},
				},
			})
		case "/3/movie/77":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 77, "title": "Healthy Film", "original_title": "Healthy Original",
				"release_date": "2001-05-01", "runtime": 95, "overview": "Enriched cleanly.",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer healthyTMDB.Close()

	enricher := &Enricher{
		Pool:           pool,
		Made:           store.NewPosix(t.TempDir()),
		MadeLocation:   "made",
		Key:            "worker-key",
		APIBase:        healthyTMDB.URL,
		ImageBase:      healthyTMDB.URL,
		BackdropBase:   healthyTMDB.URL,
		MinInterval:    time.Millisecond,
		RequestTimeout: 2 * time.Second,
	}
	worked, err := enricher.runOnce(ctx)
	if err != nil || !worked || workerCalls == 0 {
		t.Fatalf("worker runOnce = (worked=%v, err=%v, calls=%d), want worked=true calls>0", worked, err, workerCalls)
	}
	enrichment, err := EnrichmentOf(ctx, pool, filmID)
	if err != nil {
		t.Fatal(err)
	}
	if enrichment.Facts.Title == nil || *enrichment.Facts.Title != "Healthy Film" ||
		enrichment.Facts.OriginalTitle == nil || *enrichment.Facts.OriginalTitle != "Healthy Original" ||
		enrichment.Facts.Year == nil || *enrichment.Facts.Year != 2001 ||
		enrichment.Facts.RuntimeMs == nil || *enrichment.Facts.RuntimeMs != 95*60*1000 {
		t.Fatalf("unexpected worker stored facts: %+v", enrichment.Facts)
	}
}

func TestWorkerMidItemLocalCooldownLeavesTitleDue(t *testing.T) {
	db := servertest.NewDatabase(t)
	host, port := servertest.PostgresAddress(t)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", db.User, db.Password, host, port, db.Name)
	ctx := context.Background()
	pool, err := dbtest.OpenDSN(ctx, dsn)
	if err != nil {
		t.Fatalf("open migrated pool: %v", err)
	}
	t.Cleanup(pool.Close)

	var filmID string
	if err := pool.QueryRow(ctx, `INSERT INTO items (id, kind, name, year, sort_name, sort_group, name_key)
		VALUES (gen_random_uuid(), 'film', 'Mid Cooldown Film', 2004, 'mid cooldown film', 'M', 'mid cooldown film') RETURNING id::text`).Scan(&filmID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	shortCooldown := now.Add(2 * time.Second)
	injectCooldown := true
	detailCalls := 0
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/search/movie":
			if injectCooldown {
				injectCooldown = false
				if _, err := pool.Exec(ctx, `INSERT INTO enrichment_provider (provider, cooldown_until, last_failure, updated_at)
					VALUES ('tmdb', $1, 'rate-limited', $2)
					ON CONFLICT (provider) DO UPDATE SET cooldown_until = EXCLUDED.cooldown_until, last_failure = EXCLUDED.last_failure, updated_at = EXCLUDED.updated_at`,
					shortCooldown, now); err != nil {
					t.Errorf("inject cooldown: %v", err)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 88, "title": "Mid Cooldown Film", "release_date": "2004-06-01"}},
			})
		case "/3/movie/88":
			detailCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 88, "title": "Mid Cooldown Film", "release_date": "2004-06-01", "runtime": 100,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdb.Close()

	enricher := &Enricher{
		Pool:           pool,
		Made:           store.NewPosix(t.TempDir()),
		MadeLocation:   "made",
		Key:            "worker-key",
		APIBase:        tmdb.URL,
		ImageBase:      tmdb.URL,
		BackdropBase:   tmdb.URL,
		Now:            func() time.Time { return now },
		MinInterval:    time.Millisecond,
		RequestTimeout: 2 * time.Second,
	}

	worked, err := enricher.runOnce(ctx)
	if err != nil || worked {
		t.Fatalf("first runOnce = (worked=%v, err=%v), want (false, nil)", worked, err)
	}
	if detailCalls != 0 {
		t.Errorf("detail calls during cooldown = %d, want 0", detailCalls)
	}
	var failureCount int
	err = pool.QueryRow(ctx, `SELECT failure_count FROM title_enrichment WHERE item_id = $1::uuid`, filmID).Scan(&failureCount)
	if err == nil && failureCount > 0 {
		t.Errorf("local cooldown recorded failure_count=%d against title", failureCount)
	}
	var storedCooldown time.Time
	if err := pool.QueryRow(ctx, `SELECT cooldown_until FROM enrichment_provider WHERE provider = 'tmdb'`).Scan(&storedCooldown); err != nil {
		t.Fatal(err)
	}
	if !storedCooldown.Equal(shortCooldown) {
		t.Errorf("shared cooldown escalated to %v, want unchanged %v", storedCooldown, shortCooldown)
	}

	// Once the short cooldown passes, the title is still due and enriches cleanly.
	now = shortCooldown.Add(time.Second)
	worked, err = enricher.runOnce(ctx)
	if err != nil || !worked || detailCalls != 1 {
		t.Fatalf("second runOnce = (worked=%v, err=%v, detailCalls=%d), want (true, nil, 1)", worked, err, detailCalls)
	}
}
