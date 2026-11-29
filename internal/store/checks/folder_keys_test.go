package checks_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// A folder is never a file: Delete of a folder's key removes nothing, so an
// empty folder stays where it is.
func TestDeletingAnEmptyFolderKeyKeepsTheFolder(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "empty")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	err := store.NewPosix(root).Delete(context.Background(), "empty")
	if info, statErr := os.Stat(folder); statErr != nil || !info.IsDir() {
		t.Fatalf("Delete of the folder's key removed the folder (%v); a folder is not a file", statErr)
	}
	if err == nil {
		t.Fatal("Delete of a folder's key returned no error; want a refusal")
	}
}

// On disk, writing or deleting a folder's key is refused. The refusal's kind
// is checked where the build names it.
func TestWritingOrDeletingAFolderKeyIsRefusedOnDisk(t *testing.T) {
	ctx := context.Background()
	films := store.NewPosix(t.TempDir())
	if err := films.Put(ctx, "seg/a.m4s", strings.NewReader("kept")); err != nil {
		t.Fatal(err)
	}
	if err := films.Put(ctx, "seg", strings.NewReader("new")); err == nil {
		t.Error("Put of a folder's key returned no error on disk; want a refusal")
	}
	if err := films.Delete(ctx, "seg"); err == nil {
		t.Error("Delete of a folder's key returned no error on disk; want a refusal")
	}
}

// A folder's key is not found on any backend.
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
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Open of the folder seg: %v; want ErrNotFound", err)
			}
			if size, err := backend.Stat(ctx, "seg"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("Stat of the folder seg: %d, %v; want ErrNotFound", size, err)
			}
		})
	}
}

// Writing or deleting a folder's key leaves the files under it intact on every
// backend: disk refuses the write and the delete, and object storage stores or
// removes only an object of that name.
func TestWritingOrDeletingAFolderKeyLeavesTheFilesUnderItIntactOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if err := backend.Put(ctx, "seg/a.m4s", strings.NewReader("kept")); err != nil {
				t.Fatal(err)
			}
			_ = backend.Put(ctx, "seg", strings.NewReader("new")) // Disk refuses it; the files under the key are what this checks.
			_ = backend.Delete(ctx, "seg")
			stream, err := backend.Open(ctx, "seg/a.m4s", 0)
			if err != nil {
				t.Fatalf("the file under the folder's key after the write and the delete: %v", err)
			}
			defer stream.Close()
			body, err := io.ReadAll(stream)
			if err != nil || string(body) != "kept" {
				t.Fatalf("the file under the folder's key reads %q, %v; want %q", body, err, "kept")
			}
		})
	}
}
