package checks_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// beside makes a films root and a folder beside it. The folder holds a file
// the root must never reach, through a link or otherwise.
func beside(t *testing.T) (root, outside string) {
	t.Helper()
	parent := t.TempDir()
	root = filepath.Join(parent, "films")
	outside = filepath.Join(parent, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

// A link below the films root is not followed: what it points at is not found.
func TestALinkBelowTheRootIsNeverFollowed(t *testing.T) {
	root, outside := beside(t)
	if err := os.Symlink(filepath.Join(outside, "keep.txt"), filepath.Join(root, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	films := store.NewPosix(root)
	if size, err := films.Stat(ctx, "linked.txt"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat of a link to a file beside the root: %d, %v; want ErrNotFound", size, err)
	}
	if _, err := films.Open(ctx, "linked.txt", 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Open of a link to a file beside the root: %v; want ErrNotFound", err)
	}
}

// Deleting through a link to a folder beside the root removes nothing beside it.
func TestDeletingThroughALinkedFolderLeavesTheFolderBesideTheRootAlone(t *testing.T) {
	root, outside := beside(t)
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	err := store.NewPosix(root).Delete(context.Background(), "linked/keep.txt")
	if _, statErr := os.Stat(filepath.Join(outside, "keep.txt")); statErr != nil {
		t.Fatalf("Delete of linked/keep.txt removed the file beside the root (%v); Delete returned %v", statErr, err)
	}
	if err == nil {
		t.Fatal("Delete of a key through a linked folder returned no error; want a refusal")
	}
}

// Putting through a link to a folder beside the root writes nothing beside it.
func TestPuttingThroughALinkedFolderWritesNothingBesideTheRoot(t *testing.T) {
	root, outside := beside(t)
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	err := store.NewPosix(root).Put(context.Background(), "linked/new.txt", strings.NewReader("new"))
	if _, statErr := os.Stat(filepath.Join(outside, "new.txt")); statErr == nil {
		t.Fatalf("Put of linked/new.txt wrote a file beside the root (Put returned %v)", err)
	}
	if err == nil {
		t.Fatal("Put of a key through a linked folder returned no error; want a refusal")
	}
}
