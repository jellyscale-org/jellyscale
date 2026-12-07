package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPosixKeysStayInsideRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	secret := filepath.Join(parent, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewPosix(root).Open(context.Background(), "../secret", 0, ""); !errors.Is(err, ErrBadKey) {
		t.Fatalf("Open(../secret): %v; want ErrBadKey", err)
	}
}

func TestPosixListKeepsETagAcrossRename(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := NewPosix(dir)
	if err := s.Put(ctx, "old.mkv", strings.NewReader("video")); err != nil {
		t.Fatal(err)
	}
	before, _, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "old.mkv"), filepath.Join(dir, "new.mkv")); err != nil {
		t.Fatal(err)
	}
	after, _, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if before[0].ETag != after[0].ETag {
		t.Fatal("rename changed the ETag")
	}
}

// On disk, a key that leaves the root is refused as bad-key, and nothing beside the root is removed.
func TestPosixDeleteStaysInsideRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	secret := filepath.Join(parent, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewPosix(root).Delete(context.Background(), "../secret"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("Delete(../secret): %v; want ErrBadKey", err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("delete reached outside the root: %v", err)
	}
}

func TestPosixDeleteRemovesEmptyDirectory(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := NewPosix(root)
	for _, key := range []string{"specs/a/1", "specs/a/2"} {
		if err := s.Put(ctx, key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	s.Delete(ctx, "specs/a/1") //nolint:errcheck
	if _, err := os.Stat(filepath.Join(root, "specs/a")); err != nil {
		t.Fatalf("directory with a file left was removed: %v", err)
	}
	s.Delete(ctx, "specs/a/2") //nolint:errcheck
	if _, err := os.Stat(filepath.Join(root, "specs/a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty directory remains: %v", err)
	}
}

// A spec's generation is a folder in the spec's folder: deleting its last piece leaves neither behind, and keeps a
// folder that still holds something.
func TestPosixDeleteRemovesEveryFolderItLeavesEmpty(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := NewPosix(root)
	for _, key := range []string{"segments/a/1/0.mp4", "segments/b/0.mp4"} {
		if err := s.Put(ctx, key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete(ctx, "segments/a/1/0.mp4"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "segments/a")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the spec's emptied folder remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "segments/b/0.mp4")); err != nil {
		t.Errorf("the folder holding another spec went: %v", err)
	}
}

func TestPosixDeleteKeepsTheRoot(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewPosix(root)
	if err := s.Put(ctx, "only.bin", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "only.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("deleting the last file removed the root: %v", err)
	}
}

// A missing root is unreachable, never an empty listing: the scan would take an
// unmounted volume for a library with nothing in it and delete its items.
func TestPosixListOfAMissingRootFails(t *testing.T) {
	s := NewPosix(filepath.Join(t.TempDir(), "unmounted"))
	for _, prefix := range []string{"", "chapters/x/"} {
		if objects, _, err := s.List(context.Background(), prefix); !errors.Is(err, ErrUnreachable) {
			t.Errorf("List(%q) of a missing root: %v, %v; want ErrUnreachable", prefix, objects, err)
		}
	}
}
