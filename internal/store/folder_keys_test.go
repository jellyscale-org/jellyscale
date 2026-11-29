package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A folder is never a file: Delete of a folder's key is refused and removes
// nothing, so an empty folder stays where it is.
func TestDeletingAnEmptyFolderKeyKeepsTheFolder(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "empty")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	err := NewPosix(root).Delete(context.Background(), "empty")
	if info, statErr := os.Stat(folder); statErr != nil || !info.IsDir() {
		t.Fatalf("Delete of the folder's key removed the folder (%v); a folder is not a file", statErr)
	}
	if err == nil {
		t.Fatal("Delete of a folder's key returned no error; want a refusal")
	}
}

// A folder's key is not found on any backend: the same answer on local disk
// and on each object store the integration tier starts.
func TestAFolderKeyIsNotFoundOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if err := backend.Put(ctx, "seg/a.m4s", strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			stream, err := backend.Open(ctx, "seg", 0)
			if err == nil {
				stream.Close()
			}
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("Open of the folder seg: %v; want ErrNotFound", err)
			}
			if size, err := backend.Stat(ctx, "seg"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Stat of the folder seg: %d, %v; want ErrNotFound", size, err)
			}
		})
	}
}
