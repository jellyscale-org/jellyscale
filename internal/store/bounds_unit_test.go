package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// unitGuard ends a wait that never comes, ten times what a right build takes
// with the bounds shortened to a second. No check asserts a duration.
const unitGuard = 20 * time.Second

// A Stat that nothing answers fails with the timeout fault, at its request bound.
func TestAStoreThatNeverAnswersFailsItsStatAsTimeout(t *testing.T) {
	hold := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-hold:
		case <-request.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(hold) }) // Runs before the server closes.
	objectStore := shortenS3Bounds(objectStoreAt(t, server.URL), time.Second, time.Second)
	failed := make(chan error, 1)
	go func() {
		_, err := objectStore.Stat(context.Background(), "film.mkv")
		failed <- err
	}()
	select {
	case err := <-failed:
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("Stat against a store that never answers: %v; want ErrTimeout", err)
		}
	case <-time.After(unitGuard):
		t.Fatalf("the Stat held its request past %v", unitGuard)
	}
}

// A Put attempt that makes no progress is ended at its stall bound, and the
// next attempt sends the same bytes.
func TestAStalledPutAttemptIsSentAgainWithTheSameBytes(t *testing.T) {
	release := make(chan struct{})
	arrivals := make(chan []byte, 4)
	attempts := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, _ := io.ReadAll(request.Body)
		arrivals <- data
		if attempts.Add(1) == 1 {
			select {
			case <-release:
			case <-request.Context().Done():
			}
			return
		}
		writer.Header().Set("ETag", `"second"`)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	objectStore := shortenS3Bounds(objectStoreAt(t, server.URL), time.Second, time.Second)
	body := []byte("the same bytes both times")
	done := make(chan error, 1)
	go func() { done <- objectStore.Put(context.Background(), "stalled.m4s", bytes.NewReader(body)) }()
	select {
	case <-arrivals:
	case <-time.After(unitGuard):
		t.Fatal("no attempt reached the store")
	}
	select {
	case second := <-arrivals:
		if !bytes.Equal(second, body) {
			t.Fatalf("the second attempt sent %q; want the same bytes", second)
		}
	case <-time.After(unitGuard):
		t.Fatalf("the stalled attempt was not ended within %v: no second attempt arrived", unitGuard)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Put after its second attempt: %v", err)
		}
	case <-time.After(unitGuard):
		t.Fatal("Put did not return after its second attempt was answered")
	}
}

// objectStoreAt is an object store at endpoint, signed with test credentials.
func objectStoreAt(t *testing.T, endpoint string) *S3 {
	t.Helper()
	t.Setenv("JELLYSCALE_S3_ACCESS_KEY", "testkey")
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", "testsecret")
	parsed, err := url.Parse("s3://bucket?endpoint=" + endpoint)
	if err != nil {
		t.Fatal(err)
	}
	objectStore, err := NewS3(parsed)
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}
