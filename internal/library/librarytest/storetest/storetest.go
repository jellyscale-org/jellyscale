// Package storetest opens the stores the engine's tests name. The engine knows
// a location by its name alone; a test's name for one is a URI that says where
// it is, file:///dir or s3://bucket/prefix?endpoint=...&region=..., with the S3
// key pair in JELLYSCALE_S3_ACCESS_KEY and JELLYSCALE_S3_SECRET_KEY.
package storetest

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"jellyscale/internal/store"
)

// Open returns the Store a test's name for a location says.
func Open(name string) (store.Store, error) {
	parsed, err := url.Parse(name)
	if err != nil {
		return nil, err
	}
	switch parsed.Scheme {
	case "file":
		return store.NewPosix(parsed.Path), nil
	case "s3":
		return store.NewS3(store.S3Location{
			Name:            parsed.Host,
			Endpoint:        parsed.Query().Get("endpoint"),
			Bucket:          parsed.Host,
			Region:          cmp.Or(parsed.Query().Get("region"), "us-east-1"),
			Prefix:          strings.Trim(parsed.Path, "/"),
			AccessKeyID:     os.Getenv("JELLYSCALE_S3_ACCESS_KEY"),
			SecretAccessKey: os.Getenv("JELLYSCALE_S3_SECRET_KEY"),
		})
	}
	return nil, fmt.Errorf("no test store is named %q", name)
}

// Cache opens each name once, as a worker keeps its locations' stores.
type Cache struct{ opened sync.Map }

// Open returns the Store of name, opening it on first use.
func (cache *Cache) Open(name string) (store.Store, error) {
	if cached, ok := cache.opened.Load(name); ok {
		return cached.(store.Store), nil
	}
	opened, err := Open(name)
	if err != nil {
		return nil, err
	}
	cached, _ := cache.opened.LoadOrStore(name, opened)
	return cached.(store.Store), nil
}

// Put makes Open return s for name, so tests can wrap a store.
func (cache *Cache) Put(name string, replacement store.Store) { cache.opened.Store(name, replacement) }
