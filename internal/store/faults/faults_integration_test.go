//go:build integration

package faults_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// The version checks hold on each object store the integration tier starts, as
// they do on local disk.
func TestVersionChecksHoldOnEachObjectStore(t *testing.T) {
	for _, entry := range testenv.S3(t) {
		name, uri, _ := strings.Cut(entry, "=")
		t.Run(name, func(t *testing.T) {
			objectStore := openObjectStore(t, uri)
			checkStatAndListVersion(t, objectStore)
			checkChangedRead(t, objectStore)
		})
	}
}

// openObjectStore opens the store at uri, with the credentials its query
// carries, under a prefix of its own.
func openObjectStore(t *testing.T, uri string) store.Store {
	t.Helper()
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	t.Setenv("JELLYSCALE_S3_ACCESS_KEY", query.Get("key"))
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", query.Get("secret"))
	query.Del("key")
	query.Del("secret")
	parsed.RawQuery = query.Encode()
	parsed.Path = fmt.Sprintf("/versions-%d", time.Now().UnixNano())
	objectStore, err := store.Open(parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}
