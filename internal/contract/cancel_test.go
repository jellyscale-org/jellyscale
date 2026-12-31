package contract

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/playback"
)

func failureCount(operation, cause string) int {
	line := countedLine{before: "Failed " + cause + " in " + operation + ": ", after: " in the last minute."}
	defaultCounter.mu.Lock()
	defer defaultCounter.mu.Unlock()
	return defaultCounter.counts[line]
}

func randomSecret(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func closedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// Bind an ephemeral port and close it immediately so dials fail cleanly without Docker.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.Listener.Addr().String()
	srv.Close()
	pool, err := pgxpool.New(context.Background(), "postgres://invented:invented@"+addr+"/invented?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestCanceledOrExpiredLinkCheckProducesNoWarningOrUnavailable(t *testing.T) {
	pool := closedPool(t)
	server, err := New(&Dependencies{
		Role:           "stream",
		LinkLookupWait: time.Second,
		Playback:       &playback.Service{Pool: pool},
	})
	if err != nil {
		t.Fatal(err)
	}
	secret := randomSecret(t)

	for _, ctxCase := range []struct {
		name string
		make func() (context.Context, func())
	}{
		{"canceled", func() (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
		{"deadline exceeded", func() (context.Context, func()) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}},
	} {
		t.Run("sendPlaybackFile/"+ctxCase.name, func(t *testing.T) {
			beforeLog := failureCount("getPlaybackFile", "a link could not be checked")
			ctx, cancel := ctxCase.make()
			defer cancel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/playbacks/"+secret+"/film.mkv", nil).WithContext(ctx)
			server.sendPlaybackFile(rec, req, map[string]string{"link": secret, "file": "film.mkv"})
			if rec.Code == http.StatusServiceUnavailable {
				t.Errorf("sendPlaybackFile answered 503 unavailable for %s caller: %s", ctxCase.name, rec.Body.String())
			}
			if got := failureCount("getPlaybackFile", "a link could not be checked") - beforeLog; got != 0 {
				t.Errorf("link-check failure logged %d times for %s caller, want 0", got, ctxCase.name)
			}
		})

		t.Run("openStream/"+ctxCase.name, func(t *testing.T) {
			beforeLog := failureCount("getPlaybackSegment", "a link could not be checked")
			beforeUnavail := contractSegmentRefusalCount(t, "unavailable")
			ctx, cancel := ctxCase.make()
			defer cancel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/playbacks/"+secret+"/video/0.m4s", nil).WithContext(ctx)
			if _, ok := server.openStream(rec, req, "getPlaybackSegment", map[string]string{"link": secret}); ok {
				t.Fatalf("openStream succeeded with %s caller", ctxCase.name)
			}
			if rec.Code == http.StatusServiceUnavailable {
				t.Errorf("openStream answered 503 unavailable for %s caller: %s", ctxCase.name, rec.Body.String())
			}
			if got := failureCount("getPlaybackSegment", "a link could not be checked") - beforeLog; got != 0 {
				t.Errorf("link-check failure logged %d times for %s caller, want 0", got, ctxCase.name)
			}
			if got := contractSegmentRefusalCount(t, "unavailable") - beforeUnavail; got != 0 {
				t.Errorf("unavailable refusal rose by %v for %s caller, want 0", got, ctxCase.name)
			}
		})
	}

	// Genuine DB failure with live caller still logs and answers 503 unavailable.
	t.Run("openStream/live caller genuine failure", func(t *testing.T) {
		beforeLog := failureCount("getPlaybackSegment", "a link could not be checked")
		beforeUnavail := contractSegmentRefusalCount(t, "unavailable")
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/playbacks/"+secret+"/video/0.m4s", nil)
		if _, ok := server.openStream(rec, req, "getPlaybackSegment", map[string]string{"link": secret}); ok {
			t.Fatal("openStream succeeded against closed DB")
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
		if got := failureCount("getPlaybackSegment", "a link could not be checked") - beforeLog; got != 1 {
			t.Errorf("link-check failure logged %d times for genuine DB failure, want 1", got)
		}
		if got := contractSegmentRefusalCount(t, "unavailable") - beforeUnavail; got != 1 {
			t.Errorf("unavailable refusal rose by %v for genuine DB failure, want 1", got)
		}
	})
}
