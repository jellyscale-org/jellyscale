package contract

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// testServer answers the one operation named, with no document or reasons.
func testServer(operationID, path string) *Server {
	server := &Server{
		routes: []route{{path: path, method: http.MethodGet, operation: operation{OperationID: operationID, WhoMayCall: "anyone-with-address"}}},
	}
	server.ready.Store(true)
	return server
}

// Opaque identifiers keep their capitals; only the path words are matched
// without regard to capitals.
func TestRoutingKeepsOpaqueIdentifiersExact(t *testing.T) {
	register("router-probe", func(_ *Server, writer http.ResponseWriter, _ *http.Request, params map[string]string) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(params["titleId"]))
	})
	t.Cleanup(func() { delete(handlers, "router-probe") })
	server := testServer("router-probe", "/api/{titleId}/details")
	for _, item := range []struct{ path, want string }{
		{"/api/AbC123/details", "AbC123"},
		{"/API/AbC123/DETAILS", "AbC123"},
	} {
		result := httptest.NewRecorder()
		server.ServeHTTP(result, httptest.NewRequest(http.MethodGet, item.path, nil))
		if result.Code != http.StatusOK || result.Body.String() != item.want {
			t.Errorf("GET %s: status %d, body %q; want 200, %q", item.path, result.Code, result.Body.String(), item.want)
		}
	}
}

// Every signed-in and web sign-in operation must carry no-store and Vary even
// when refused as unavailable before startup checks finish.
func TestStartupRefusalCarriesNoStoreAndVaryOnUncachedOperations(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	calls := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/api/v1/me"},
		{http.MethodGet, "/api/v1/me/"},
		{http.MethodGet, "/api/v1/devices"},
		{http.MethodDelete, "/api/v1/devices/5eb97db7-0e14-4f7e-a883-38f7173f875f"},
		{http.MethodPost, "/api/v1/sign-out"},
		{http.MethodGet, "/api/v1/sign-in/web"},
		{http.MethodPost, "/api/v1/sign-in/web"},
		{http.MethodGet, "/api/v1/sign-in/return"},
	}
	for _, call := range calls {
		result := httptest.NewRecorder()
		server.ServeHTTP(result, httptest.NewRequest(call.method, call.target, nil))
		if result.Code != http.StatusServiceUnavailable || !strings.Contains(result.Body.String(), `"reason":"unavailable"`) {
			t.Errorf("%s %s before ready: status %d, body %q; want 503 unavailable", call.method, call.target, result.Code, result.Body.String())
		}
		if got := result.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
			t.Errorf("%s %s before ready: Cache-Control %q, want no-store", call.method, call.target, got)
		}
		vary := strings.ToLower(strings.Join(result.Header().Values("Vary"), ", "))
		for _, want := range []string{"authorization", "cookie", "jellyscale-page-key"} {
			if !strings.Contains(vary, want) {
				t.Errorf("%s %s before ready: Vary %q lacks %q", call.method, call.target, result.Header().Values("Vary"), want)
			}
		}
	}
}

// Concurrent requests to the operator discovery namespace before Ready must
// not race with runAPI assigning Dependencies.OperatorDiscovery and calling
// Ready().
func TestOperatorDiscoveryStartupHasNoRace(t *testing.T) {
	for range 200 {
		deps := &Dependencies{}
		server, err := New(deps)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, OperatorDiscoveryPrefix+"hints", nil)
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusAccepted {
					t.Errorf("unexpected status %d", rec.Code)
				}
				if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
					t.Errorf("Cache-Control %q, want no-store", got)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			deps.OperatorDiscovery = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
			})
			server.Ready()
		}()
		close(start)
		wg.Wait()
	}
}

// /readyz reports 503 before Ready, 200 once ready, and 503 immediately after
// NotReady while existing routes continue serving during drain.
func TestReadyzFlipsTo503OnNotReadyWhileDraining(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string, wantStatus int) {
		t.Helper()
		result := httptest.NewRecorder()
		server.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		if result.Code != wantStatus {
			t.Errorf("GET %s: status %d, want %d (body %q)", path, result.Code, wantStatus, result.Body.String())
		}
		if path == "/readyz" && !strings.Contains(result.Header().Get("Cache-Control"), "no-store") {
			t.Errorf("GET /readyz: Cache-Control %q, want no-store", result.Header().Get("Cache-Control"))
		}
	}
	check("/readyz", http.StatusServiceUnavailable)
	server.Ready()
	check("/readyz", http.StatusOK)
	check("/api/v1/contract", http.StatusOK)
	server.NotReady()
	check("/readyz", http.StatusServiceUnavailable)
	check("/api/v1/contract", http.StatusOK)
}
