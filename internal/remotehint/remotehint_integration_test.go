//go:build integration

package remotehint

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/testenv/servertest"
)

func openTestPool(t *testing.T, d servertest.Database) *pgxpool.Pool {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: d.Name, User: d.User, Password: d.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestRemoteHintEndpointEndToEndAndMultiReplica(t *testing.T) {
	ctx := context.Background()
	db := servertest.NewDatabase(t)
	pool := openTestPool(t, db)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	token := "abcdef0123456789abcdef0123456789abcdef0123456789"

	cfg1 := Config{
		Pool:           pool,
		Token:          token,
		Locations:      []string{"films", "archive"},
		ScanInterval:   15 * time.Minute,
		ScheduledScans: true,
		Log:            logger,
	}
	cfg2 := cfg1
	api1 := New(cfg1)
	api2 := New(cfg2)
	srv1 := httptest.NewServer(api1)
	t.Cleanup(srv1.Close)
	srv2 := httptest.NewServer(api2)
	t.Cleanup(srv2.Close)

	post := func(base, endpoint, auth, ver string, payload any) *http.Response {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, base+Prefix+endpoint, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if ver != "" {
			req.Header.Set(VersionHeader, ver)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	// Unconfigured/disabled, bad auth, unknown location, and traversal paths queue nothing.
	disabledSrv := httptest.NewServer(New(Config{Pool: pool, Locations: []string{"films"}, Log: logger}))
	t.Cleanup(disabledSrv.Close)
	if resp := post(disabledSrv.URL, "hints", "Bearer "+token, "1", map[string]any{
		"location": "films",
		"hints":    []map[string]any{{"folder": "Films/Disabled Should Not Queue (2024)"}},
	}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", resp.StatusCode)
	}
	if resp := post(srv1.URL, "hints", "Bearer wrong-credential-value-never-logged-12345", "1", map[string]any{
		"location": "films",
		"hints":    []map[string]any{{"folder": "Films/Bad Auth (2024)"}},
	}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}
	if resp := post(srv1.URL, "hints", "Bearer "+token, "1", map[string]any{
		"location": "unknown",
		"hints":    []map[string]any{{"folder": "Films/Unknown Loc (2024)"}},
	}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown location status = %d, want 404", resp.StatusCode)
	}
	if resp := post(srv1.URL, "hints", "Bearer "+token, "1", map[string]any{
		"location": "films",
		"hints":    []map[string]any{{"folder": "Films/Good (2024)"}, {"folder": "../escape/Secret"}},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal status = %d, want 400", resp.StatusCode)
	}
	if resp := post(srv1.URL, "hints", "Bearer "+token, "2", map[string]any{
		"location": "films",
		"hints":    []map[string]any{{"folder": "Films/Wrong Version (2024)"}},
	}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("version mismatch status = %d, want 409", resp.StatusCode)
	}
	if n := servertest.CountRows(t, db.Name, "SELECT count(*) FROM scan_hints"); n != 0 {
		t.Fatalf("refused requests queued %d scan_hints rows, want 0", n)
	}

	// Accepted hints across two api replicas persist durably with external=true.
	if resp := post(srv1.URL, "hints", "Bearer "+token, "1", map[string]any{
		"location": "films",
		"hints":    []map[string]any{{"folder": "Films/Cobalt Lantern (2024)", "needsStability": true}},
	}); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("api1 hints status = %d, want 202", resp.StatusCode)
	}
	if resp := post(srv2.URL, "hints", "Bearer "+token, "1", map[string]any{
		"location": "archive",
		"hints":    []map[string]any{{"folder": "Shows/Harbor Glass (2023)/Season 01"}},
	}); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("api2 hints status = %d, want 202", resp.StatusCode)
	}
	var extCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM scan_hints WHERE kind = 'folder' AND external = true").Scan(&extCount); err != nil {
		t.Fatal(err)
	}
	if extCount != 2 {
		t.Fatalf("external scan_hints count = %d, want 2", extCount)
	}
	if got := metricCounterVal(t, api1, "jellyscale_discovery_hints_accepted_total", map[string]string{"location": "films"}); got != 1 {
		t.Fatalf("api1 accepted hints metric = %v, want 1", got)
	}
	if got := metricCounterVal(t, api2, "jellyscale_discovery_hints_accepted_total", map[string]string{"location": "archive"}); got != 1 {
		t.Fatalf("api2 accepted hints metric = %v, want 1", got)
	}

	// Catch-up coalescing: api1 queues one scan for films; api2 for archive coalesces into it.
	resp := post(srv1.URL, "catch-up", "Bearer "+token, "1", map[string]any{"location": "films", "reason": "queue overflow"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("api1 catch-up status = %d, want 202", resp.StatusCode)
	}
	var body1 map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body1); err != nil {
		t.Fatal(err)
	}
	if body1["status"] != "queued" || body1["scanQueued"] != true {
		t.Fatalf("api1 catch-up body = %v, want queued", body1)
	}

	// Second catch-up for the same location on api2 is blocked by durable Postgres cooldown.
	resp = post(srv2.URL, "catch-up", "Bearer "+token, "1", map[string]any{"location": "films", "reason": "duplicate overflow"})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("api2 duplicate catch-up status = %d, want 429 (cross-replica cooldown)", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 catch-up missing Retry-After")
	}

	// Catch-up for a second location on api2 coalesces into the single waiting scan.
	resp = post(srv2.URL, "catch-up", "Bearer "+token, "1", map[string]any{"location": "archive", "reason": "watcher restarted"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("api2 archive catch-up status = %d, want 202", resp.StatusCode)
	}
	var body2 map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body2); err != nil {
		t.Fatal(err)
	}
	if body2["status"] != "coalesced" || body2["scanQueued"] != false {
		t.Fatalf("api2 archive catch-up body = %v, want coalesced", body2)
	}
	if n := servertest.CountRows(t, db.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'"); n != 1 {
		t.Fatalf("waiting scans = %d, want 1", n)
	}

	// Heartbeat persists separately from local worker state.
	if err := collection.SaveWatchStatus(ctx, pool, "worker-1", collection.WatchStatus{
		Location:       "films",
		ConfiguredMode: "auto",
		EffectiveMode:  "scheduled-only",
		Health:         "unsupported",
		Reason:         "nfs mount",
		IsLeader:       false,
	}); err != nil {
		t.Fatal(err)
	}
	if resp := post(srv1.URL, "heartbeat", "Bearer "+token, "1", map[string]any{
		"location":   "films",
		"health":     "healthy",
		"reason":     "",
		"watchCount": 37,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d, want 200", resp.StatusCode)
	}
	rows, err := collection.ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var filmsRow collection.WatchStatus
	for _, r := range rows {
		if r.Location == "films" {
			filmsRow = r
		}
	}
	if filmsRow.Health != "unsupported" || filmsRow.Reason != "nfs mount" {
		t.Fatalf("heartbeat clobbered local worker status: %+v", filmsRow)
	}
	if filmsRow.RemoteHealth != "healthy" || filmsRow.RemoteWatchCount != 37 || filmsRow.RemoteUpdatedAt == nil {
		t.Fatalf("heartbeat not persisted properly: %+v", filmsRow)
	}

	// Ensure refusal logs never echoed paths, titles, or credentials.
	logs := logBuf.String()
	for _, forbidden := range []string{token, "wrong-credential", "escape", "Disabled Should Not Queue", "Bad Auth", "Wrong Version"} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("logs leaked %q:\n%s", forbidden, logs)
		}
	}
}

func TestRemoteCatchUpScheduledScansOffRecordsMissedEvents(t *testing.T) {
	ctx := context.Background()
	db := servertest.NewDatabase(t)
	pool := openTestPool(t, db)
	token := "fedcba9876543210fedcba9876543210fedcba9876543210"

	srv := httptest.NewServer(New(Config{
		Pool:           pool,
		Token:          token,
		Locations:      []string{"films"},
		ScheduledScans: false,
	}))
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+Prefix+"catch-up", strings.NewReader(`{"location":"films","reason":"remote inotify overflow"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(VersionHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("catch-up status = %d, want 202", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "missed-events-recorded" || body["scanQueued"] != false || body["missedEvents"] != true {
		t.Fatalf("unexpected body: %v", body)
	}
	if n := servertest.CountRows(t, db.Name, "SELECT count(*) FROM scans"); n != 0 {
		t.Fatalf("scans queued with scheduled scans off = %d, want 0", n)
	}
	if n := servertest.CountRows(t, db.Name, "SELECT count(*) FROM scan_hints WHERE kind = 'reconcile'"); n != 0 {
		t.Fatalf("reconcile hints queued with scheduled scans off = %d, want 0", n)
	}
	rows, err := collection.ListWatchStatus(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].MissedEventsAt == nil || rows[0].MissedEventsReason != "remote inotify overflow" {
		t.Fatalf("missed events status not recorded: %+v", rows)
	}
}

func TestRemoteHintsPendingQueueCapAcrossReplicas(t *testing.T) {
	db := servertest.NewDatabase(t)
	pool := openTestPool(t, db)
	token := "1234567890abcdef1234567890abcdef1234567890abcdef"

	cfg := Config{
		Pool:      pool,
		Token:     token,
		Locations: []string{"films", "archive"},
		Limits: Limits{
			MaxPendingHintsPerLocation: 2,
			MaxPendingHintsGlobal:      3,
			HintGlobalBurst:            50,
			HintGlobalRate:             50,
			HintLocationBurst:          50,
			HintLocationRate:           50,
		},
	}
	api1 := httptest.NewServer(New(cfg))
	t.Cleanup(api1.Close)
	api2 := httptest.NewServer(New(cfg))
	t.Cleanup(api2.Close)

	postHints := func(base, loc string, folders ...string) *http.Response {
		t.Helper()
		hints := make([]map[string]any, len(folders))
		for i, f := range folders {
			hints[i] = map[string]any{"folder": f}
		}
		raw, err := json.Marshal(map[string]any{"location": loc, "hints": hints})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, base+Prefix+"hints", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(VersionHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	// Replica 1 inserts 2 hints for films (reaches per-location cap of 2).
	if resp := postHints(api1.URL, "films", "Films/One", "Films/Two"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("films initial batch status = %d, want 202", resp.StatusCode)
	}
	// Replica 2 tries to insert a 3rd distinct folder for films -> 429 + Retry-After.
	resp := postHints(api2.URL, "films", "Films/Three")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over per-location cap status = %d Retry-After=%q, want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// Coalescing an already-existing folder still succeeds when the queue is full.
	if resp := postHints(api2.URL, "films", "Films/One"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("coalescing existing folder at cap status = %d, want 202", resp.StatusCode)
	}
	// Healthy second location can still add 1 row (reaching global cap of 3).
	if resp := postHints(api1.URL, "archive", "Shows/One"); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("archive first row status = %d, want 202", resp.StatusCode)
	}
	// Adding a 2nd archive row exceeds global cap of 3 -> 429 + Retry-After.
	resp = postHints(api2.URL, "archive", "Shows/Two")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over global cap status = %d Retry-After=%q, want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if n := servertest.CountRows(t, db.Name, "SELECT count(*) FROM scan_hints WHERE kind = 'folder'"); n != 3 {
		t.Fatalf("scan_hints count = %d, want 3 (caps enforced across replicas)", n)
	}
}
