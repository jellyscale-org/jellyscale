package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOnlyNamesASystemCreatesAreSystemFolders(t *testing.T) {
	for _, key := range []string{
		"#recycle", "#RECYCLE/a.mkv", "deep/er/#Recycle/a.mkv", "#snapshot/a.mkv", "@eaDir/a.mkv/b.mp4",
		"@Recycle/a.mkv", "@Recently-Snapshot/a.mkv", ".@__thumb/a.jpg", ".recycle/a.mkv", ".zfs/a.mkv",
		".Trash/a.mkv", ".Trashes/501/a.mkv", ".trash-1000/files/a.mkv", "$RECYCLE.BIN/a.mkv",
		"system volume information/a.mkv", "lost+found/a.mkv",
	} {
		if !InSystemFolder(key) {
			t.Errorf("InSystemFolder(%q) = false; want true", key)
		}
	}
	for _, key := range []string{
		"", "a.mkv", "Recycle/a.mkv", "#recycled/a.mkv", "The #recycle (2001)/a.mkv", "eaDir/a.mkv",
		"@eaDirectors/a.mkv", "Trash (1970)/a.mkv", "Trash/a.mkv", "Snapshot/a.mkv", "RECYCLER/a.mkv",
		"Lost and Found (1999)/a.mkv",
	} {
		if InSystemFolder(key) {
			t.Errorf("InSystemFolder(%q) = true; want false", key)
		}
	}
}

func TestADiskListingLeavesOutSystemFoldersBelowItsRoot(t *testing.T) {
	ctx := context.Background()
	// The root's own path holds such a name: only what is below it counts.
	root := filepath.Join(t.TempDir(), "#recycle")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	location := NewPosix(root)
	for _, key := range []string{"a.mkv", "Show/b.mkv", "#recycle/c.mkv", "Show/@EADIR/d.mkv", ".Trash-1000/e.mkv"} {
		if err := location.Put(ctx, key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	for folder, want := range map[string][]string{
		"": {"Show/b.mkv", "a.mkv"}, "Show": {"Show/b.mkv"}, "#recycle": nil, "Show/@EADIR": nil,
	} {
		objects, skipped, err := location.List(ctx, folder)
		if err != nil {
			t.Fatalf("list %q: %v", folder, err)
		}
		var got []string
		for _, object := range objects {
			got = append(got, object.Key)
		}
		if !slices.Equal(got, want) || len(skipped) != 0 {
			t.Errorf("list %q = %v, skipped %v; want %v", folder, got, skipped, want)
		}
	}
}
