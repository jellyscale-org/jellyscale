//go:build integration

package checks_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// answerBound is ten times the 10 seconds a request to a store may take to fail.
const answerBound = 100 * time.Second

// putStallBound is ten times the 30 seconds a Put attempt may make no progress.
const putStallBound = 310 * time.Second

// The production bounds end a Stat that nothing answers, and a Put whose first
// attempt stalls is sent again with the same bytes. Both run at once, so the
// check takes as long as the stalled Put's first attempt. Nothing here asserts a
// duration: each wait is a hang guard, ten times what a right build takes.
func TestTheProductionBoundsEndAHungStatAndAStalledPut(t *testing.T) {
	// Cleanups run last in first out: each release is registered after its
	// server, so it runs before the server waits for its held requests.
	hold := make(chan struct{})
	hungEndpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-hold:
		case <-request.Context().Done():
		}
	})
	t.Cleanup(func() { close(hold) })
	arrivals := make(chan []byte, 4)
	attempts := new(atomic.Int64)
	stallRelease := make(chan struct{})
	stalledServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, _ := io.ReadAll(request.Body)
		arrivals <- data
		if attempts.Add(1) == 1 {
			select {
			case <-stallRelease:
			case <-request.Context().Done():
			}
			return
		}
		writer.Header().Set("ETag", `"second"`)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(stalledServer.Close)
	t.Cleanup(func() { close(stallRelease) })
	hungStore := s3At(t, hungEndpoint, "")
	stalledStore := s3At(t, stalledServer.URL, "")

	t.Run("a Stat that nothing answers fails", func(t *testing.T) {
		t.Parallel()
		failed := make(chan error, 1)
		go func() {
			_, err := hungStore.Stat(context.Background(), "film.mkv")
			failed <- err
		}()
		select {
		case err := <-failed:
			if err == nil {
				t.Error("a Stat that nothing answered returned no error")
			}
		case <-time.After(answerBound):
			t.Fatalf("the Stat held its request for %v; a store that never answers must fail it within 10 seconds", answerBound)
		}
	})

	t.Run("a Put whose first attempt stalls is sent again", func(t *testing.T) {
		t.Parallel()
		body := []byte("the same bytes both times")
		done := make(chan error, 1)
		go func() { done <- stalledStore.Put(context.Background(), "stalled.m4s", bytes.NewReader(body)) }()
		select {
		case <-arrivals:
		case <-time.After(answerBound):
			t.Fatal("no attempt reached the store")
		}
		select {
		case second := <-arrivals:
			if !bytes.Equal(second, body) {
				t.Errorf("the second attempt sent %q; want the same bytes", second)
			}
		case <-time.After(putStallBound):
			t.Fatalf("the stalled attempt was not ended within %v: no second attempt arrived", putStallBound)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Put after its second attempt: %v", err)
			}
		case <-time.After(answerBound):
			t.Fatal("Put did not return after its second attempt was answered")
		}
	})
}
