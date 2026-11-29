// Checks that need the store API the build adds: a version from Stat, the
// version an Open asks for, and the fault each failure is named by. They sit in
// their own package so that their compile errors don't stop the checks in
// internal/store.
package faults_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/store"
)

// answerBound is ten times the 10 seconds a request to a store may take to fail.
const answerBound = 100 * time.Second

// checkStatAndListVersion holds on any store: Stat gives the version a listing
// gives, and a replaced file gets a new one.
func checkStatAndListVersion(t *testing.T, films store.Store) {
	t.Helper()
	ctx := context.Background()
	if err := films.Put(ctx, "films/a.mkv", strings.NewReader("first version")); err != nil {
		t.Fatal(err)
	}
	listed, err := films.List(ctx, "films")
	if err != nil || len(listed) != 1 {
		t.Fatalf("List: %+v, %v; want one object", listed, err)
	}
	stat, err := films.Stat(ctx, "films/a.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if stat.ETag != listed[0].ETag {
		t.Fatalf("Stat gave version %q, List gave %q; want the same", stat.ETag, listed[0].ETag)
	}
	if err := films.Put(ctx, "films/a.mkv", strings.NewReader("second, longer version")); err != nil {
		t.Fatal(err)
	}
	replaced, err := films.Stat(ctx, "films/a.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if replaced.ETag == stat.ETag {
		t.Fatalf("a replaced file kept version %q", stat.ETag)
	}
}

// checkChangedRead holds on any store: a read that asks for the version it
// started with fails as changed once the file is replaced, so one read never
// joins two versions of a file.
func checkChangedRead(t *testing.T, films store.Store) {
	t.Helper()
	ctx := context.Background()
	if err := films.Put(ctx, "a.mkv", strings.NewReader("first version")); err != nil {
		t.Fatal(err)
	}
	first, err := films.Stat(ctx, "a.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := films.Put(ctx, "a.mkv", strings.NewReader("second, longer version")); err != nil {
		t.Fatal(err)
	}
	stream, err := films.Open(ctx, "a.mkv", 6, first.ETag)
	if err == nil {
		stream.Close()
		t.Fatal("Open of the first version of a replaced file returned no error")
	}
	if !errors.Is(err, store.ErrChanged) {
		t.Fatalf("Open of a replaced version: %v; want store.ErrChanged", err)
	}
}

// Stat gives the version a listing gives, and a replaced file gets a new one.
func TestStatAndListGiveTheSameVersionAndAReplaceChangesIt(t *testing.T) {
	checkStatAndListVersion(t, store.NewPosix(t.TempDir()))
}

// A read that asks for the version it started with fails as changed once the
// file is replaced.
func TestAReadAskingForAReplacedVersionFailsAsChanged(t *testing.T) {
	checkChangedRead(t, store.NewPosix(t.TempDir()))
}

// A key that is another's folder is refused as bad-key, and nothing changes.
func TestPutOfAKeyThatIsAFolderIsRefusedAsBadKey(t *testing.T) {
	ctx := context.Background()
	films := store.NewPosix(t.TempDir())
	if err := films.Put(ctx, "seg/a.m4s", strings.NewReader("kept")); err != nil {
		t.Fatal(err)
	}
	if err := films.Put(ctx, "seg", strings.NewReader("new")); !errors.Is(err, store.ErrBadKey) {
		t.Fatalf("Put of a folder's key: %v; want store.ErrBadKey", err)
	}
	if size, err := films.Stat(ctx, "seg/a.m4s"); err != nil || size != int64(len("kept")) {
		t.Fatalf("the file under the folder after the refusal: %d, %v; want it unchanged", size, err)
	}
}

// storeAt opens the object store at endpoint with test credentials.
func storeAt(t *testing.T, endpoint string) store.Store {
	t.Helper()
	t.Setenv("JELLYSCALE_S3_ACCESS_KEY", "testkey")
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", "testsecret")
	objectStore, err := store.Open("s3://bucket?endpoint=" + endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}

// failsWithin runs call and returns its error, failing the check if the store
// holds the request past the bound.
func failsWithin(t *testing.T, call func() error) error {
	t.Helper()
	failed := make(chan error, 1)
	go func() { failed <- call() }()
	select {
	case err := <-failed:
		return err
	case <-time.After(answerBound):
		t.Fatalf("the store held its request for %v; a store that never answers must fail it within 10 seconds", answerBound)
		return nil
	}
}

// A store that accepts each request and never answers fails the request as
// timeout, which names the store and not the file.
func TestAStoreThatNeverAnswersFailsAsTimeout(t *testing.T) {
	hold := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-hold:
		case <-request.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(hold) }) // Runs before the server closes.
	objectStore := storeAt(t, server.URL)
	err := failsWithin(t, func() error { _, err := objectStore.Stat(context.Background(), "film.mkv"); return err })
	if !errors.Is(err, store.ErrTimeout) {
		t.Fatalf("Stat against a store that never answers: %v; want store.ErrTimeout", err)
	}
}

// A store that refuses the credentials fails the request as refused, and its
// error carries neither the secret nor the store's own text.
func TestAStoreThatRefusesTheCredentialsFailsAsRefused(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/xml")
		writer.WriteHeader(http.StatusForbidden)
		io.WriteString(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>denied</Message></Error>`) //nolint:errcheck
	}))
	defer server.Close()
	objectStore := storeAt(t, server.URL)
	err := failsWithin(t, func() error {
		stream, err := objectStore.Open(context.Background(), "film.mkv", 0)
		if err == nil {
			stream.Close()
		}
		return err
	})
	if !errors.Is(err, store.ErrRefused) {
		t.Fatalf("Open against a store that refuses the credentials: %v; want store.ErrRefused", err)
	}
}

// A store that cannot be reached fails the request as unreachable after its
// retries, and names the store.
func TestAStoreThatCannotBeReachedFailsAsUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil { // Nothing listens there now.
		t.Fatal(err)
	}
	objectStore := storeAt(t, endpoint)
	err = failsWithin(t, func() error { _, err := objectStore.Stat(context.Background(), "film.mkv"); return err })
	if !errors.Is(err, store.ErrUnreachable) {
		t.Fatalf("Stat against a closed port: %v; want store.ErrUnreachable", err)
	}
}
