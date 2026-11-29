//go:build integration

package store

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv"
)

// s3Backends returns a store on each of the S3 targets test/integration.sh
// starts. Each entry is "name=store URI", with the target's credentials in
// its query; each store gets a prefix of its own.
func s3Backends(t *testing.T) map[string]Store {
	t.Helper()
	stores := map[string]Store{}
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
		s3Store, err := NewS3(S3Location{
			Name:            name,
			Endpoint:        query.Get("endpoint"),
			Bucket:          parsed.Host,
			Region:          region,
			Prefix:          fmt.Sprintf("conformance-%d", time.Now().UnixNano()),
			AccessKeyID:     query.Get("key"),
			SecretAccessKey: query.Get("secret"),
		})
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = s3Store
	}
	return stores
}
