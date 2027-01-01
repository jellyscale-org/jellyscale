//go:build integration

package playback_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/contract"
	"jellyscale/internal/metrics"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

type statStubStore struct {
	stat func(ctx context.Context, key string) (store.Object, error)
}

func (s statStubStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, errors.New("unused")
}
func (s statStubStore) Stat(ctx context.Context, key string) (store.Object, error) {
	return s.stat(ctx, key)
}
func (s statStubStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, errors.New("unused")
}
func (s statStubStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, errors.New("unused")
}
func (s statStubStore) Put(context.Context, string, io.Reader) error { return errors.New("unused") }
func (s statStubStore) Delete(context.Context, string) error         { return errors.New("unused") }
func (s statStubStore) Holds(context.Context) (bool, error)          { return false, errors.New("unused") }

type deadlineCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	err  error
}

func newDeadlineCtx() (context.Context, func()) {
	c := &deadlineCtx{Context: context.Background(), done: make(chan struct{})}
	return c, func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = context.DeadlineExceeded
			c.mu.Unlock()
			close(c.done)
		})
	}
}

func (c *deadlineCtx) Done() <-chan struct{} { return c.done }
func (c *deadlineCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func unavailableSegmentRefusals(t *testing.T) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler(transcode.StreamCollectors()...).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	const prefix = `jellyscale_segment_requests_refused_total{reason="unavailable"} `
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if raw, ok := strings.CutPrefix(line, prefix); ok {
			n, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return n
		}
	}
	t.Fatal("missing unavailable segment refusal metric")
	return 0
}

// A viewer canceling or hitting its deadline while sendPlaybackFile stats the
// film produces no 503 unavailable; a real store.ErrTimeout still answers 503.
func TestSendPlaybackFileStatCallerCancelVsStoreTimeout(t *testing.T) {
	r := startReplica(t)
	link := r.play(playbacks.Plan{
		Location: "films", Key: "film.mkv", Token: "v1", Size: 100, Extension: ".mkv", MimeType: "video/x-matroska",
	})

	for _, tc := range []struct {
		name       string
		setupCtx   func() (context.Context, func())
		stat       func(ctx context.Context, expire func()) (store.Object, error)
		wantStatus int
	}{
		{
			name:     "caller canceled during stat",
			setupCtx: func() (context.Context, func()) { return context.WithCancel(context.Background()) },
			stat: func(ctx context.Context, cancel func()) (store.Object, error) {
				cancel()
				return store.Object{}, ctx.Err()
			},
			wantStatus: http.StatusOK, // Handler returned silently without writing 503 (answerWriter flushes empty 200).
		},
		{
			name:     "caller deadline expired during stat",
			setupCtx: newDeadlineCtx,
			stat: func(ctx context.Context, expire func()) (store.Object, error) {
				expire()
				return store.Object{}, ctx.Err()
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "genuine store timeout with live caller",
			setupCtx:   func() (context.Context, func()) { return context.WithCancel(context.Background()) },
			stat:       func(context.Context, func()) (store.Object, error) { return store.Object{}, store.ErrTimeout },
			wantStatus: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, expire := tc.setupCtx()
			defer expire()
			var calledStat bool
			srv, err := contract.New(&contract.Dependencies{
				DB: r.pool, PublicAddress: "http://127.0.0.1", Role: "stream", Playback: r.service,
				Stores: map[string]store.Store{"films": statStubStore{stat: func(callCtx context.Context, _ string) (store.Object, error) {
					calledStat = true
					return tc.stat(callCtx, expire)
				}}},
				SendProgress: 30 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			srv.Ready()
			rec := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
			req := httptest.NewRequest(http.MethodGet, link+"film.mkv", nil).WithContext(ctx)
			srv.ServeHTTP(rec, req)
			if !calledStat {
				t.Fatal("handler did not reach files.Stat")
			}
			body := rec.ResponseWriter.(*httptest.ResponseRecorder).Body.String()
			if rec.status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.status, tc.wantStatus, body)
			}
			if tc.wantStatus == http.StatusOK && body != "" {
				t.Fatalf("expected empty body when handler returned silently on canceled/expired caller, got %q", body)
			}
			if tc.wantStatus == http.StatusServiceUnavailable && !strings.Contains(body, `"reason":"unavailable"`) {
				t.Fatalf("expected unavailable refusal body, got %q", body)
			}
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

// While Postgres is away, a viewer canceling or hitting its deadline during
// OpenLink or a segment-cut index lookup receives its context error, never a
// raw DB-away error or 503 unavailable.
func TestCancelDuringDBOutageOnLinkCheckAndSegmentCut(t *testing.T) {
	r := startReplica(t)
	r.play(r.filmPlan())
	link, err := r.service.OpenLink(context.Background(), r.secret)
	if err != nil {
		t.Fatal(err)
	}
	link.Plan.Delivery = "hls"
	link.Plan.ActiveStream = "video"
	link.Plan.Streams = map[string]playbacks.PlanStream{
		"video": {Reencoded: false, LengthMs: 60000, ReadingID: uuid.NewString()},
	}

	r.proxy.Away()
	t.Cleanup(r.proxy.Back)

	for _, tc := range []struct {
		name    string
		makeCtx func() (context.Context, func())
		wantErr error
	}{
		{"canceled", func() (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, context.Canceled},
		{"deadline exceeded", func() (context.Context, func()) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.makeCtx()
			defer cancel()
			if _, err := r.service.OpenLink(ctx, r.secret); !errors.Is(err, tc.wantErr) {
				t.Errorf("OpenLink with %s caller during DB outage = %v, want %v", tc.name, err, tc.wantErr)
			}
			beforeUnavail := unavailableSegmentRefusals(t)
			if _, err := r.service.Segment(ctx, link, "video", "0"); !errors.Is(err, tc.wantErr) {
				t.Errorf("Segment cut with %s caller during DB outage = %v, want %v", tc.name, err, tc.wantErr)
			}
			if got := unavailableSegmentRefusals(t) - beforeUnavail; got != 0 {
				t.Errorf("unavailable refusal rose by %v for %s caller during DB outage, want 0", got, tc.name)
			}
		})
	}
}
