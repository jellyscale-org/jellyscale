package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// On disk, a path through a link is not found to Stat or Open, whichever part
// of the key the link is in.
func TestAStatOrOpenThroughALinkIsNotFoundAtAnyDepth(t *testing.T) {
	root, _ := plantLinks(t)
	films := store.NewPosix(root)
	ctx := context.Background()
	for _, key := range []string{"file-link", "top-dir-link/keep.txt", "a/dir-link/keep.txt", "top-dir-link/deeper/keep.txt"} {
		t.Run(key, func(t *testing.T) {
			if object, err := films.Stat(ctx, key); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("Stat of %s: %+v, %v; want ErrNotFound", key, object, err)
			}
			stream, _, err := films.Open(ctx, key, 0, "")
			if err == nil {
				stream.Close()
			}
			if !errors.Is(err, store.ErrNotFound) {
				t.Errorf("Open of %s: %v; want ErrNotFound", key, err)
			}
		})
	}
}

// On disk, a Put or a Delete through a link is bad-key, and changes nothing
// beside the root.
func TestAWriteOrDeleteThroughALinkIsBadKeyAndChangesNothingBesideTheRoot(t *testing.T) {
	root, outside := plantLinks(t)
	films := store.NewPosix(root)
	ctx := context.Background()
	if err := films.Put(ctx, "top-dir-link/new.txt", strings.NewReader("new")); !errors.Is(err, store.ErrBadKey) {
		t.Errorf("Put through a link at the root: %v; want ErrBadKey", err)
	}
	if err := films.Put(ctx, "a/dir-link/new.txt", strings.NewReader("new")); !errors.Is(err, store.ErrBadKey) {
		t.Errorf("Put through a link two folders down: %v; want ErrBadKey", err)
	}
	if err := films.Delete(ctx, "a/dir-link/keep.txt"); !errors.Is(err, store.ErrBadKey) {
		t.Errorf("Delete through a link two folders down: %v; want ErrBadKey", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
		t.Error("a Put through a link wrote a file beside the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep.txt")); err != nil {
		t.Errorf("a Delete through a link removed the file beside the root: %v", err)
	}
}

// A listing does not follow a link: it reports the link as skipped, and lists
// nothing beyond it.
func TestAListingReportsALinkAndListsNothingBeyondIt(t *testing.T) {
	root, _ := plantLinks(t)
	putFile(t, store.NewPosix(root), "a/real.txt", "real")
	objects, skipped, err := store.NewPosix(root).List(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 || objects[0].Key != "a/real.txt" {
		t.Errorf("List of a: %+v; want only a/real.txt", objects)
	}
	if !slices.Contains(skipped, store.Skipped{Key: "a/dir-link", Kind: "link"}) {
		t.Errorf("List of a did not report the link: %+v", skipped)
	}
}
