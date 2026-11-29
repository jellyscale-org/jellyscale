package store_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// listingNoKeys is an empty bucket's answer to a list.
const listingNoKeys = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket</Name><Prefix></Prefix><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`

// noSuchBucket is an object store's answer for a bucket that does not exist.
const noSuchBucket = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`

// seenRequest is one request a fake object store received.
type seenRequest struct {
	method string
	query  url.Values
}

// requestLog keeps every request a fake object store received.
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

// fakeS3 starts an object store that answers each request with handler, and
// logs every request it receives.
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

// s3At is the object store at endpoint, under prefix, with credentials of its own.
func s3At(t *testing.T, endpoint, prefix string) *store.S3 {
	t.Helper()
	objectStore, err := store.NewS3(store.S3Location{
		Name:            "films",
		Endpoint:        endpoint,
		Bucket:          "bucket",
		Region:          "garage",
		Prefix:          prefix,
		AccessKeyID:     "testkey",
		SecretAccessKey: "testsecret",
	})
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}

// shortened gives an object store one-second bounds, for the unit tier.
func shortened(objectStore *store.S3) *store.S3 {
	return store.ShortenBounds(objectStore, time.Second, time.Second, time.Second, time.Second)
}

// beside makes a films root and a folder beside it. The folder holds keep.txt,
// which nothing done through the root may reach.
func beside(t *testing.T) (root, outside string) {
	t.Helper()
	parent := t.TempDir()
	root = filepath.Join(parent, "films")
	outside = filepath.Join(parent, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

// plantLinks makes a films root, beside a folder, with links into that folder:
// a link to a file at the root, a link to a folder at the root, and a link to a
// folder two folders down. A link is never the last part of every key tried.
func plantLinks(t *testing.T) (root, outside string) {
	t.Helper()
	root, outside = beside(t)
	for _, dir := range []string{filepath.Join(root, "a"), filepath.Join(outside, "deeper")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "deeper", "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	pairs := [][2]string{ // Target, then the link to it.
		{filepath.Join(outside, "keep.txt"), filepath.Join(root, "file-link")},
		{outside, filepath.Join(root, "top-dir-link")},
		{outside, filepath.Join(root, "a", "dir-link")},
	}
	for _, pair := range pairs {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

// putFile stores content under key, failing the check if the store refuses it.
func putFile(t *testing.T, backend store.Store, key, content string) {
	t.Helper()
	if err := backend.Put(context.Background(), key, strings.NewReader(content)); err != nil {
		t.Fatalf("Put of %s: %v", key, err)
	}
}

// contentOf reads the file under key from its first byte, or fails the check.
func contentOf(t *testing.T, backend store.Store, key string) string {
	t.Helper()
	stream, _, err := backend.Open(context.Background(), key, 0, "")
	if err != nil {
		t.Fatalf("Open of %s: %v", key, err)
	}
	defer stream.Close()
	body, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("reading %s: %v", key, err)
	}
	return string(body)
}
