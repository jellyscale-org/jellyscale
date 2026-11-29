package store

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// answerBound is ten times the 10 seconds a request to a store may take to fail.
const answerBound = 100 * time.Second

// putStallBound is ten times the 30 seconds a Put attempt may make no progress.
const putStallBound = 310 * time.Second

// fakeS3 starts a store that answers each request with handler, and counts them.
func fakeS3(t *testing.T, handler http.HandlerFunc) (endpoint string, requests *atomic.Int64) {
	t.Helper()
	requests = new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		handler(writer, request)
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

// s3At is an object store at endpoint, under prefix, signed with test credentials.
func s3At(t *testing.T, endpoint, prefix string) *S3 {
	t.Helper()
	t.Setenv("JELLYSCALE_S3_ACCESS_KEY", "testkey")
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", "testsecret")
	parsed, err := url.Parse("s3://bucket/" + prefix + "?endpoint=" + endpoint)
	if err != nil {
		t.Fatal(err)
	}
	objectStore, err := NewS3(parsed)
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}

// A key that leaves its prefix is refused before any request reaches the store.
func TestAnObjectKeyThatLeavesItsPrefixSendsNoRequest(t *testing.T) {
	endpoint, requests := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})
	objectStore := s3At(t, endpoint, "tenant")
	ctx := context.Background()
	operations := []struct {
		name string
		run  func() error
	}{
		{"Put", func() error { return objectStore.Put(ctx, "../escape.mkv", strings.NewReader("x")) }},
		{"Stat", func() error { _, err := objectStore.Stat(ctx, "../escape.mkv"); return err }},
		{"Open", func() error {
			stream, err := objectStore.Open(ctx, "../escape.mkv", 0)
			if err == nil {
				stream.Close()
			}
			return err
		}},
		{"Delete", func() error { return objectStore.Delete(ctx, "../escape.mkv") }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			before := requests.Load()
			err := operation.run()
			if sent := requests.Load() - before; sent != 0 {
				t.Errorf("%s of ../escape.mkv sent %d request(s) to the store", operation.name, sent)
			}
			if err == nil {
				t.Errorf("%s of ../escape.mkv returned no error; want a refusal", operation.name)
			}
		})
	}
}

// A redirect from the store is not followed: the request, with its signature,
// never reaches the store it names.
func TestAnObjectStoreRedirectIsNotFollowed(t *testing.T) {
	elsewhere, elsewhereRequests := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere+request.URL.RequestURI(), http.StatusTemporaryRedirect)
	})
	stream, err := s3At(t, endpoint, "").Open(context.Background(), "film.mkv", 0)
	if err == nil {
		stream.Close()
	}
	if followed := elsewhereRequests.Load(); followed != 0 {
		t.Fatalf("a redirect from the store sent %d request(s) to the store it named", followed)
	}
	if err == nil {
		t.Fatal("Open of a redirected object returned no error; want a failure")
	}
}

// A store that accepts each request and never answers fails it within its
// bound, instead of holding it.
func TestAStoreThatNeverAnswersFailsEachRequestWithinItsBound(t *testing.T) {
	hold := make(chan struct{})
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-hold:
		case <-request.Context().Done():
		}
	})
	t.Cleanup(func() { close(hold) }) // Runs before the server closes.
	objectStore := s3At(t, endpoint, "")
	ctx := context.Background()
	operations := []struct {
		name string
		run  func() error
	}{
		{"Stat", func() error { _, err := objectStore.Stat(ctx, "film.mkv"); return err }},
		{"Open", func() error {
			stream, err := objectStore.Open(ctx, "film.mkv", 0)
			if err == nil {
				stream.Close()
			}
			return err
		}},
		{"Delete", func() error { return objectStore.Delete(ctx, "film.mkv") }},
		{"List", func() error { _, err := objectStore.List(ctx, ""); return err }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			t.Parallel()
			failed := make(chan error, 1)
			go func() { failed <- operation.run() }()
			select {
			case err := <-failed:
				if err == nil {
					t.Errorf("%s against a store that never answers returned no error", operation.name)
				}
			case <-time.After(answerBound):
				t.Fatalf("%s held its request for %v; a store that never answers must fail it within 10 seconds", operation.name, answerBound)
			}
		})
	}
}

// A Put attempt that makes no progress is ended by time, and the next attempt
// sends the same bytes.
func TestAStalledPutAttemptIsEndedAndSentAgain(t *testing.T) {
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
	body := []byte("the same bytes both times")
	objectStore := s3At(t, endpoint, "")
	done := make(chan error, 1)
	go func() { done <- objectStore.Put(context.Background(), "stalled.m4s", bytes.NewReader(body)) }()
	select {
	case <-arrivals:
	case <-time.After(answerBound):
		t.Fatal("no attempt reached the store")
	}
	select {
	case second := <-arrivals:
		if !bytes.Equal(second, body) {
			t.Fatalf("the second attempt sent %q; want the same bytes", second)
		}
	case <-time.After(putStallBound):
		t.Fatalf("the stalled attempt was not ended within %v: no second attempt arrived", putStallBound)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Put after its second attempt: %v", err)
		}
	case <-time.After(answerBound):
		t.Fatal("Put did not return after its second attempt was answered")
	}
}

// A store's error never carries the secret the request was signed with.
func TestAStoreErrorNeverEchoesTheSecret(t *testing.T) {
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusForbidden)
		io.WriteString(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>denied for testsecret</Message></Error>`) //nolint:errcheck
	})
	stream, err := s3At(t, endpoint, "").Open(context.Background(), "film.mkv", 0)
	if err == nil {
		stream.Close()
		t.Fatal("Open against a store that refuses the credentials returned no error")
	}
	if strings.Contains(err.Error(), "testsecret") {
		t.Fatalf("the error carries the secret: %v", err)
	}
}
