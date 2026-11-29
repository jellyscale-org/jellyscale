package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// A folder's key is not found on any backend.
func TestAFolderKeyIsNotFoundOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			putFile(t, backend, "seg/a.m4s", "x")
			ctx := context.Background()
			stream, _, err := backend.Open(ctx, "seg", 0, "")
			if err == nil {
				stream.Close()
			}
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Open of the folder seg: %v; want ErrNotFound", err)
			}
			if _, err := backend.Stat(ctx, "seg"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Stat of the folder seg: %v; want ErrNotFound", err)
			}
		})
	}
}

// Writing or deleting a folder's key leaves the files under it intact on every
// backend: disk refuses the write and the delete, and object storage stores or
// removes only an object of that name.
func TestWritingOrDeletingAFolderKeyLeavesItsFilesIntactOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			putFile(t, backend, "seg/a.m4s", "kept")
			backend.Put(ctx, "seg", strings.NewReader("new")) //nolint:errcheck // Refused on disk; the check is on the files under the key.
			backend.Delete(ctx, "seg")                        //nolint:errcheck // As above.
			if got := contentOf(t, backend, "seg/a.m4s"); got != "kept" {
				t.Fatalf("the file under the folder's key reads %q; want %q", got, "kept")
			}
		})
	}
}

// On disk, a write or a delete at a folder's key is bad-key and changes nothing,
// and a delete at an empty folder's key keeps the folder.
func TestAFolderKeyWriteOrDeleteOnDiskIsBadKey(t *testing.T) {
	t.Run("a write", func(t *testing.T) {
		films := store.NewPosix(t.TempDir())
		putFile(t, films, "seg/a.m4s", "kept")
		if err := films.Put(context.Background(), "seg", strings.NewReader("new")); !errors.Is(err, store.ErrBadKey) {
			t.Fatalf("Put of a folder's key: %v; want ErrBadKey", err)
		}
		if got := contentOf(t, films, "seg/a.m4s"); got != "kept" {
			t.Fatalf("the file under the folder reads %q after the refused write", got)
		}
	})
	t.Run("a delete", func(t *testing.T) {
		films := store.NewPosix(t.TempDir())
		putFile(t, films, "seg/a.m4s", "kept")
		if err := films.Delete(context.Background(), "seg"); !errors.Is(err, store.ErrBadKey) {
			t.Fatalf("Delete of a folder's key: %v; want ErrBadKey", err)
		}
		if got := contentOf(t, films, "seg/a.m4s"); got != "kept" {
			t.Fatalf("the file under the folder reads %q after the refused delete", got)
		}
	})
	t.Run("a delete of an empty folder", func(t *testing.T) {
		root := t.TempDir()
		folder := filepath.Join(root, "empty")
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := store.NewPosix(root).Delete(context.Background(), "empty"); !errors.Is(err, store.ErrBadKey) {
			t.Errorf("Delete of an empty folder's key: %v; want ErrBadKey", err)
		}
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			t.Errorf("the empty folder was removed (%v); a folder is not a file", err)
		}
	})
}
