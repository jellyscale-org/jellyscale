package contract

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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

// A panic after part of an answer was written is answered as a refusal, not
// as a success with a refusal inside it, and the crash is logged with a place.
func TestPanicAfterPartialWriteIsARefusalAndAFailureLine(t *testing.T) {
	var lines bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lines, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	register("panic-probe", func(_ *Server, writer http.ResponseWriter, _ *http.Request, _ map[string]string) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("part-of-an-answer"))
		panic("a value that must never reach a log or an answer")
	})
	t.Cleanup(func() { delete(handlers, "panic-probe") })
	server := testServer("panic-probe", "/panic")
	result := httptest.NewRecorder()
	server.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if result.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", result.Code)
	}
	if strings.Contains(result.Body.String(), "part-of-an-answer") {
		t.Errorf("the answer holds the partial success: %q", result.Body.String())
	}
	if !strings.Contains(result.Body.String(), `"reason":"failed"`) && !strings.Contains(result.Body.String(), `"reason": "failed"`) {
		t.Errorf("the answer is not a failed refusal: %q", result.Body.String())
	}
	logged := lines.String()
	if !strings.Contains(logged, "Failed a crash at ") || !strings.Contains(logged, ".go:") {
		t.Errorf("no failure line naming the crash's location:\n%s", logged)
	}
	if !strings.Contains(logged, "in panic-probe: 1 in the last minute.") {
		t.Errorf("no failure line naming the operation:\n%s", logged)
	}
	if strings.Contains(logged, "a value that must never reach a log or an answer") {
		t.Errorf("the panic value reached the log:\n%s", logged)
	}
}
