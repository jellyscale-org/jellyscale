package store_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// The server never makes a location's folder: a write into one that does not
// exist, never used or removed after use, fails as unreachable and makes
// nothing, so that what is made never lands where a volume should have been.
func TestAPutIntoAMissingFolderIsUnreachableAndMakesNothing(test *testing.T) {
	for name, usedFirst := range map[string]bool{"never used": false, "removed after use": true} {
		test.Run(name, func(test *testing.T) {
			parent := test.TempDir()
			root := filepath.Join(parent, "made")
			location := store.NewPosix(root)
			if usedFirst {
				if err := os.Mkdir(root, 0o755); err != nil {
					test.Fatal(err)
				}
				putFile(test, location, "a/first", "x")
				if err := os.RemoveAll(root); err != nil {
					test.Fatal(err)
				}
			}
			err := location.Put(context.Background(), "a/second", strings.NewReader("x"))
			if !errors.Is(err, store.ErrUnreachable) {
				test.Errorf("Put into a missing folder: %v; want ErrUnreachable", err)
			}
			if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
				test.Errorf("the Put made the location's folder: %v", err)
			}
		})
	}
}
