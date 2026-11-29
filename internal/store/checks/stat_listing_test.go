package checks_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"jellyscale/internal/store"
)

// listingNoKeys is an empty bucket's answer to a list.
const listingNoKeys = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket</Name><Prefix></Prefix><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`

// A key missing from a bucket that is gone is not reported as a missing key: the
// answer to the one-key list names the bucket, and the Stat fails with the store's
// fault instead.
func TestAStatOfAKeyInAMissingBucketIsNotNotFound(t *testing.T) {
	endpoint, _ := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("list-type") == "2" {
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusNotFound)
			io.WriteString(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`) //nolint:errcheck
			return
		}
		writer.WriteHeader(http.StatusNotFound) // A HEAD of a missing object answers 404, in a missing bucket too.
	})
	_, err := s3At(t, endpoint, "tenant").Stat(context.Background(), "seg/missing.m4s")
	if err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat of a key in a missing bucket: %v; want the store's failure, not not found", err)
	}
}

// A missing key's Stat lists at most one key, under the key itself, asking for one.
// It never lists the folder around the key.
func TestAStatOfAMissingKeyListsAtMostOneKeyUnderItself(t *testing.T) {
	endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("list-type") == "2" {
			writer.Header().Set("Content-Type", "application/xml")
			io.WriteString(writer, listingNoKeys) //nolint:errcheck
			return
		}
		writer.WriteHeader(http.StatusNotFound)
	})
	_, err := s3At(t, endpoint, "tenant").Stat(context.Background(), "seg/missing.m4s")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat of a missing key: %v; want ErrNotFound", err)
	}
	var lists []seenRequest
	for _, request := range seen.all() {
		if request.query.Get("list-type") == "2" {
			lists = append(lists, request)
		}
	}
	if len(lists) > 1 {
		t.Fatalf("Stat of a missing key sent %d lists; want at most one", len(lists))
	}
	for _, list := range lists {
		if prefix := list.query.Get("prefix"); prefix != "tenant/seg/missing.m4s/" {
			t.Errorf("the list asks for prefix %q; want the key followed by /", prefix)
		}
		if limit := list.query.Get("max-keys"); limit != "1" {
			t.Errorf("the list asks for max-keys %q; want 1", limit)
		}
	}
}

// A present object's Stat is one HEAD: it sends no list and no GET.
func TestAStatOfAPresentObjectSendsNoListAndNoGet(t *testing.T) {
	endpoint, seen := fakeS3(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", "4242")
		writer.Header().Set("ETag", `"v1"`)
		writer.WriteHeader(http.StatusOK)
	})
	size, err := s3At(t, endpoint, "tenant").Stat(context.Background(), "seg/present.m4s")
	if err != nil || size != 4242 {
		t.Fatalf("Stat of a present object: %d, %v; want 4242", size, err)
	}
	for _, request := range seen.all() {
		if request.method != http.MethodHead || request.query.Get("list-type") != "" {
			t.Errorf("Stat of a present object sent a %s with query %v; want a HEAD only", request.method, request.query)
		}
	}
}
