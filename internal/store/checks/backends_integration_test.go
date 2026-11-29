//go:build integration

package checks_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// backends returns a directory and each object store the integration tier
// starts, each under a prefix of its own.
func backends(t *testing.T) map[string]store.Store {
	t.Helper()
	stores := map[string]store.Store{"posix": store.NewPosix(t.TempDir())}
	for _, entry := range testenv.S3(t) {
		name, uri, _ := strings.Cut(entry, "=")
		stores[name] = openObjectStore(t, uri)
	}
	return stores
}

// openObjectStore opens the object store at uri, with the credentials its
// query carries, under a prefix of its own.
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
	parsed.Path = fmt.Sprintf("/checks-%d", time.Now().UnixNano())
	objectStore, err := store.Open(parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	return objectStore
}
