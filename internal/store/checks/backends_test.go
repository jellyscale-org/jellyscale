//go:build !integration

package checks_test

import (
	"testing"

	"jellyscale/internal/store"
)

// backends returns every store the conformance checks run against: a directory.
// The integration tier adds the object stores it starts.
func backends(t *testing.T) map[string]store.Store {
	t.Helper()
	return map[string]store.Store{"posix": store.NewPosix(t.TempDir())}
}
