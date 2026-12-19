package store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// A request is counted as sent again only once it is: a caller that gives up in
// the pause before the second attempt gets its own error, and nothing is sent or
// counted. The bubble's clock puts the caller's end in the middle of the pause,
// whatever the host's speed.
func TestAnS3RequestIsNotCountedAsSentAgainForACallerThatGaveUpInThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := &S3{name: t.Name(), requestBound: time.Minute}
		caller, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(pauses[0]/2, cancel)
		retries := counterValue(t, storeRetries.WithLabelValues(remote.name))
		sent := 0
		err := remote.request(caller, func(context.Context) error {
			sent++
			return &droppedError{err: io.EOF}
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a request whose caller gave up in the pause: %v, want context.Canceled", err)
		}
		if sent != 1 {
			t.Errorf("sent %d times, want once: the caller left before the second", sent)
		}
		if got := counterValue(t, storeRetries.WithLabelValues(remote.name)) - retries; got != 0 {
			t.Errorf("retries counted = %v, want none: the request was never sent again", got)
		}
	})
}
