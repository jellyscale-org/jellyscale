package checks_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// A key that leaves its prefix is refused before any request reaches the store.
func TestAnObjectKeyThatLeavesItsPrefixSendsNoRequest(t *testing.T) {
	endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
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
			before := len(seen.all())
			err := operation.run()
			if sent := len(seen.all()) - before; sent != 0 {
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
	elsewhere, elsewhereSeen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere+request.URL.RequestURI(), http.StatusTemporaryRedirect)
	})
	stream, err := s3At(t, endpoint, "").Open(context.Background(), "film.mkv", 0)
	if err == nil {
		stream.Close()
	}
	if followed := len(elsewhereSeen.all()); followed != 0 {
		t.Fatalf("a redirect from the store sent %d request(s) to the store it named", followed)
	}
	if err == nil {
		t.Fatal("Open of a redirected object returned no error; want a failure")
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
	if errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused request reads as a missing object: %v", err)
	}
}
