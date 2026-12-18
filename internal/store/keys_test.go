package store_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// A key that is not a valid key is bad-key for every operation, before any
// request reaches an object store, and nothing beside the root is touched.
func TestAKeyThatLeavesItsRootIsBadKey(t *testing.T) {
	t.Run("on disk", func(t *testing.T) {
		root, outside := beside(t)
		films := store.NewPosix(root)
		ctx := context.Background()
		calls := []struct {
			name string
			run  func() error
		}{
			{"Stat", func() error { _, err := films.Stat(ctx, "../outside/keep.txt"); return err }},
			{"Open", func() error {
				stream, _, err := films.Open(ctx, "../outside/keep.txt", 0, "")
				if err == nil {
					stream.Close()
				}
				return err
			}},
			{"Put", func() error { return films.Put(ctx, "../outside/new.txt", strings.NewReader("new")) }},
			{"Delete", func() error { return films.Delete(ctx, "../outside/keep.txt") }},
		}
		for _, call := range calls {
			if err := call.run(); !errors.Is(err, store.ErrBadKey) {
				t.Errorf("%s of ../outside/...: %v; want ErrBadKey", call.name, err)
			}
		}
		if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
			t.Errorf("a Delete through ../ removed the file beside the root: %v", err)
		}
		if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
			t.Error("a Put through ../ wrote a file beside the root")
		}
	})
	t.Run("on an object store", func(t *testing.T) {
		endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
			writer.WriteHeader(http.StatusOK)
		})
		objectStore := s3At(t, endpoint, "tenant")
		ctx := context.Background()
		calls := []struct {
			name string
			run  func() error
		}{
			{"Put", func() error { return objectStore.Put(ctx, "../escape.mkv", strings.NewReader("x")) }},
			{"Stat", func() error { _, err := objectStore.Stat(ctx, "../escape.mkv"); return err }},
			{"Open", func() error {
				stream, _, err := objectStore.Open(ctx, "../escape.mkv", 0, "")
				if err == nil {
					stream.Close()
				}
				return err
			}},
			{"Delete", func() error { return objectStore.Delete(ctx, "../escape.mkv") }},
		}
		for _, call := range calls {
			before := len(seen.all())
			err := call.run()
			if sent := len(seen.all()) - before; sent != 0 {
				t.Errorf("%s of ../escape.mkv sent %d request(s) to the store", call.name, sent)
			}
			if !errors.Is(err, store.ErrBadKey) {
				t.Errorf("%s of ../escape.mkv: %v; want ErrBadKey", call.name, err)
			}
		}
	})
}

// A redirect from an object store is not followed: the request, with its
// signature, never reaches the store the redirect names.
func TestAnObjectStoreRedirectIsNotFollowed(t *testing.T) {
	elsewhere, elsewhereSeen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	})
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, elsewhere+request.URL.RequestURI(), http.StatusTemporaryRedirect)
	})
	stream, _, err := s3At(t, endpoint, "").Open(context.Background(), "film.mkv", 0, "")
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

// A store that refuses the credentials fails the request as refused, and the
// error carries no credential.
func TestARefusedRequestIsErrRefusedWithoutItsCredential(t *testing.T) {
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusForbidden)
		io.WriteString(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>denied for testsecret</Message></Error>`) //nolint:errcheck
	})
	stream, _, err := s3At(t, endpoint, "").Open(context.Background(), "film.mkv", 0, "")
	if err == nil {
		stream.Close()
		t.Fatal("Open against a store that refuses the credentials returned no error")
	}
	if !errors.Is(err, store.ErrRefused) {
		t.Fatalf("Open against a store that refuses the credentials: %v; want ErrRefused", err)
	}
	if strings.Contains(err.Error(), "testsecret") {
		t.Fatalf("the error carries the credential: %v", err)
	}
}

// A location that is gone answers unreachable, never not found: a bucket that
// does not exist, and a disk root that is gone.
func TestAGoneLocationAnswersUnreachableNotNotFound(t *testing.T) {
	t.Run("a bucket that does not exist", func(t *testing.T) {
		endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodHead {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusNotFound)
			io.WriteString(writer, noSuchBucket) //nolint:errcheck
		})
		objectStore := s3At(t, endpoint, "tenant")
		ctx := context.Background()
		if _, err := objectStore.Stat(ctx, "seg/missing.m4s"); !errors.Is(err, store.ErrUnreachable) {
			t.Errorf("Stat of a key in a missing bucket: %v; want ErrUnreachable", err)
		}
		stream, _, err := objectStore.Open(ctx, "seg/missing.m4s", 0, "")
		if err == nil {
			stream.Close()
		}
		if !errors.Is(err, store.ErrUnreachable) {
			t.Errorf("Open of a key in a missing bucket: %v; want ErrUnreachable", err)
		}
	})
	t.Run("a disk root that is gone", func(t *testing.T) {
		films := store.NoPause(store.NewPosix(filepath.Join(t.TempDir(), "unmounted")))
		ctx := context.Background()
		if _, err := films.Stat(ctx, "seg/a.m4s"); !errors.Is(err, store.ErrUnreachable) {
			t.Errorf("Stat under a missing root: %v; want ErrUnreachable", err)
		}
		stream, _, err := films.Open(ctx, "seg/a.m4s", 0, "")
		if err == nil {
			stream.Close()
		}
		if !errors.Is(err, store.ErrUnreachable) {
			t.Errorf("Open under a missing root: %v; want ErrUnreachable", err)
		}
	})
}

// A present object's Stat is one HEAD. A missing key's Stat sends at most one
// list, under the key itself, asking for one key: never the folder around it.
func TestStatSendsOnlyTheRequestsTheDesignNames(t *testing.T) {
	t.Run("a present object is one HEAD", func(t *testing.T) {
		endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Length", "4242")
			writer.Header().Set("ETag", `"v1"`)
			writer.WriteHeader(http.StatusOK)
		})
		object, err := s3At(t, endpoint, "tenant").Stat(context.Background(), "seg/present.m4s")
		if err != nil || object.Size != 4242 {
			t.Fatalf("Stat of a present object: %+v, %v; want size 4242", object, err)
		}
		if requests := seen.all(); len(requests) != 1 || requests[0].method != http.MethodHead {
			t.Errorf("Stat of a present object sent %d request(s); want one HEAD", len(requests))
		}
	})
	t.Run("a missing key sends at most one list, under the key itself", func(t *testing.T) {
		endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Query().Get("list-type") == "2" {
				writer.Header().Set("Content-Type", "application/xml")
				io.WriteString(writer, listingNoKeys) //nolint:errcheck
				return
			}
			writer.WriteHeader(http.StatusNotFound)
		})
		if _, err := s3At(t, endpoint, "tenant").Stat(context.Background(), "seg/missing.m4s"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Stat of a missing key: %v; want ErrNotFound", err)
		}
		lists := 0
		for _, request := range seen.all() {
			if request.query.Get("list-type") == "" {
				continue
			}
			lists++
			if prefix := request.query.Get("prefix"); prefix != "tenant/seg/missing.m4s/" {
				t.Errorf("the list asks for prefix %q; want the key followed by /", prefix)
			}
			if limit := request.query.Get("max-keys"); limit != "1" {
				t.Errorf("the list asks for max-keys %q; want 1", limit)
			}
		}
		if lists > 1 {
			t.Errorf("Stat of a missing key sent %d lists; want at most one", lists)
		}
	})
}
