package store

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Stat gives an object's size and version on every backend. A missing key is
// ErrNotFound, an empty object is size 0 and not missing, a replaced object has
// its new size, and a key that leaves the root is bad-key.
func TestConformanceStat(t *testing.T) {
	for name, s := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			put := func(key string, size int) {
				t.Helper()
				if err := s.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("x"), size))); err != nil {
					t.Fatal(err)
				}
			}
			put("seg/big.m4s", 100_000)
			if object, err := s.Stat(ctx, "seg/big.m4s"); err != nil || object.Size != 100_000 {
				t.Fatalf("Stat of a 100000 byte object: %+v, %v", object, err)
			}
			if _, err := s.Stat(ctx, "seg/missing.m4s"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Stat of a missing key: %v, want ErrNotFound", err)
			}
			put("seg/empty.m4s", 0)
			if object, err := s.Stat(ctx, "seg/empty.m4s"); err != nil || object.Size != 0 {
				t.Fatalf("Stat of an empty object: %+v, %v, want size 0 and no error", object, err)
			}
			put("seg/big.m4s", 7)
			if object, err := s.Stat(ctx, "seg/big.m4s"); err != nil || object.Size != 7 {
				t.Fatalf("Stat after a replace by 7 bytes: %+v, %v", object, err)
			}
			for _, key := range []string{"../outside", "seg/../../outside", "../../outside"} {
				if _, err := s.Stat(ctx, key); !errors.Is(err, ErrBadKey) {
					t.Fatalf("Stat(%q): %v, want ErrBadKey", key, err)
				}
			}
		})
	}
}

// On disk, a key that leaves the root is bad-key, though a file beside the root exists.
func TestPosixStatStaysInsideRoot(t *testing.T) {
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "secret"), []byte("twelve bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewPosix(filepath.Join(parent, "root"))
	if _, err := s.Stat(context.Background(), "../secret"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("Stat(../secret): %v, want ErrBadKey", err)
	}
}

// A server that fails is an error that is not ErrNotFound: the caller must not take it for a key that is
// not there yet.
func TestS3StatFailureIsNotNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	s, err := NewS3(S3Location{Name: "films", Endpoint: server.URL, Bucket: "bucket", Region: "garage", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second) // Bounds the SDK's retries: a hang.
	defer cancel()
	if _, err := s.Stat(ctx, "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat against a server that answers 500: %v, want an error that is not ErrNotFound", err)
	}
}
