package store

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// An object store sends a request again after a fault that may pass, as a disk
// does, and counts it in the same series.
func TestAnS3RequestSentAgainIsCounted(t *testing.T) {
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Length", "6")
	}))
	defer server.Close()
	s, err := NewS3(S3Location{Name: t.Name(), Endpoint: server.URL, Bucket: "bucket", Region: "garage", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // Bounds a hang.
	defer cancel()
	retries := counterValue(t, storeRetries.WithLabelValues(t.Name()))
	if _, err := s.Stat(ctx, "film.mkv"); err != nil {
		t.Fatalf("Stat of a store that failed once with 503: %v", err)
	}
	if got := counterValue(t, storeRetries.WithLabelValues(t.Name())) - retries; got != 1 {
		t.Errorf("retries counted = %v, want 1", got)
	}
}
