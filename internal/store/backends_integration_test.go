//go:build integration

package store_test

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
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		region := query.Get("region")
		if region == "" {
			region = "seaweed"
		}
		objectStore, err := store.NewS3(store.S3Location{
			Name:            name,
			Endpoint:        query.Get("endpoint"),
			Bucket:          parsed.Host,
			Region:          region,
			Prefix:          fmt.Sprintf("checks-%d", time.Now().UnixNano()),
			AccessKeyID:     query.Get("key"),
			SecretAccessKey: query.Get("secret"),
		})
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = objectStore
	}
	return stores
}
