// Checks of the store's behaviour through its exported API only, so that they
// build while the store's own tests wait for the time-bound seam.
package checks_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"

	"jellyscale/internal/store"
)

// seenRequest is one request a fake store received.
type seenRequest struct {
	method string
	query  url.Values
}

// requestLog keeps every request a fake store received.
type requestLog struct {
	mu   sync.Mutex
	seen []seenRequest
}

func (log *requestLog) add(request *http.Request) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.seen = append(log.seen, seenRequest{method: request.Method, query: request.URL.Query()})
}

// all returns the requests seen so far.
func (log *requestLog) all() []seenRequest {
	log.mu.Lock()
	defer log.mu.Unlock()
	return slices.Clone(log.seen)
}

// fakeS3 starts a store that answers each request with handler, and logs them.
func fakeS3(t *testing.T, handler http.HandlerFunc) (endpoint string, seen *requestLog) {
	t.Helper()
	seen = &requestLog{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seen.add(request)
		handler(writer, request)
	}))
	t.Cleanup(server.Close)
	return server.URL, seen
}

// s3At is an object store at endpoint, under prefix, signed with test credentials.
func s3At(t *testing.T, endpoint, prefix string) *store.S3 {
	t.Helper()
	t.Setenv("JELLYSCALE_S3_ACCESS_KEY", "testkey")
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", "testsecret")
	parsed, err := url.Parse("s3://bucket/" + prefix + "?endpoint=" + endpoint)
	if err != nil {
		t.Fatal(err)
	}
	objectStore, err := store.NewS3(parsed)
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}
