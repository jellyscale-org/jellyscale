package contract

import (
	"net/http"
	"net/http/httptest"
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
