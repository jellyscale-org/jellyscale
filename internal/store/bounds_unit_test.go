package store_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// unitGuard ends a wait that never comes: ten times what a right build takes
// with the bounds shortened to a second. No check asserts a duration.
const unitGuard = 20 * time.Second

// A request that nothing answers fails as timeout at its bound: a Stat, and an
// Open that gets no first byte.
func TestAnUnansweredRequestFailsAsTimeout(t *testing.T) {
	hold := make(chan struct{})
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-hold:
		case <-request.Context().Done():
		}
	})
	t.Cleanup(func() { close(hold) }) // Runs before the server closes.
	objectStore := shortened(s3At(t, endpoint, ""))
	ctx := context.Background()
	calls := []struct {
		name string
		run  func() error
	}{
		{"Stat", func() error { _, err := objectStore.Stat(ctx, "film.mkv"); return err }},
		{"Open", func() error {
			stream, _, err := objectStore.Open(ctx, "film.mkv", 0, "")
			if err == nil {
				stream.Close()
			}
			return err
		}},
	}
	for _, call := range calls {
		t.Run(call.name, func(t *testing.T) {
			failed := make(chan error, 1)
			go func() { failed <- call.run() }()
			select {
			case err := <-failed:
				if !errors.Is(err, store.ErrTimeout) {
					t.Errorf("%s of a store that never answers: %v; want ErrTimeout", call.name, err)
				}
			case <-time.After(unitGuard):
				t.Fatalf("%s held its request past %v", call.name, unitGuard)
			}
		})
	}
}

// A read whose body stops partway fails as timeout at its wait bound, and is
// not resumed.
func TestAReadThatStallsMidBodyFailsAsTimeoutAndIsNotResumed(t *testing.T) {
	release := make(chan struct{})
	gets := new(atomic.Int64)
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		gets.Add(1)
		writer.Header().Set("Content-Length", "1000")
		writer.WriteHeader(http.StatusOK)
		writer.Write(bytes.Repeat([]byte("x"), 100)) //nolint:errcheck
		writer.(http.Flusher).Flush()
		select {
		case <-release:
		case <-request.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	objectStore := shortened(s3At(t, endpoint, ""))
	stream, _, err := objectStore.Open(context.Background(), "film.mkv", 0, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer stream.Close()
	var data []byte
	var readErr error
	done := make(chan struct{})
	go func() {
		data, readErr = io.ReadAll(stream)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(unitGuard):
		t.Fatalf("the read held past %v", unitGuard)
	}
	if !errors.Is(readErr, store.ErrTimeout) {
		t.Errorf("the read of a body that stopped: %v, after %d bytes; want ErrTimeout", readErr, len(data))
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("the read was resumed: %d GETs; want one", n)
	}
}

// A Put attempt that makes no progress is ended at its stall bound, and the next
// attempt sends the same bytes.
func TestAStalledPutAttemptIsSentAgainWithTheSameBytes(t *testing.T) {
	release := make(chan struct{})
	arrivals := make(chan []byte, 4)
	attempts := new(atomic.Int64)
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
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
	})
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	objectStore := shortened(s3At(t, endpoint, ""))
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
